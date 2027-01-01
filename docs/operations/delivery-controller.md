# Delivery controller

Status: **alpha**. The release record is **unsigned**.

The delivery controller is the outer loop of the production delivery demo
(epic #938): it carries every merged change of the installed repository to
production. For each module the change touched it builds an image with the
reviewed Tekton pipeline `ai-sdlc-maven-image`, verifies the image in the
delivery registry, records an unsigned release, patches the module's
Deployment, verifies the rollout and runs HTTP smoke checks, optionally kept
under observation for a soak window. If the rollout, the smoke checks or the
soak fail, it rolls back once.

It is deterministic. It calls no model, reads no issue text, has no inbox and
no signing identity, and acts only on verified merged records.

It does not change what "delivered" means: the flow console still counts a
merge as delivered. Production verification is a separate fact (the
`production-verify` stage).

## Enable it

The controller is off by default; off, nothing renders.

```bash
./install.sh local --profile verification --independent-review --publication --merge \
  --github-auth gh-cli --tekton-ci --project-manifest project.json --delivery \
  --images <lock>/images.lock.json   # delivery-images.json beside it
```

Requirements:

- `--merge` and `--tekton-ci`.
- A project manifest with a `delivery` section
  ([project-manifest-installation.md](project-manifest-installation.md#delivery)).
  The section has two constraints:
  - `delivery.namespace` must equal the authority policy environment
    (`--environment`, `ai-sdlc-production` by default);
  - `delivery.registry` must be the pinned registry
    `registry.ai-sdlc-delivery.svc.cluster.local:5000`.
- The production baseline ([production-delivery.md](production-delivery.md)):
  the registry, the base image and the Deployments.
- The controller image pin `delivery-images.json` beside the image lock.
  Write it with `tools/install_images.py --include-delivery` from the same
  signed main publication as the lock, or pass it with `--delivery-images`.

The installer and the chart each check the scope again, and so does the
controller on every poll.

Before the chart, the installer server-side applies the delivery namespace
(`delivery.namespace`), where the chart renders the controller's Role and
RoleBinding. It uses the same Namespace as the production role
(`roles/production/templates/namespace.yaml.j2`): the label
`app.kubernetes.io/part-of: ai-sdlc`, Pod Security `restricted` (enforce,
enforce-version `latest`, warn, audit) and the field manager
`ai-sdlc-production`. A fresh cluster can therefore install with `--delivery`
before the production baseline runs. The apply is idempotent; the Namespace is
not Helm-owned and the installer never deletes it, so an install without
`--delivery` or an uninstall leaves production in place. `plan` reports the
namespace under `deliveryStation` and touches no cluster.

With `--delivery-approval`, every delivery waits for an operator's approval
before its production patch ([approval gate](#approval-gate));
`--delivery-approval-timeout-hours <1-168>` sets its deadline (24 by
default). Both are off by default and set only the chart values
`delivery.approval.required` and `delivery.approval.timeoutHours`.

With `--flow-console` as well, the installer sets `console.outerLoop`, so
the progress bars count the four delivery milestones (11 instead of 7).
`--production-url <url>` (requires `--flow-console`) sets
`console.productionUrl`, the production link of the per-flow view; the
installer checks it against the chart's grammar before any effect.

### Production link

With `--delivery` and `--flow-console` and without `--production-url`, the
installer derives the link. It does not have to be recorded, so it cannot
go stale when the cluster is recreated and the node address changes:

- **Port:** the `nodePort` of the first `delivery.modules[]` entry, in
  declaration order, that declares one
  ([manifest field](project-manifest-installation.md#delivery)). The
  quarkus example declares 30084 for `rest-villains`, which is the
  production role's NodePort.
- **Address:** the `InternalIP` of the kind node `<cluster>-control-plane`,
  read-only with `kubectl get node` on every `local` run, right after the
  cluster's ownership is checked. kind sets it to
  the node container's address on its network, which the host reaches.
- **URL:** `http://<address>:<nodePort>/`, checked against the chart's
  grammar and printed to standard error as `productionUrl`.

`plan` reads no cluster. It reports `productionUrl` with `source`
(`derived`), `module`, `nodePort` and `url` (with the address left as
`<control-plane address>`), and renders its preview with the TEST-NET-1
placeholder `192.0.2.1`. When `--production-url` is given, it always wins,
the node is not read, and `plan` reports `{"source": "flag", "url": ...}`.

When no link is derived, the console installs exactly as before, without a
production link. The installer prints a warning with the reason code to
standard error, and `plan` reports `{"source": "none", "reason": ...}`. To
get a link, declare a `nodePort` or pass `--production-url`:

| Reason code | When | Effect |
|---|---|---|
| `production-url-no-node-port` | No delivery module declares a `nodePort` | Warning; no link |
| `production-url-not-kind` | The target is not a kind cluster (delivery needs `--tekton-ci`, which is kind-only today) | Warning; no link |
| `production-url-no-node-address` | A `nodePort` is declared, but `local` cannot read an IPv4 `InternalIP` on the control-plane node | Refused once the cluster exists and its ownership is checked, before any namespace, Tekton, Secret, identity or chart change |

Every module's `nodePort` is checked before any effect, also by `plan`. A
value outside 30000–32767, one that is not an integer, or one that two
modules share is refused. The pinned migrator also validates it.

The installer creates the database credential the same way as the flow
console's:

- a `delivery-controller` entry in the migrator's `passwords.json`;
- the Secret `ai-sdlc-delivery-database` holding the URL.

A later install without `--delivery` does three things:

- drops the `passwords.json` entry, so the migrator sets the role `NOLOGIN`
  and revokes its privileges;
- deletes the Secret;
- removes the workloads.

## What it does

The controller runs one poll every 5 seconds (`AI_SDLC_DELIVERY_POLL`). Each
poll does these things:

1. **Recover.** A claim whose lease lapsed (the lease is renewed on every
   observation) is never claimed again:
   - if a `patch` or `rollback` may have been sent, the run is quarantined as
     `uncertain`;
   - otherwise it stops as `expired`.
2. **Enqueue.** It reads the merged records of the policy repository, merged
   within `delivery.windowHours` (6 by default), that have no delivery run.
   For each one:
   - **Verification.** `store.ReadDeliverySource` checks the record exactly as
     `ReadMergedBuildSource` does (archived signed authority, receipt and
     evidence digests). The source SHA is the merge commit.
   - **Changed paths.** They come from the candidate delta of the merged
     publication. For an external-review republication, the round lineage
     back to the first publication is included. Each delta must be the one its
     signed publication command binds.
   - **Module selection.** A module is selected when one of its `paths` globs
     matches a changed path. A real, non-empty change that matches no module
     path (for example the root `pom.xml`) selects every module.
   - **No delivery is guessed.** These cases record a stop for every declared
     module and never deliver all of them:
     - a merge whose changed paths cannot be read or verified, or are empty:
       `no-changed-paths`;
     - a namespace that is not the policy environment:
       `environment-mismatch`;
     - a registry other than the pinned one: `registry-mismatch`;
     - selected modules whose names, sorted and joined by `:`, do not fit in
       64 characters (the run-start event's `modules` value):
       `module-plan-too-long`.
   - **Supersede.** One run is recorded per (merge, module). A newer merge
     stops the queued runs of older merges of the same module (`superseded`).
     A run already in progress continues. An older merge found after a newer
     one is recorded already superseded.
3. **Resume a held run.** With the [approval gate](#approval-gate), a run
   held for approval that an operator approved, or whose deadline passed, is
   claimed again first (`store.ResumeDelivery`) and finished: patched, or
   stopped as `approval-expired`. Then the poll ends.
4. **Claim and deliver** at most one run, oldest first. A module never has two
   claimed runs: a partial unique index enforces it, even under ties of
   merge time. A module with an uncleared quarantine has none either: its
   runs stay queued until an operator clears it
   ([quarantine hold](#quarantine-hold)). The scope is checked again at claim
   time.

   **Authority freeze.** While the authority policy is frozen (`freeze:
   true`, for example `./install.sh local --profile maintenance`), the
   controller claims nothing, as intake observes nothing. It reads the
   freeze from the same mounted policy it already reloads every poll, so no
   extra permission or setting is involved. Recovery and enqueueing go on:
   new merges are still recorded and their runs stay `queued`, so a freeze
   longer than `delivery.windowHours` loses no merge. The freeze itself
   stops or fails no run; the supersede rule above still applies, so a newer
   merge of the same module stops the older queued run (`superseded`) and
   the newer one is delivered after the freeze.
   The poll returns `delivery-policy-frozen`, and the controller logs that
   line on every poll while the freeze lasts. The freeze is checked before
   the dependency-refresh readiness, so a frozen controller reads nothing
   from the cluster. The first poll after the policy is unfrozen claims the
   oldest queued run as usual. A run claimed before the freeze builds and
   releases, but the freeze is checked again at the deploy boundary: the
   policy is reloaded right before the production patch, and a freeze set
   since the claim stops the run there (`policy-frozen`, the patch effect
   `not-sent`): nothing is patched, rolled out or probed. A policy that
   cannot be re-read there also sends nothing: the patch effect is recorded
   `not-sent`, the claim lapses and recovery stops the run as `expired`. An
   approved hold resumed under the gate takes the same boundary. The flow console
   derives delivery events from the journal rows, not from poll states, so
   during a freeze a run shows its plan with no build started, as any queued
   run does.
5. **Re-verify the source.** The claimed row is not trusted. Before anything
   is built, the controller reads and verifies its merged record again. The
   record must name exactly the row's merge commit, repository, issue, merge
   time and record digest, and the module must be in the plan selected by
   its verified changed paths. Otherwise the run stops as
   `source-unverified`. A failed read is retried, at most three times, while
   the claim is live. If it keeps failing, nothing is sent: the claim lapses
   and recovery stops the run. The INSERT policy also ties each row's merge
   commit, repository and issue to its merged record, so the database
   credential alone cannot queue an unmerged revision.

A merged record that cannot be read or verified is left out of the next
polls for an hour, so it never holds back later merges. A failed read of the
changed paths is retried; only rows that were read and do not verify record
`no-changed-paths`. Every Kubernetes, Tekton and registry call is bounded
(30 seconds), so an unanswered request never holds the poll loop.

6. **Refresh dependencies** (only with `delivery.dependencyRefresh`; see
   [dependency refresh](#dependency-refresh)). When the verified changed
   paths touch a dependency key file, the shared Maven cache is filled at the
   merge commit before the image is built.

A run moves through four stages:

| Stage | Effect (journaled as intent, then outcome) | Refusals |
| --- | --- | --- |
| `build` | `dependency-refresh` and, for a browser module, `dependency-refresh-browser` (only for a merge that changed dependency key files, [below](#dependency-refresh)); then `pipeline-run`: a PipelineRun named after the run (see the shape below) | `dependency-refresh-failed`, `dependency-refresh-timeout` (the refresh, before any image is built); `build-failed` (Maven failed, another commit, another run), `image-push-failed` (the build packaged but returned no image of this module in the pinned registry), `build-timeout` (70 minutes; the pipeline's own timeout is one hour), `registry-unavailable` (the registry Service address cannot be resolved) |
| `release` | `release`: checks, then the unsigned release record (below) | `digest-mismatch`, `revision-mismatch`, `registry-unavailable` |
| `deploy` | with the [approval gate](#approval-gate), first `approval`: the hold until an operator approves; then `patch`: the conditional JSON Patch (below), then `rollout` | `approval-expired` (no approval before the deadline; nothing patched); `policy-frozen` (the authority freeze was set after the run was claimed or resumed; the patch effect is completed `not-sent` and nothing is patched); `patch-precondition` (also when the running image's digest cannot be identified); an unknown patch outcome, including a read-back of the old image after a lost response, quarantines as `uncertain` with the intent left open |
| `production-verify` | `smoke`: HTTP smoke checks (below); then, with `delivery.soakSeconds` above 0, `soak`: the [soak window](#soak-window) | `smoke-failed`; `soak-smoke-failed`, `soak-restart`, `soak-unready` |

The `build` PipelineRun has this shape:

- named after the run, in `ai-sdlc-ci`;
- parameters: `repository` (the policy repository), `revision` (the merge
  commit), `module`, `base-image` (the manifest's) and `registry-address`;
- the registry address is, for the zot registry, its Service IPv4 and
  port, resolved by the controller (CI pods have no DNS), or the chart's
  `delivery.registryAddress`; for an `internal` or `external` registry
  ([openshift.md](openshift.md#delivery-registry)), the registry host
  itself, never resolved;
- the token-free runner account, restricted pods, build-test under the
  offline sandbox and the candidate quota class, and the repository's Maven
  cache mounted read-only.

The `release` step checks two things in the pinned registry:

- the revision tag `<module>:<merge commit>` resolves to the digest the
  pipeline returned;
- the image's `org.opencontainers.image.revision` label equals the merge
  commit.

The unsigned release record (`ai-sdlc.delivery-release/v1`, `signed: false`)
binds the run, the merge and its record digest, the PipelineRun, the base
image and the image by digest. The PipelineRun UID is in the effect row. Task
image digests are not recorded: the reviewed Tasks pin them.

The `deploy` patch is a conditional JSON Patch on the module's Deployment in
the production namespace. It is sent exactly once (client retries are off,
so a lost answer is quarantined rather than resent):

- it tests the Deployment UID, the observed generation, the container's name
  at its index, and its
  current image;
- then it replaces only that image with the released digest.

A Deployment changed since it was observed is never overwritten. The rollout
is verified within `rolloutSeconds`:

- the new generation is observed;
- every replica is updated, ready and available;
- the Deployment is still the patched object (same UID, at or after the
  patched generation); another object under the name fails the rollout;
- every ready, non-terminating pod's `imageID` digest is the release, over
  every page of the pod list;
- a `ProgressDeadlineExceeded` condition fails at once (`rollout-failed`);
- running out of time fails as `rollout-timeout`.

The `production-verify` smoke checks:

- one round of `GET http://<deployment>.<namespace>.svc.cluster.local:<port><path>`
  for every smoke path;
- every request must answer 200, with no redirects, no proxy and a 5 second
  timeout;
- rounds repeat until one passes, within `smokeSeconds`.

Without a soak window (`delivery.soakSeconds` 0, the default), the first
passing round certifies the release.

### Soak window

Part of [epic #1048](https://github.com/os-santiago/ai-sdlc/issues/1048) B2
and B3 ([#1049](https://github.com/os-santiago/ai-sdlc/issues/1049)). With
`delivery.soakSeconds` from 1 to 900, a release that answers once is not yet
certified: after the first passing round, the controller journals the `soak`
intent (the soak start) and keeps production under observation for the
window. Every poll interval it runs one round:

1. it lists the module's pods (the Deployment's selector, every page) and
   compares them with what it saw before:
   - a container whose `restartCount` grew since its pod was first seen in
     the soak is `soak-restart` (restarts before the soak are the baseline,
     so a pod that restarted during the rollout does not fail it);
   - a pod that was seen ready (the `Ready` condition, not terminating) and
     is now not ready, terminating or gone is `soak-unready`;
   - a pod first seen not ready (one still starting) is followed until it is
     ready; the old replica set's terminating pods are never ready, so they
     are ignored;
2. it requests every smoke path once, as above; any answer other than 200 is
   `soak-smoke-failed`.

The pods are checked before the smoke paths, so a crash that also breaks the
smoke checks reads as the more specific `soak-restart` or `soak-unready`.
The first failing round ends the soak: the `soak` effect is completed failed
with that diagnostic, and the release takes the same bounded rollback as a
failed smoke check, with the diagnostic as the run's cause. The soak passes
(the `soak` effect succeeds and the run is `succeeded`) once the window has
elapsed with every round passing and a pod list read at or after its end. A
failed pod read is not a failure by itself (the next round reads again, and a
restart in between still shows in `restartCount`), but readiness is never
assumed: if the pods still cannot be read three poll intervals after the
window, the soak fails as `soak-unready`. The claim is renewed on every
round; a claim lost during the soak leaves the `soak` intent open and
recovery quarantines the run (`uncertain`), as during the smoke checks.

The window bounds the run: a soaked delivery holds the controller (one
delivery at a time) for up to `rolloutSeconds + smokeSeconds + soakSeconds`
plus the rounds' own time. The recovery after a rollback runs only the smoke
checks, not a soak.

If the rollout or the smoke checks fail, the controller rolls back **once**:

1. The `rollback` effect: a conditional patch that tests that the Deployment
   is still the object and generation the delivery patch produced and runs
   the released image, then restores the observed previous image.
2. The `recovery` effect: the rollout to the previous image's digest
   (recorded before the delivery patch; a delivery whose previous digest is
   unknown never starts), then the smoke checks again.

Outcomes:

- `failed / rolled-back`, with the cause `rollout-timeout`, `rollout-failed`,
  `smoke-failed`, `soak-smoke-failed`, `soak-restart`, `soak-unready`, or
  `drill-smoke-failed` (an operator's [failure drill](#failure-drill));
- `quarantined / rollback-uncertain` (the rollback was refused, lost, or its
  rollout did not finish);
- `quarantined / recovery-failed` (production still fails its smoke checks
  after the rollback).

The journal's primary key is (run, kind), so a second rollback of a run is
refused.

## Quarantine hold

A run ends `quarantined` when production may be in a state nobody has
confirmed:

- `uncertain`: a claim lapsed after a `patch` or `rollback` intent, or the
  patch outcome is unknown;
- `rollback-uncertain`: the rollback was refused, lost or left uncertain;
- `recovery-failed`: the rollback was applied but production still fails its
  smoke checks (after a smoke, soak or drill failure).

Delivering the next merge of that module on top of such a Deployment would
compound the problem, so the quarantine **holds the module**:

- **Nothing is claimed for the module.** The claim itself
  (`store.ClaimDelivery`) skips every queued run of a module with a blocking
  quarantine, in the same statement that claims, so no poll can race it.
  Nothing is built, released or patched for that module.
- **Runs stay queued, never lost.** New merges of the module are still
  recorded; the supersede rule still applies, so after the clear only the
  newest queued run is delivered (it carries the older changes).
- **Other modules continue.** Their runs are claimed and delivered as usual.
- **Deterministic state.** A poll that claims nothing while a quarantine
  holds queued runs returns `delivery-module-quarantined` (logged every poll
  by the controller loop, like `delivery-policy-frozen`), and logs one line
  per held module when the set of held modules changes:
  `delivery-module-quarantined module=<m> run=<quarantined run> reason=<reason> held=<queued runs>`.
  A quarantine that holds no queued run leaves the poll `delivery-idle`.
- **Journal state, not process state.** The hold is computed from the
  journal on every claim, so a restarted controller holds the same modules.

A quarantine **blocks** its module until one of these follows it:

- an operator's clear of that run, or of a later quarantined run of the same
  module (a clear covers every quarantine of the module that finished at or
  before the run it names);
- a later `succeeded` run of the module. With the hold in place this cannot
  happen after a quarantine; it only ends quarantines recorded before
  migration 0064, so an upgrade does not hold a module that has delivered
  successfully since.

**Upgrade step.** Migration 0064 begins holding modules whose recorded
quarantines nothing ended. Right after upgrading an installation that ran
deliveries to the release that carries it, run `list-quarantines` once in
the controller pod (below) and, for every held module it prints,
investigate production — a pre-upgrade `uncertain`, `rollback-uncertain`
or `recovery-failed` run may have left it in an unconfirmed state — then
clear the run it names, or leave the hold until production is confirmed.

### Clear a quarantine

Investigate first: compare the module's Deployment and pods with the
quarantined run's effects (the flow console's lane, or
`ReadDeliveryEffects`), restore a known image by hand if needed, and confirm
the smoke paths answer. Then, from the delivery controller's own pod (its
image has no shell; the command runs the controller binary with its own
database identity, and prints no credential):

```bash
controller=$(kubectl -n ai-sdlc-runtime get deploy -l app.kubernetes.io/component=delivery-controller -o name)

# The newest blocking quarantine of each held module.
kubectl -n ai-sdlc-runtime exec "$controller" -- /component list-quarantines

# Clear the newest quarantined run of the module.
kubectl -n ai-sdlc-runtime exec "$controller" -- /component clear-quarantine \
  --run delivery-<64 hex> --actor <operator> \
  --note "rest-heroes back on the previous image, smoke paths answer 200"
```

`list-quarantines` prints `ai-sdlc.delivery-quarantines/v1` JSON: for each
held module, its newest blocking quarantined run (the one to clear; it
covers the older ones) with its merge, issue, revision, reason, cause,
finish time and `held` (queued runs of the module).
`clear-quarantine` prints `ai-sdlc.delivery-quarantine-clear/v1` JSON with
`recorded`, `clearedAt` and `stillBlocked`. With `stillBlocked: false` the
next poll claims the module again. `stillBlocked: true` means another
quarantine of the module still holds it (for example, a clear repeated after
a later delivery was quarantined again): run `list-quarantines` and clear
the run it shows.

- **Audited.** A clear is one immutable row of `delivery_quarantine_clears`
  (migration 0064): the run, the actor (`[A-Za-z0-9][A-Za-z0-9._@-]{0,99}`),
  the note (1 to 500 bytes, no control characters) and the database time.
  No role may update or delete it. The `kubectl exec` itself is recorded by
  the Kubernetes audit log and is limited by RBAC to whoever may exec into
  the controller's pod.
- **Idempotent.** Clearing the same run again records nothing
  (`recorded: false`) and answers the first clear's time; `stillBlocked`
  still reports the module's current state.
- **The newest one.** A clear of a run while a later quarantine of the same
  module still blocks it is refused: clear the newest run that
  `list-quarantines` shows (it covers the older ones). A run that is not
  quarantined — or not of the installed repository — is refused too.

**Why a controller subcommand, not a GitHub label.** The delivery
controller has no forge credential and reads no issue content by design;
honoring a label would add GitHub reads and an actor check to its authority.
A quarantine also belongs to a module, not to an issue. Like the migrator's
operator subcommands (`hold-*-upgrade-fence`), the clear is an explicit
command run by a cluster operator, with the component's existing identity:
no new role, grant beyond the insert-only clear, Secret or RBAC rule.

## Approval gate

Many organisations require a recorded human change approval before anything
reaches production. The optional approval gate holds every delivery after
its image is built and released, and before the production patch, until an
operator approves that run.

**Off by default.** Without `--delivery-approval` (chart value
`delivery.approval.required: false`), nothing renders and delivery is
exactly as described above: no approval effect, no hold. The gate is an
installation setting, never a manifest field: the manifest is part of the
repository, and a merged change must not be able to turn off its own gate.

**What happens with the gate on.**

1. The run builds and releases its image as usual (`build`, `release`).
2. It enters stage `deploy`, records the effect `approval` (its intent names
   the released image; its database time is the hold start) and parks in the
   state `awaiting-approval` (`store.HoldDelivery`). The claim's token and
   lease are released: nothing is patched, the controller's single delivery
   loop goes on with other modules (each reaches its own hold), and the hold
   survives controller restarts and upgrades. It is journal state, not
   process state, and recovery never ends it.
3. Every poll that claims nothing reports `delivery-awaiting-approval` and
   logs one line per held run when the set changes:
   `delivery-awaiting-approval module=<m> run=<run> since=<hold start> approved=<bool>`.
   A quarantine hold takes precedence in the poll state
   (`delivery-module-quarantined`).
4. An operator approves the run (below). The next poll claims it again under
   a fresh token (`store.ResumeDelivery`), completes the approval effect
   `succeeded`, runs the claim-time checks again (scope, module, re-verified
   merged record, pinned registry: a manifest or policy change while it
   waited stops it safely) and patches **the image it released**: nothing is
   rebuilt. Rollout, smoke checks, soak and rollback follow as usual.
5. A hold that no approval answers within the deadline
   (`--delivery-approval-timeout-hours`, chart
   `delivery.approval.timeoutHours`, 1 to 168, default 24) is claimed the same
   way and stopped safely: the approval effect fails `approval-expired` and
   the run stops `approval-expired`. Nothing was patched. The merge is not
   delivered; the next merge of the module is, after its own approval.

**A held run never patches after a newer run of its module.** A newer
merge supersedes a held run like a queued one (`superseded`): the newer run
carries the change and is approved on its own. A run that was still being
built when the newer merge was recorded parks afterwards; the claim of the
newer run (and every resume) supersedes it in the same transaction, an
approval is refused while a newer run of the module has entered the queue,
and the journal refuses the held run's patch once a newer run of the module
was claimed, held or finished. This holds with the gate turned off too.
An approved run is still held by a quarantine of its module. An approved run
whose resumed claim lapses (for example a controller restart during its
rollout) is recovered like any other claim: `expired` before the patch,
`uncertain` (quarantined) after it. It is not held again; its change is
delivered by the module's next merge. The authority
freeze resumes nothing. Turning the gate off later does not release held
runs: they still need an approval or expire (with the default deadline when
the chart no longer sets one).

### Approve a delivery

From the delivery controller's own pod, as for a [quarantine
clear](#clear-a-quarantine):

```bash
controller=$(kubectl -n ai-sdlc-runtime get deploy -l app.kubernetes.io/component=delivery-controller -o name)

# The runs held for approval, oldest merge first.
kubectl -n ai-sdlc-runtime exec "$controller" -- /component list-approvals

# Approve one run (the image is the one list-approvals shows).
kubectl -n ai-sdlc-runtime exec "$controller" -- /component approve-delivery \
  --run delivery-<64 hex> --actor <approver> --note "CHG-1234 approved by the change board"
```

`list-approvals` prints `ai-sdlc.delivery-approvals/v1` JSON: each held run
with its merge, module, issue, revision, released `image` (by digest),
`since` (the hold start), `expiresAt` (the controller's deadline) and
`approvedAt` once approved. `approve-delivery` prints
`ai-sdlc.delivery-approval/v1` JSON with the run, module, `image`,
`recorded` and `approvedAt`; the next poll resumes the run.

- **Bound to the artifact.** An approval is one immutable row of
  `delivery_approvals` (migration 0065): the run, the released image digest
  its hold names (the hold must name the image its release recorded, the
  INSERT policy refuses any other image, the patch must name the approved
  image, and no effect's image can change once recorded), the actor
  (`[A-Za-z0-9][A-Za-z0-9._@-]{0,99}`), the note (1 to 500 bytes, no control
  characters) and the database time. No role may update or delete it, and
  the flow console cannot read it.
- **Idempotent.** Approving the same run again records nothing
  (`recorded: false`) and answers the first approval.
- **Only a live hold of this installation.** A run that is not held (never
  held, already resumed, superseded or stopped) or not of the installed
  repository is refused, and so is a hold past its deadline or one whose
  module has a newer run.
- **Enforced by the journal.** The database refuses a `patch` intent of a
  held run without an approval row, an `approval` effect completed
  `succeeded` without one, and any transition of a held run other than a new
  claim or `superseded`.

**Who approves (threat model).** The approval authority is whoever can
`kubectl exec` into the controller's pod in `ai-sdlc-runtime` (Kubernetes
RBAC on `pods/exec`), because the controller's own database role holds the
`INSERT` on `delivery_approvals`: anyone who can run code as the controller,
or who holds its database credential, can approve. The gate therefore
separates the merge from the production change only as far as that access
is restricted. The API server's audit log records the exec and its identity;
the journal records the actor and note the approver states, which are not
verified. Grant `pods/exec` (and read access to the controller's database
Secret) in that namespace only to the people who may approve production
changes.

**Why a controller subcommand, not a GitHub label.** The delivery controller
deliberately holds no forge credential and reads no issue content; no
component that touches production does. A label would need a forge read in
the delivery path and a verified actor check: on GitHub, anyone with triage
rights can add a label, and the label event's actor must then be checked
for maintainer permission and against the bot, on every poll. The
subcommand reuses the quarantine clear's audited pattern with the
component's existing identity: no new role, Secret, RBAC rule or network
egress, and only the insert-only approval grant.

**Lead time.** The wait counts: the flow console's *lead time to
production* runs from the merge to the passed production verification, so
it includes the approval wait (the factory view shows the held runs; see
[flow-console.md](flow-console.md#factory-view)). An expired hold is no
production change.

## Failure drill

Part of [epic #1048](https://github.com/os-santiago/ai-sdlc/issues/1048) B5
([#1094](https://github.com/os-santiago/ai-sdlc/issues/1094), and the
failure drill of [#938](https://github.com/os-santiago/ai-sdlc/issues/938)).
The automatic rollback only runs when production fails, so on a healthy
installation nobody has seen it work. A failure drill proves it on the real
cluster, with a real release, without breaking the product on purpose: an
operator arms a one-shot drill for a module, and the module's next delivery
whose real smoke checks pass is treated as failed and rolled back for real.

**What happens.**

1. An operator arms a drill (`arm-drill`, below): one immutable
   `delivery_drills` row naming the module, the kind (`smoke`, the only
   one), who armed it and why, the database time and an expiry (default 24
   hours, 1 minute to 7 days). A module has at most one armed drill.
2. The next run of that module builds, releases, patches and rolls out as
   usual, and runs its **real** smoke checks. The `smoke` effect records
   their real outcome.
3. Only if they passed, and before any soak, the controller consumes the
   drill (`store.InjectDeliveryDrill`). Under the run's live claim, in one
   transaction, it records one immutable `delivery_drill_uses` row (the drill
   and the run, each used at most once) and the effect `drill`, failed with
   `drill-smoke-failed`. The controller logs
   `delivery-drill-injected module=<m> drill=<id> run=<run>`.
4. The run takes the **real** bounded rollback: the conditional patch back
   to the previous image by digest (`rollback`), then the rollout to the
   previous digest and the real smoke checks against the restored revision
   (`recovery`).
5. The run ends `failed / rolled-back` with the cause `drill-smoke-failed`.
   That is the evidence that the previous image is serving and answering
   again. If the rollback itself fails, the run ends
   `quarantined / rollback-uncertain` or `recovery-failed` with the same
   cause, and the module is [held](#quarantine-hold) like after any failed
   rollback. That is a real finding, and the drill exists to surface it.

The released change is not delivered: its image is rolled back. The next
merge of the module delivers it (it carries the change), so drill a module
when the change being released can wait for the next merge, or arm the
drill right before a deliberate no-op or low-risk merge.

**A drill never masks a real failure.** It only acts after the real smoke
checks passed. A real rollout or smoke failure rolls back first, is recorded
with its own cause (`rollout-*`, `smoke-failed`), and leaves the drill armed
for a later run. The journal enforces this, not only the controller:

- a drill is used only by a live claimed run at `production-verify` whose
  `smoke` effect succeeded and that has no `soak`, `rollback` or `drill`
  effect;
- a `drill` effect exists only for a run that used a drill, is only ever
  open or failed with `drill-smoke-failed`, and no other effect carries that
  diagnostic;
- a run's cause is `drill-smoke-failed` exactly when it failed a drill (a
  drilled run answers no other cause), and a drilled run never succeeds.

**Bounded and one-shot.**

- **Consumed once.** The drill's use is keyed by the drill and by the run
  (primary key and unique key), so a drill drills one run and a run uses
  one drill. Once used, the module may be armed again.
- **Expires.** An unused drill past its expiry is never used. It reads
  `expired` and no longer blocks arming a new one. It cannot be cancelled
  early: arm short expiries (`--expires-in 1h`) when the timing matters.
- **Restarts.** A drill is journal state: a restarted controller uses it
  just the same. A controller that stops before the drill's transaction
  leaves it armed: the run is recovered as usual, `uncertain` after its
  patch, so clear that quarantine as usual. A controller that stops after
  the transaction and before the rollback leaves a consumed drill on a run
  that recovery quarantines (`uncertain`, its patch was sent). The release
  is still in production with passing real smoke checks: clear the
  quarantine after checking, then arm a new drill.
- **Off unless armed.** Nothing changes for any delivery until an operator
  arms a drill. There is no chart value or installer flag.

### Running a failure drill

From the delivery controller's own pod, as for a [quarantine
clear](#clear-a-quarantine) (its image has no shell; the command runs the
controller binary with its own database identity, and prints no
credential):

```bash
controller=$(kubectl -n ai-sdlc-runtime get deploy -l app.kubernetes.io/component=delivery-controller -o name)

# 1. Arm a one-shot smoke drill for the module's next delivery.
kubectl -n ai-sdlc-runtime exec "$controller" -- /component arm-drill \
  --module rest-villains --actor <operator> \
  --note "Q4 rollback drill, ticket OPS-123" --expires-in 4h

# 2. Merge a change of the module (or wait for the next one), then follow the
#    lane on the flow console: smoke passes, drill fails, rollback completes.

# 3. Read the evidence.
kubectl -n ai-sdlc-runtime exec "$controller" -- /component list-drills
```

Before arming:

- the module is delivered normally (no quarantine holds it:
  `list-quarantines` is empty for it) and its smoke paths answer;
- its Deployment runs an image of the pinned registry by digest (the
  delivery starts only then), which the rollback restores;
- nobody depends on the change being released that hour: it is rolled back
  and arrives with the module's next merge.

`arm-drill` prints `ai-sdlc.delivery-drill/v1` JSON with the drill id,
module, kind, `state` (`armed`), actor, note, `armedAt`, `expiresAt` and
`recorded`. Arming a module that already has an armed drill records nothing
(`recorded: false`) and answers the armed drill. Only a module of the
installed manifest's delivery section is accepted.

`list-drills` prints `ai-sdlc.delivery-drills/v1` JSON, newest first (at
most 100): each drill with its `state` (`armed`, `consumed` or `expired`),
who armed it and why, and, once consumed, `usedAt` and the consuming run
with its `runState`, `reason` and `cause`. A passed drill reads
`consumed`, `runState: failed`, `reason: rolled-back`,
`cause: drill-smoke-failed`.

The drill's evidence:

- the journal: the `delivery_drills` and `delivery_drill_uses` rows (who,
  why, when, which run),
  and the run's effects: `smoke` succeeded, `drill` failed
  `drill-smoke-failed`, `rollback` succeeded (its intent names the restored
  previous image), `recovery` succeeded;
- the controller log line `delivery-drill-injected ...` and the run's
  terminal line;
- the flow console lane (`drill` step, rollback, deploy verdict), its andon
  incident labelled as a drill, and the factory's DORA block (`drills`,
  `drillsRolledBack`; see [flow-console.md](flow-console.md#factory-view));
- the Deployment itself: `kubectl -n <production namespace> get deploy <deployment> -o jsonpath='{.spec.template.spec.containers[*].image}'`,
  with the module's `deployment` and namespace from the manifest's
  `delivery` section (not the module name), shows the previous image by
  digest again.

**Who may arm a drill (threat model).** As for approvals, whoever can
`kubectl exec` into the controller's pod (or holds its database credential)
can arm a drill, because the controller's own role holds the insert. A drill
can only roll a module back to the image it ran before the release, by the
same path as a real failure: it never changes an image to one the
controller would not deploy, and it cannot stop a real failure from being
recorded. The actor and note are stated, not verified; the API server's
audit log records the exec.

**DORA.** A drilled change whose rollback did not fail is not a change
failure: the flow console leaves it out of the change failure rate, the
deployment count and the time to restore, and counts it separately
(`dora.drills`, `dora.drillsRolledBack`). A drill whose rollback failed
(`rollback-uncertain`, `recovery-failed`) is a real production incident: it
counts as a change failure from the failed rollback (restored or open like
any other), the andon labels it as a real failed rollback during a drill
(`drillRollbackFailed`), never as an injected failure, and it holds its
module like any other quarantine.

## Dependency refresh

Part of [epic #1035](https://github.com/os-santiago/ai-sdlc/issues/1035)
step 4 ([#1041](https://github.com/os-santiago/ai-sdlc/issues/1041)).
`maven-image` and later `build_test` runs are offline against the
repository's shared Tekton Maven cache (`ai-sdlc-ci-maven-cache-<digest>`). A
merge that moves a dependency to a release the cache does not hold yet (a
vulnerability fix, for example) would fail its image build with missing
dependencies.

**When.** Only with the chart value `delivery.dependencyRefresh`, which the
installer sets with `--delivery` and either the in-cluster
[repository manager](repository-manager.md) (`--repository-manager nexus`) or
an external one whose consumer egress is pinned
(`--repository-manager-url` with `--repository-manager-egress-cidr`). An
external manager without pinned networks would let the fill reach any public
address on the manager's port, so the refresh stays off and the plan says so.
The installed `maven-dependencies` Task then carries the egress label
`ai-sdlc.io/ci-egress: repository-manager` instead of `fetch`: the in-cluster
manager's pods only, or DNS and the external manager's port on the given
networks. Its settings come from the `ai-sdlc-maven-settings` ConfigMap.
Without a repository manager the controller never writes the cache, as
before.

**Readiness, before any claim.** With `delivery.dependencyRefresh`, a
manifest whose verification protects no POM is refused first: the poll
claims nothing (`delivery-refresh-unprotected`) and reads nothing from the
cluster, so a merge's run stays queued until the manifest or the setting
is fixed ([trust decision](#dependency-refresh)). Otherwise every
poll first reads the installed `maven-dependencies` Task and the
`ai-sdlc-maven-settings` ConfigMap (`get`s limited by `resourceNames`, granted
only with the setting). Until the Task's egress label is `repository-manager`
and the settings hold a `settings.xml`, the controller claims nothing
(`delivery-refresh-not-ready`): new merges are still recorded and their runs
stay queued. The installer publishes the settings after the chart (the
in-cluster manager's URL is its Service's cluster IP), so a merge waiting
during an install is delivered once they exist instead of failing. This
also holds deliveries that would not refresh; a Task re-applied in the
public-HTTPS mode, or removed settings, stops all deliveries until fixed.
The same check runs again after the claim, before the first fill — read up
to three times, with the poll interval and a claim renewal between
attempts (below) — and a change, or a read still failing, in between fails
the run with `dependency-refresh-failed` before any effect.

**Trigger.** After the source is re-verified, and before `pipeline-run`, when
a verified changed path of the merge matches a dependency key glob: the
manifest's `verification.dependencies.keyGlobs`, or `**/pom.xml`, `.mvn/**`,
`mvnw`, `mvnw.cmd` when the manifest declares none
(`project.Manifest.DependencyKeyGlobs`). A code-only merge builds at once.
A changed key file that no delivery module's `paths` match (the root
`pom.xml`, for example) can change every module's dependency set, so such a
merge selects every module even when it also changes one module's code, and
each module's run refreshes before its image.

**What.** For the claimed module, with its reviewed `tekton.modules` entry
(services, Maven arguments, browser variant):

1. `dependency-refresh`: the `ai-sdlc-maven-dependencies` PipelineRun
   `delivery-deps-<24 hex of the run>`;
2. for a browser module, `dependency-refresh-browser`: the
   `ai-sdlc-maven-dependencies-browser` PipelineRun `delivery-depsb-<24 hex>`,
   so the cache also holds the Playwright image's Maven plugins (the order
   `tools/tekton_ci_run.py` uses).

Each run fills the module at the merge commit into the repository's own
cache, writable, with `maven-mirror-url` empty, the token-free runner account,
restricted pods, a fresh source claim and the **no-tests** resolution:

- `mvn -DskipTests -DskipITs verify` (compile and package; the test phase is skipped unless the POM overrides it);
- the pinned `maven-dependency-plugin:3.8.1` `resolve` and `resolve-plugins`
  (every declared dependency in every scope, and every plugin);
- `quarkus:go-offline` when the POM declares the Quarkus plugin (the
  dependencies Quarkus resolves itself for code generation and test mode);
- `dependency:get` of the test provider surefire would select for each
  surefire and failsafe plugin version: `surefire-junit-platform` (and
  `junit-platform-launcher` for each JUnit Platform engine version) when an
  engine is on a test classpath, otherwise `surefire-junit4` and
  `surefire-junit47` when `junit:junit` is, plus `surefire-testng` when
  TestNG is; nothing when no framework is found. Surefire fetches these
  lazily at test time, so a run with tests skipped would not. The listings
  accumulate over every project of a reactor (`appendOutput`).

**Trust decision.** The test phase is skipped by default
(`-DskipTests -DskipITs`; a POM can still override that, for example with
surefire `<skipTests>false</skipTests>` or `<skip>`). Whatever the reviewed
merged build binds to compile and package does run, and that can include
repository code: build plugins and extensions (exec, antrun, frontend or
Quinoa, which runs npm scripts), Quarkus augmentation (`quarkus:build`
loads application classes), and annotation processors built in the reactor.
It runs outside the sandbox (the sandbox runtime class has no network), with
egress to the manager only, write access to the shared cache, and, for an
external manager with a reader credential, that credential in its
environment. The trust boundary is the build definition itself, **when the manifest
protects it**: with `verification.dependencies` (whose `keyGlobs` cover the
POMs) or entries in `harnessGlobs`, the only change a candidate can make to
a POM is a release version bump of a dependency the base already declares,
after verification and review; any other build change is refused as
`harness-changed`. Maven also reads `extensions.xml`, `maven.config` and
`jvm.config` from the repository root's `.mvn` directory, so the same
guard must cover `.mvn/**` at the root: the refresh exports
`MAVEN_BASEDIR` as the checkout root, so a module's own `.mvn` is never read and only the root copy is load-bearing.
A manifest that declares neither guard gives the verifier no such
protection: a candidate could then change plugins in a POM or add `.mvn`
hooks, and the refresh would run them. The refresh's own default globs
(below) only decide when to refresh; they add no protection to
verification. The installer therefore refuses the refresh for a manifest
that does not protect its POMs and root `.mvn`, and a controller the
setting reaches anyway claims nothing
(`delivery-refresh-unprotected`, before the readiness check, so it reads
nothing from the cluster): merges stay queued until the manifest or the
setting is fixed. The
revision is a verified merge, and the admission policy pins the module's
reviewed services and Maven arguments and the no-tests mode. This narrows,
but does not change, the trust of an operator fill of the base head, which
also runs the tests.

**Completeness.** Checked on 2026-12-07 with the pinned Maven image against
`quarkus-super-heroes` `rest-villains` (Quarkus 3.40.1, surefire 3.6.0,
JUnit Platform 6.1.3): this sequence into an empty cache, then, with the
network off (`--network none`) and the cache as a read-only tail:

- `mvn -o -DskipTests -DskipITs clean verify` (what `maven-image` packages)
  succeeded;
- `mvn -o clean verify` with the module's test arguments and the task's
  environment (`QUARKUS_DEVSERVICES_ENABLED=false`; what `build_test` runs)
  forked surefire through the JUnit Platform provider, discovered 88 tests
  and completed Quarkus' test augmentation; the application then failed to
  start only because no database was running (1 error, 87 skipped), with no
  unresolved artifact;
- both wrote 0 bytes to the pod-local head repository, so nothing was
  missing from the cache.

The fill itself ran no test (no `Tests run` line). A plain `resolve` alone failed
(`quarkus-bom-quarkus-platform-properties`), and adding only
`quarkus:go-offline` still failed (`commons-cli` for code generation), which
is why the sequence starts with the packaging build. Other plugin families
that resolve artifacts lazily at test time are not covered; a missing
artifact makes the offline build fail with `missingDependencies`, never
reach the network.

**Journal, bounds and idempotency.** Each fill is an effect of the run
(migration 0062), written as an intent naming the PipelineRun before it is
created, and completed once:

- succeeded when the pipeline succeeded at the merge commit and Maven exited
  0 (test failures are ignored by the task; a resolution failure is not);
- `dependency-refresh-failed` otherwise, or when the create is refused;
- `dependency-refresh-timeout` after 70 minutes per fill (the pipeline's own
  timeout is one hour). The controller cannot cancel a PipelineRun (no
  patch): the delivery run ends, but the fill keeps running, and writing the
  cache, until it finishes or reaches that timeout. What it writes is still
  only what the merged POM resolves.

**After a controller crash or a lapsed claim** the run is recovered as
`expired` (a fill changes no production state) and is never claimed again,
so its refresh is not retried. A fill that was still running completes on
its own. Only a later merge of the module that again touches the key files
refreshes again; otherwise rerun the fill by hand:
`python3 tools/tekton_ci_run.py maven-dependencies --resolution no-tests ...`
on the base head.

A failed or slow refresh fails the delivery run with the same reason, before
any image is built or production is touched. A lost create response is
reconciled by the deterministic name (an owned run continues, a confirmed
absence fails, an unknown answer quarantines as `uncertain` with the intent
open), as for the image build. The effects are at most once per run; a later
merge's run refreshes again. Filling is additive for released artifacts:
a release path never changes content, so repeating a fill, or filling at an
older merge after a newer one, cannot remove or alter what another build
needs. That holds because the manager serves releases only: the in-cluster
manager refuses snapshots, and an external manager must be configured as a
release-only group (as [its guide](repository-manager.md#an-existing-nexus-or-artifactory)
requires); the consumer settings cannot enforce that for an external one,
and a `-SNAPSHOT` path refilled from it could change under a later offline
build.

**Carried obligations.** A run also refreshes, even when its own changed
paths touch no key file, while an older merge of the module never built:
its run was superseded by this one, or stopped, failed or quarantined before
its image, after the newest run of the module whose build or refresh
succeeded (`store.DeliveryRefreshPending`, a read of the journal). This run's
tree carries that merge's dependency change, its changed paths do not.

**Readiness after the claim** is read up to three times, with the poll
interval and a claim renewal between attempts, so a transient API error does
not end the merge's only run; a Task really out of repository-manager mode
still fails it.

**Why the merge commit and not the base head.** The task's rule is "trusted
base revisions only": `tools/tekton_ci_run.py` reads the current base-branch
head because an operator names the revision by hand. The controller instead
fills exactly the revision whose merged record it verified again at claim
time (signed authority, receipt and evidence digests): reviewed code that
entered the base branch through the merge gate. The controller has no forge
access to read the head, and filling the merged revision is what its own
image build needs.

**Authority.** RBAC adds only the `get` of the `maven-dependencies` Task and
of the `ai-sdlc-maven-settings` ConfigMap (above) to `create/get` on
PipelineRuns. The catalog
policy `ai-sdlc-ci-pipelineruns` admits `maven-dependencies` (plain and
`-browser`) for cluster administrators and this service account. The chart
renders the dependency pipelines into this account's
`ai-sdlc-delivery-controller-pipelineruns` policy only with
`delivery.dependencyRefresh`, and then requires:

- the policy repository's own cache claim (for every pipeline, also the
  image build);
- only the parameters `repository`, `revision`, `module`, `services`,
  `maven-args`, `maven-mirror-url` (empty) and `resolution` (`no-tests`);
- a manifest delivery module with exactly its reviewed `tekton.modules`
  services and Maven arguments;
- the `-browser` variant only for a module with browser tests.

The expressions live in `files/delivery-dependency-validations.yaml` and are
CEL-tested in `internal/tektontasks/delivery_dependency_cel_test.go`, in an
environment that requires homogeneous literals as the API server's does.

**Delivery modules only.** The refresh fills the claimed delivery module.
A `tekton.modules` entry that is not a delivery module (built only by
`build_test`) is not filled; run `tekton_ci_run.py maven-dependencies` for it
after such a merge.

**Not covered.** A merge made outside ai-sdlc (a person merging a POM change)
has no merged record, so the controller neither delivers nor refreshes it;
run `tools/tekton_ci_run.py maven-dependencies` on the new base head. The
verifier's sealed `deps-<key>` cache is a separate, operator-run step
(`tools/dependency_cache_install.py refresh`, see
[dependency cache](dependency-cache.md#refreshing-after-a-merge)).

## Journal (migrations 0052, 0062, 0063, 0064, 0065, 0066 and 0073)

`delivery_runs`:

- one row per (merge, module), inserted only for a merged record at its merge
  time;
- states `queued`, `claimed` (exactly once, under a fresh token), then one
  terminal state: `succeeded`, `failed`, `stopped` or `quarantined`; with the
  approval gate (0065), a claimed run may park once as `awaiting-approval`
  (open, at stage `deploy`, no claim) and is claimed again under a fresh
  token or superseded;
- every terminal state other than `succeeded` carries a closed reason, and a
  rollback also carries its cause; 0073 adds the `policy-frozen` reason (the
  freeze re-check before the production patch);
- terminal rows are immutable (row policy);
- a trigger (`delivery_run_transition`) enforces the lifecycle for every
  writer:
  - identity columns never change;
  - queued becomes claimed or stopped;
  - a claim keeps its token and never returns to the queue;
  - a lapsed claim only ends (it is never renewed or re-claimed);
  - only a live claim at stage `deploy`, with an open `approval` effect
    naming the image of its succeeded release and no `patch` effect, parks as `awaiting-approval`,
    releasing its token; a held run keeps its stage and is claimed again or
    superseded, nothing else (0065);
  - succeeded requires a succeeded smoke check. The trigger does not know
    the soak window (the manifest is not in the database): the controller
    finishes a soaked run as succeeded only after its `soak` effect
    succeeded;
  - a second trigger (`delivery_run_drill`, 0066) refuses the cause
    `drill-smoke-failed` without a failed `drill` effect, any other cause
    for a run with one, and `succeeded` for a drilled run.

  The function names its tables with their schema and fixes its search path
  (`pg_catalog, public, pg_temp`), so a temporary table can never stand in
  for a journal table. Role provisioning also revokes the delivery role's
  own TEMPORARY grant; PUBLIC keeps PostgreSQL's default (other components'
  tests rely on it), so the role still inherits that privilege.

`delivery_effects`:

- one row per (run, kind); 0062 adds the kinds `dependency-refresh` and
  `dependency-refresh-browser`, and the diagnostics and run reasons
  `dependency-refresh-failed` and `dependency-refresh-timeout`; 0063 adds
  the kind `soak`, and the diagnostics and rollback causes
  `soak-smoke-failed`, `soak-restart` and `soak-unready`; 0065 adds the kind
  `approval` (its intent names the released image), the diagnostic and run
  reason `approval-expired`, and refuses a `patch` intent of a run with an
  `approval` effect unless an approval names the patched image and no newer
  run of the module was claimed, held or finished, a succeeded `approval`
  effect without an approval, and any change of an effect's recorded image;
  0066 adds the kind `drill` (only open or failed `drill-smoke-failed`, and
  only for a run that used a drill: trigger `delivery_effect_drill`), the
  diagnostic and rollback cause `drill-smoke-failed`, which no other kind
  carries;
- written as an intent under the live claim before the effect is sent;
- completed once with `succeeded`, `failed` (with a closed diagnostic) or
  `not-sent`;
- the release effect carries the release record.

`delivery_quarantine_clears` (0064):

- one immutable row per cleared quarantined run: `run_id`, `actor`, `note`
  and `cleared_at` (the database time; not granted);
- the INSERT policy admits only a run in state `quarantined`; no UPDATE or
  DELETE grant exists for any role;
- the flow console reads only `run_id` and `cleared_at`.

`delivery_approvals` (0065):

- one immutable row per approved held run: `run_id`, `image` (the released
  digest the hold names), `actor`, `note` and `approved_at` (the database
  time; not granted);
- the INSERT policy admits only a run in state `awaiting-approval` and the
  image of its open `approval` effect; no UPDATE or DELETE grant exists for
  any role;
- the flow console is granted nothing on it.

`delivery_drills` and `delivery_drill_uses` (0066):

- one immutable row per armed drill: `id`, `repository`, `module`, `kind`
  (`smoke`), `actor`, `note`, `armed_at` (the arming statement's database time; not granted)
  and `expires_at` (after `armed_at`, at most 7 days later). The INSERT
  policy refuses an expiry in the past, and a trigger
  (`delivery_drill_one_armed`) serializes arming per module with a
  transaction advisory lock and refuses a second armed (unused, unexpired)
  drill of the module, so concurrent inserts cannot both pass;
- one immutable row per use: `drill_id` (primary key: used once), `run_id`
  (unique: one drill per run) and `used_at`. The INSERT policy admits only a
  live claimed run of the drill's repository and module at
  `production-verify`, before the drill expires, with a succeeded `smoke`
  effect and no `soak`, `rollback` or `drill` effect;
- no UPDATE or DELETE grant exists for any role, and the flow console is
  granted nothing on them: it reads the drill from the `drill` effect and
  the run's cause.

The role `aisdlc_delivery_controller` exists only while `passwords.json`
names it. Its grants (`store.deliveryPrivileges`):

- Owns the journal through column grants and the 0052 row policies, and
  inserts quarantine clears (`run_id, actor, note`) under the 0064 policies
  and approvals (`run_id, image, actor, note`) under the 0065 policies, and
  arms drills (`id, repository, module, kind, actor, note, expires_at`) and
  records their use (`drill_id, run_id`) under the 0066 policies.
- Reads:
  - `merged_records` and `merge_requests`;
  - `id, candidate_id, repository, payload` of `publication_requests`;
  - `request_id, delta_sha256, delta` of `execution_candidates`;
  - the round lineage columns of `external_review_rounds`.
- Two column grants exist only because another row policy's subquery needs
  them, and they show no row: `external_repair_executions` and
  `execution_requests` both force row security, and no policy names this
  role.
- It holds no outbox, inbox, nonce or identity privilege.

The flow console reads these columns (`store.flowConsoleColumns`):

- runs: id, merge, module, repository, issue, merge commit, state, stage,
  reason, cause and times;
- effects: kind, outcome, diagnostic, image and times.

It never reads the claim token, PipelineRun or Deployment names and UIDs, the
previous image or the release record.

Upgrade fence: 0052 is admitted as missing by its own reviewed list
(`DeliveryJournalMigrations`), and a claimed run is in-flight work that the
configuration fence refuses. 0062 and 0063 each only relax three checks
(`RelaxationMigrations`), so a configuration upgrade applies them in place.
0064 and 0065 are each admitted by their own reviewed list
(`DeliveryQuarantineMigrations`, `DeliveryApprovalMigrations`): 0065 replaces
the run lifecycle function and the run progress and effect policies, so it
is not a relaxation, but no existing row changes meaning. A run held for
approval sent nothing and holds no claim, so, like a queued run, it does not
block an upgrade. 0066 is admitted by its own reviewed list
(`DeliveryDrillMigrations`): it adds two tables, a check and three triggers and
replaces no function or policy; an armed drill is not work (it changes
nothing until a claimed run, which the fence refuses, uses it).

## Flow events

The console derives `ai-sdlc.flow-event/v3` events from the journal. v2 and
v1 recordings still decode. The progress bar's milestones 8 to 11 (built,
released, deployed, production-verified) read them by the outer-loop rules
in [flow-console.md](flow-console.md) ("Outer-loop event contract").

Every event:

- has component `delivery-controller` and stage `build`, `release`, `deploy`
  or `production-verify`;
- is on the merged issue's lane (repository and issue, with the merged
  candidate's work item and attempt when readable);
- carries the attribute `revision`, the first 12 hex characters of the merge
  commit, which identifies the delivered change;
- carries `module` and `run` (except the run start), and `image`, the
  released digest's first 12 hex characters, once the module's image
  exists. `run` is the module's delivery run, the first 12 hex characters
  of the hash in its id (`delivery-<hash>`): it tells apart two runs of the
  same module and revision, for example a drilled run and a later delivery
  of the same revision.

**Run start.** Each run (one merge's revision) starts with stage `build`,
step `plan`, kind `started`. It carries `revision`, `modules` (the run's
module names sorted and joined by `:`) and `moduleCount`. It comes before
any module event of that revision. The flow-event value pattern rules out
commas, and the list must fit in 64 characters. A merge whose selected
modules do not fit is not delivered: every module is recorded stopped with
`module-plan-too-long`.

**Lane and attempt.** Events are on the merged issue's lane with the
delivered work item. `attempt` is the module's delivery attempt within the
revision, always 1, because nothing is retried.

**Steps** after the run start, per module:

| Step | Kinds | When |
| --- | --- | --- |
| `pipeline` (build) | started | the PipelineRun intent |
| `push` (build) | progressed | the pipeline returned the image |
| `patch` (deploy) | started, progressed | the patch intent, then the applied patch |
| `rollout` (deploy) | started, progressed | the rollout check; a failed rollout is progressed with `rollout-timeout` or `rollout-failed` and attribute `rollout` |
| `smoke` (production-verify) | started, progressed | the smoke checks; a failure is progressed with `smoke-failed` |
| `drill` (production-verify) | progressed with `drill-smoke-failed` | only with an operator's [failure drill](#failure-drill), after the passing smoke step (progress only then); the production-verify verdict fails with `drill-smoke-failed`, and the rollback that follows carries it as attribute `reason` |
| `soak` (production-verify) | started, progressed | only with a soak window: the soak start, then its end; a failure is progressed with `soak-smoke-failed`, `soak-restart` or `soak-unready`. With a soak, the passing smoke step is progress only and the production-verify verdict follows the soak |
| `verdict` (every stage reached) | completed, or failed with the diagnostic | the stage's outcome: `build-failed`, `build-timeout`, `image-push-failed`, `registry-unavailable`, `digest-mismatch`, `revision-mismatch`, `patch-precondition`, `patch-failed`, `smoke-failed`, `soak-smoke-failed`, `soak-restart`, `soak-unready`, `drill-smoke-failed` |
| `rollback` (deploy) | started; then completed with `rolled-back`, or quarantined with `rollback-uncertain` or `recovery-failed` | after a failed rollout, smoke check, soak or drill; attributes `rollback` and `reason` (the cause). A rollback reports only on this step, never on `rollout` |
| `approval` (deploy) | blocked with `awaiting-approval`; then progressed with `approved` or `approval-expired` | only with the [approval gate](#approval-gate): the hold start, then the approval that resumed the run or the deadline that stopped it (the stopped-safely deploy verdict `approval-expired` follows). The progressed `approved` ends the block |
| `hold` (build) | blocked with `module-quarantined` | a queued run held by a quarantine of its module, at the later of its creation and the quarantine; like a stale wait, the event exists only while the run is held (the claim ends it) |
| `quarantine` (the quarantined stage) | progressed with `quarantine-cleared` | an operator's clear of the quarantined run, at the clear time |

The rules a consumer can rely on:

- **Rollback.** After a rollback, the module's newest event is the deploy
  `verdict`, failed with the rollback's diagnostic (`rolled-back`,
  `rollback-uncertain` or `recovery-failed`), with the failure it answered as
  attribute `reason`. A claim that lapsed during a rollback (recovered as
  `uncertain`) reads `rollback-uncertain` on the rollback step and the
  verdict, with `reason=uncertain`.
- **Clock.** Every event time is a database time of the journal
  (`clock_timestamp()` of the run, effect and finish rows), or 1 ms after the
  module's previous event. No outer event is earlier than its merge, and no
  event uses the controller's clock.
- **Blocks.** The blocks are a held run (`hold`, `module-quarantined`) and
  a run awaiting approval (`approval`, `awaiting-approval`, ended by its
  progressed `approved` or `approval-expired`).
  It is not resumed by a `retried` event: the claim of the run ends it (the
  event is no longer derived, and the run's later `pipeline` `started` ends
  the block for a consumer that kept the event). An
  uncertain outcome is a terminal quarantine.
- **Stops.** A run stopped without a stage verdict is a `verdict` of the
  stage where it stopped:
  - kind `stopped-safely`: `superseded`, `environment-mismatch`,
    `registry-mismatch`, `no-changed-paths`, `module-plan-too-long`,
    `module-unknown`, `module-unselected` (the current manifest no longer
    selects the module for the merge's changed paths), `source-unverified`
    (the claimed row does not match its re-verified merged record),
    `deployment-unavailable` (the Deployment could not be read; nothing
    was patched), `expired`, `approval-expired` (no approval before the
    deadline; nothing was patched), `policy-frozen` (the authority freeze
    was set after the run was claimed or resumed; nothing was patched);
  - kind `quarantined`: `uncertain`.
- **No retries.** Nothing is `started` or `waiting` after a stop: the
  controller never retries a run.
- **Supersede.** `stopped-safely` with `superseded` ends the older run. That
  run's lane then also shows the newest later run of the module that entered
  the queue (never one refused before any claim), which carries the older
  change: its run start and the events of every module in its plan, without
  a work item. There is no `carries` attribute: the newer revision decides.
- **Ordering.** Within a lane and module, event times strictly increase (an
  event that would share an instant is moved 1 ms later). The order never
  depends on event ids, which are stable digests of the journal facts.

The fixture `runtime/k8s/components/flow-console/fixtures/delivery-outer-loop.jsonl`
records the pinned contract: a two-module delivery in which rest-heroes is
verified and rest-villains is rolled back after a smoke failure, plus a
superseded older run with the newer run shown on its lane.
`TestDeliveryEventsPinTheOuterLoopContract` checks the exact sequence of each
lane.

## Kubernetes authority

The chart's `templates/delivery.yaml` renders only with `delivery.enabled`.

**Production namespace.** A Role grants:

- `get/list/watch` on `deployments`, `replicasets` and `pods`;
- `patch` on `deployments` limited to the manifest modules' Deployment names
  (`resourceNames`).

**`ai-sdlc-ci`.** A Role grants only `create/get` on `pipelineruns` (and,
with `delivery.dependencyRefresh`, `get` on the Task `maven-dependencies` and
the ConfigMap `ai-sdlc-maven-settings`):
no list, watch, update, cancel, TaskRuns or Pods. Two admission policies limit what it
creates:

- the catalog policy `ai-sdlc-ci-pipelineruns` admits `ai-sdlc-maven-image`
  only for cluster administrators and this service account;
- the chart's `ai-sdlc-delivery-controller-pipelineruns` requires, for this
  account:
  - the pipeline `ai-sdlc-maven-image` (and, with
    `delivery.dependencyRefresh`, the `maven-dependencies` pipelines under
    the rules of [dependency refresh](#dependency-refresh));
  - the policy repository;
  - a manifest module;
  - a full 40-hex revision;
  - the policy repository's own Maven cache claim;
  - for the image: the manifest base image and the pinned registry's address
    (the chart value, or an IPv4 address on the pinned registry's port).

**Production Deployment updates.** RBAC `patch` alone would allow any
pod-template change of the named Deployments. The chart's
`ai-sdlc-delivery-controller-deployments` policy (failure policy `Fail`,
bound to the production namespace, matched to this service account)
therefore admits an UPDATE only when:

- the Deployment metadata, spec, pod template metadata and pod spec are
  unchanged, apart from containers' images;
- every container keeps its name and fields (at most four containers);
- a changed image is the Deployment's own module in the pinned registry,
  pinned by digest (a CEL map from Deployment name to module).

The expressions live in `files/delivery-deployment-validations.yaml`. They
are generated and CEL-tested in
`internal/tektontasks/delivery_deployment_cel_test.go`, and were checked on a
disposable kind cluster: an image change and the rollback are admitted, and
a tag, another module (a sibling module too), a command, replicas,
hostNetwork or a label are denied. A test compares the field lists with the
json fields of `corev1.PodSpec`, `corev1.Container` and
`appsv1.DeploymentSpec` (only `containers`, `image` and `template` are
handled separately), so a `k8s.io/api` update that adds a field fails CI
until the list is extended. A field that leaves `k8s.io/api` but that a
supported API server still serves stays compared as a retired field:
`workloadRef`, an alpha 1.35 field that 1.36 replaced with `schedulingGroup`.
The fields `schedulingGroup` (1.36) and `evictionResponders` (1.37) are compared like
every other field, so the controller can neither set, change nor remove
them (#1382).

**NetworkPolicy.** No ingress. Egress to:

- DNS and the database;
- the Kubernetes API (`candidate.apiServerCIDRs`, or
  `delivery.apiServerCIDRs`);
- the delivery registry pods (`ai-sdlc-delivery`, port 5000);
- the module ports in the production namespace.

The registry's own policy (production role) admits the controller's pods.

**Credentials.** The controller mounts no Secret: no identity, no push
credential, no forge credential. Pulls from the registry are anonymous. The
push credential stays mounted only in the `oci-image-append` push and attach
steps. The image pipeline also returns the image's SBOM referrer, its SHA-256
and component count ([Delivery SBOM](tekton-ci.md#delivery-sbom)); the
controller does not read these results yet.

## Limits

- **Alpha.** It has been tested with unit tests, DB-backed tests and fake
  Kubernetes, Tekton and registry clients. The end-to-end run on the live
  cluster is a separate validation step.
- **The release record is unsigned.**
- One delivery at a time (one replica). A run held for approval does not
  count: it holds no claim.
- The approval gate records who approved as the approver states it; the
  identity behind it is the Kubernetes identity allowed to exec into the
  controller pod (audit log), not a forge account, and anyone with that
  access or the controller's database credential can approve.
- An approved run whose resumed claim lapses is not held again: it stops
  `expired` (or quarantines `uncertain` after its patch), and its change
  needs a new merge of the module.
- A quarantine holds its module until an operator clears it; nothing clears
  it automatically. After an upgrade to 0064, a module whose newest
  quarantine has no later succeeded run is held at once.
- Managed Deployments must not use a HorizontalPodAutoscaler or any other
  writer of their spec: a scaling change bumps the generation, and the
  rollout check reports `rollout-failed` (then rolls back or quarantines).
  During a soak window, a ready pod removed for any reason (a scale-down, an
  eviction, a node drain) also fails the soak as `soak-unready`.
- The soak observes restarts and readiness of the module's pods and the
  smoke paths only; it reads no metrics, logs or error rates.
- A rollback restores the previous image by digest under its original
  repository, and the Deployment policy admits only manifest modules of the
  pinned registry. Managed Deployments must therefore start on such an image
  (the production role's bootstrap does). A delivery whose current image
  would not be an admissible rollback target does not start
  (`patch-precondition`); nothing is patched.
- The runtime namespace must be `ai-sdlc-runtime`: the CI admission rule and
  the registry ingress admit the controller there, and the chart refuses
  another.
- A merge older than the window is never delivered.
- An unrelated human merge is delivered only through its own merged record.
- Every rollout resets the demo data (`%prod` drop-and-create with
  `import.sql`).
- The registry speaks plain HTTP inside the cluster (demo grade).
- Task image digests are not part of the release record.
