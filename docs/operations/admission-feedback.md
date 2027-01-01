# Admission feedback

Admission decides, for every new revision of a labeled issue, whether work may
start. Before this feature, a decision other than `accepted` was visible only
to an operator: in the `admissions` table and, with the
[flow console](flow-console.md), as an `admission` step with the decision as
its diagnostic (the reasons are not shown). The console's factory view reads
a `needs-clarification` or `requires-decomposition` decision as an early
`admission-refused` stop awaiting the author, which a new admitted revision
resumes ([delivery funnel](flow-console.md#delivery-funnel), issue #1356). Nothing was written on the issue.
An issue written with `## Acceptance` instead of `## Acceptance criteria`
therefore waited hours until an operator looked at the database. That heading
is still refused, because it also heads sign-off notes, but its author now
gets a comment that names the heading to use.

Admission feedback posts **one comment on the issue** that names each problem
with a fixed reason code and says how to fix it. It is **on by default** for
the two newcomer paths, `./install.sh openshift up` and the quickstart's
`delivery` profile, whenever publication is on, and **off by default** for a
plain `./install.sh local` ([defaults](#openshift-beta-and-quickstart-defaults)).
Every default has an explicit opt-out ([turn it off](#turn-it-off)).
The same option, with the same defaults and opt-out, also enables
[stop feedback](#stop-feedback): one comment when an admitted issue's work
stops for good at generation or verification.

## What is posted

Only for decisions the issue author can act on:

| Decision | Commented | Why |
|---|---|---|
| `needs-clarification` | yes | Edit the issue |
| `requires-decomposition` | yes | Split the issue |
| `rejected` | yes, unless the issue is closed or its label or authorization was withdrawn | Rewrite the request |
| `needs-human` | no | It waits for a person, not the author |
| `accepted` | no | Work starts |

The comment is built only from fixed templates
(`runtime/k8s/internal/admissionfeedback`): a headline for the decision and
one line per reason code. It **never contains issue text**, not even a quoted
heading or criterion, because issue text is untrusted. Example:

```markdown
<!-- ai-sdlc:admission-feedback v1 -->
**ai-sdlc did not start work on this issue: it needs clarification.**

Admission decision: `needs-clarification`. To fix it:

- `acceptance-criteria-missing`: Add a section headed `## Acceptance criteria` with a bullet list (`- ...`), one observable outcome per bullet. `## AC`, `## Acceptance criterion` and `## Criterios de aceptación` are accepted too; `## Acceptance` alone is not, and a section without bullets does not count.

Edit the issue to fix it: ai-sdlc evaluates every new revision of the issue again; no new label or comment is needed. The required issue format is described in https://github.com/os-santiago/ai-sdlc/blob/main/docs/try-it.md#issue-format.

<sub>Posted once for this revision of the issue by ai-sdlc admission feedback.</sub>
```

The reason codes:

| Code | Rule |
|---|---|
| `acceptance-criteria-missing` | No acceptance heading, or no bullet under it ([issue format](../try-it.md#issue-format)) |
| `issue-too-short` | Title or description below the minimum length |
| `criterion-delivery-obligation` | A criterion is a delivery obligation (RV1) |
| `criterion-baseline-comparison` | A criterion needs the original source (RV2) |
| `operational-section` | A section carries operational or authority notes (RV3) |
| `criterion-operational-note` | Under a tolerated heading such as `## Acceptance Criteria:`, a criterion or the section holds an operational or authority note (RV3 applied to the criteria section) |
| `too-many-criteria` | More criteria than the contract allows per issue |
| `destructive-request` | Destructive, secret-disclosing or protection-bypass request |
| `guardrail-weakening` | The request may weaken tests, validation, monitoring or logging |
| `security-review-required` | Security or data boundary change |
| `authorization-missing` | No authorized actor applied the label |
| `issue-identity-missing` | Repository, number or revision missing (operator side) |
| `criteria-not-observable` | Every criterion is vague and names nothing concrete ([readiness](../../spec/definition-of-ready.md#readiness-rd1-rd4) RD2) |
| `criteria-contradictory` | Two criteria are the same statement with a different status code or limit (RD4) |
| `needs-split` | `requires-decomposition`: one explicit declaration (a title scope such as `fix(a,b,c)`, one `Module:`/`Modules:` line, or the first line of the issue form's module field) itself lists 3 or more known modules, or 2 or more that need more files than `publication.maxChangedFiles` holds ([scope fit](../../spec/definition-of-ready.md#scope-fit-rd5) RD5). The comment lists those modules |
| `scope-out-of-bounds` | `needs-clarification`: no file the issue names is inside the scope, and either every declared module is out of scope, or no declared module is in scope and the title or criteria name a file publication can never take (always denied such as `.github/`, a deny glob, or no allowed module) (RD5) |

A comment lists every code the evaluation found, so a `rejected` comment can
also list clarification codes.

### Advisories

Five codes are **advisory** (three readiness, two scope fit): they never stop work and never
change the decision, risk or reasons. The admission result reports them as
`warningCodes` (with position-only `warnings`, also in the
`/v1/admissions/evaluate` dry-run response). When the decision gets a comment
anyway, the comment lists them after the blocking codes, under "Also worth
fixing in the same edit (these alone do not stop work):", so the author fixes
everything in one edit. An accepted issue with advisories gets no comment.

| Code | Rule |
|---|---|
| `criterion-not-observable` | Some, not all, criteria are vague (RD2) |
| `module-not-named` | No module, component, file or endpoint is named (RD3) |
| `criteria-count-high` | More than 8 criteria and no `triggers.acceptance_criteria.max` (RD1) |
| `split-suggested` | Two modules declared, mentioned or named by a file, or a UI surface and an API or code surface of one module, the shape of quarkus-super-heroes #75 (an API contract and its implementation are one kind) (RD5) |
| `path-outside-scope` | Some file the issue names is outside `publication.allow`, but the evidence does not refuse (RD5) |

A comment needs at least one blocking code: advisories alone never render
one. The journal row holds the blocking and advisory codes together (at most
16; past that bound only the blocking codes are journaled, so advisories
never cost the author the comment).

### Scope fit (#1338)

Scope fit estimates, before any generation, whether the issue fits one change
of the repository's publication scope. It reads only the issue and the
reviewed project manifest the current policy binds (the digest-checked file
every component already mounts, or a built-in reference): the
`publication.allow` and `deny` globs, `maxChangedFiles`, the optional
`publication.outOfScopeModules`, the verification test globs and the Tekton
module and npm directories. It makes no model call and no forge call, and it
does not run when the policy binds no manifest.

A module name the manifest does not know is no evidence. A manifest that
lists the repository's other modules in `publication.outOfScopeModules`
(init-manifest writes it; issue #1353) makes them known as out of scope: an
issue whose explicit declarations (title scope, `Module:` line, module form
field) name only such modules, that names no file inside the scope, and
that names no in-scope module in a declaration context either (the rest of a
declaration line, as in `Module: ui-super-heroes (frontend) and
rest-villains` or `Module: ui-super-heroes, needs rest-villains endpoint`, a
`Services:`/`Components:` line, or the title), is refused as
`scope-out-of-bounds` before any generation. quarkus-super-heroes
#92 declared `ui-super-heroes` while the beta manifest published only
`rest-heroes` and `rest-villains`: it was admitted and delivered as a change
to `rest-villains`; with `ui-super-heroes` listed it is refused. Only an
explicit declaration names an out-of-scope module: a mention, or a file path
in one, stays no evidence, and an entry the allow list reaches or that holds
a Tekton module or npm directory is ignored.

The comment never quotes the issue. A `needs-split` comment adds one line
naming the modules or surfaces it counted, as the manifest calls them (for
example `` `rest-heroes`, `rest-villains`, `rest-fights` ``): admission records
them in the decision's reason, and the release manager lists only names that
are modules or allow-glob prefixes of the manifest it holds itself, at most 6,
each a plain relative path. Past the comment's size bound the line is dropped.

Refusals rest only on unambiguous evidence: a single explicit declaration
listing the modules (needs-split), and paths publication can never take
(scope-out-of-bounds). Mentions (a title's other words, prose after a
declaration's list, `Services:`/`Components:` lines, form-field continuation
lines), declarations in excluded sections or negated lines, modules added up
across declarations, file paths in several modules, references to sibling
modules and files outside the allow list in an in-scope module are advisories
at most.

Calibration (read-only, every quarkus-super-heroes issue and every ai-sdlc
issue with criteria; every refusal checked by hand):

| Issues | Manifest | Refusals | Advisories |
|---|---|---|---|
| quarkus-super-heroes (44) | the OpenShift beta delivery manifest | 0 | 2 `split-suggested` (#75, #76) |
| quarkus-super-heroes (44) | `init-manifest` testdata (Java sources of three modules) | 0 | 22 `path-outside-scope` |
| quarkus-super-heroes (44) | Java-only proposal (`examples/quarkus-super-heroes-rest-villains.project.json`) | 0 | 11 `path-outside-scope` |
| ai-sdlc with criteria (298) | a manifest allowing the code directories | 1 (#91: criteria name only a `.github/workflows/` file, always denied) | 5 `split-suggested`, 17 `path-outside-scope` |

quarkus-super-heroes #75 and #76 are the same text for two modules; #76 was
delivered in 7 files and #75 needed about 9 against a limit of 8, so no text
rule can refuse one without the other, and both get the advisory.

### Readiness upgrade impact (#1340)

- **Decisions.** An issue whose criteria are all vague, or whose criteria
  contradict each other by the RD4 rule, is now
  `needs-clarification` instead of `accepted`. Every other issue keeps its
  decision; the delivered OpenShift beta issues (quarkus-super-heroes #76,
  #82, #83, #88, #89) and the evaluation corpus deliveries are fixtures that
  stay accepted with no code and no advisory (scope fit, #1338, adds only
  the `split-suggested` advisory to #76; see [scope fit](#scope-fit-1338)). Corpus v1's `fail-impossible`
  (contradictory examples) is now refused at admission; its definition
  accepts that stop and keeps the review stops for older runtimes.
- **Open issues.** Readiness applies to every admission from the upgrade on:
  each new intake generation (an issue edit, or the same content under a new
  authority revision, which an upgrade can cause) is evaluated with it. Work
  stays bound to the generation it was admitted under, exactly as before, so
  readiness adds no new way to stop a running lane; an open issue that fails
  RD2 or RD4 is refused, with feedback, the next time it is evaluated.
- **Versions.** The decision's `policyVersion` stays `1.0.0`: it is the
  repository contract's `spec` version, which the signed intake admission and
  the authority receipts require exactly, and readiness adds no contract
  field. The change is identified by the new fixed codes, as earlier
  admission rules were. The comment marker stays `v1`: the format only gains
  the advisory list.
- **Scope fit (#1338).** The same applies to RD5: an open issue whose
  single declaration lists 3 or more modules, or whose title and criteria
  name only files publication can never take, is refused the next time it is
  evaluated. Running lanes
  keep their generation. Corpus v1's `fail-denied-path` is now refused at
  admission (`scope-out-of-bounds`); its definition accepts that stop.
- **Upgrade admission-controller and release-manager together.** They ship
  in one chart and `helm upgrade` replaces both; do not pin one image back.
  During the rollout, a release manager older than the admission controller
  cannot render a row with a new code: that row is `superseded` and never
  posted (no wrong comment is sent, but that author gets no comment for that
  revision). No migration and no new grant are needed.

## Once per revision, at most once

The admission controller records a **pending** row in the `admission_feedback`
journal in the same signed transaction that records the decision. The release
manager sends it:

1. `pending`: recorded with the decision; holds only the decision and codes.
2. `intent`: set before the forge call, in its own committed transaction.
3. `sent` (with the comment ID), or `uncertain` when the call may have
   happened but its outcome is unknown, or `superseded`.

An intent is never sent again, so a comment is posted **at most once**. An
intent left by a stopped release manager becomes `uncertain` after 10 minutes
and is never retried. A pending row is `superseded`, and never sent, when:

- the issue changed since: its newest intake revision is another content
  revision, even before admission evaluated it. The label event, the
  authorizing actor and the issue state are part of the content revision;
- it was evaluated again with another decision or other reasons (and so
  other codes), for example after a configuration change made it ineligible;
- it waited longer than 7 days (for example recorded before the feature was
  disabled and found when it is re-enabled): late feedback is dropped, not
  posted.

The write fence re-checks the first two, and that the option is still
enabled, immediately before the forge call.

The journal adds nothing, without error, when:

- the issue content revision already has a row (a redelivery, or the same
  content evaluated again under a new authority revision);
- the issue's newest sent or uncertain comment has the same decision and
  codes (an edit that fixes nothing does not repeat the same comment, nor
  risk a duplicate of one that may have been posted);
- the issue already has 5 rows that were sent, are uncertain, pending or in
  flight (superseded rows do not count). This bound is for the issue's
  lifetime and does not reset when the decision changes: an issue that needs
  more than five rounds of feedback needs a person.

A comment is not an issue revision: intake ignores comments, so posting one
never re-triggers or blocks admission. Editing the issue creates a new
revision, which admission evaluates again as before.

A journal failure in the admission transaction (for example the grants are
not provisioned yet) is logged and rolled back to a savepoint: it never blocks
or changes the decision.

## Identity and credential

The release manager posts the comment with the **publication credential**
(`ai-sdlc-publication-client`) it already holds for its other forge writes:
pull requests, merges, review-thread replies (with
[external review repair](external-review-repair.md)) and closing the issue
after release. No component gains a credential: the intake's read credential
(`ai-sdlc-github-client`) is not used, and the admission controller never
calls the forge. This is why the feature requires `--publication`.

The comment appears under that credential's account. The installer imports it
from `gh auth token`, so it can be a person's account. GitHub needs the
`repo` scope (`public_repo` for a public repository) and write access to the
repository to create an issue comment. With `--admission-feedback`, the
installer verifies this when it imports or revalidates the publication
credential, from the scopes GitHub reports (`X-OAuth-Scopes`); a credential
that reports none, such as a fine-grained token, is refused rather than
assumed to have the permission. A request GitHub still refuses is recorded
`uncertain` and is not retried.

The writer (`admissionfeedback.Writer`) has one effect: create one comment on
one issue of the credential's repository. It never edits or deletes comments,
and never changes labels or the issue state.

## OpenShift beta and quickstart defaults

On the live OpenShift beta, an issue written with `## Expected` instead of
`## Acceptance criteria` stayed blocked with no visible reason. A team
installing ai-sdlc for the first time has no reason to look in the
`admissions` table, so the two paths built for newcomers turn the comment on:

| Path | Default | Opt out |
|---|---|---|
| `./install.sh openshift up` | on when `install.publication` is true (`examples/openshift-beta.json` sets `install.admissionFeedback: true` explicitly) | `"admissionFeedback": false` in the `install` block |
| `./install.sh quickstart`, profile `delivery` | on (`--admission-feedback` is passed to `plan` and `local`, recorded as `admissionFeedback: true` in `quickstart.json`) | `--no-admission-feedback`, recorded as `admissionFeedback: false` |
| `./install.sh local` | off | (enable with `--admission-feedback`) |

These entry-point defaults are named, with their reasons, in the option
registry (`ENTRY_DEFAULTS` in `tools/install_options.py`). `up` and quickstart
derive them from it, and the installation-mode contract tests check them.

Without publication, `up` leaves it off by default and refuses an explicit
`install.admissionFeedback: true`, before any change. The quickstart's
`shadow` and `maintenance` profiles never publish, so they never comment.

The plain installer keeps it off. Every outward forge write of
`./install.sh local` is gated behind an explicit option (`--publication`,
`--merge`, `--external-review-repair`): it is the building block that
evaluation kits and scripted installs pin flag by flag, so a new comment must
not appear under them silently. `up` and quickstart choose for the operator
already (they turn on publication, merge and the console), and the feedback
comment is what makes their admission decisions visible.

Before you rely on the default, know what it writes:

- the comment is public, on the repository's issue, under the publication
  credential's account. With `githubAuth: gh-cli` that is the account of your
  `gh` session, often a person's;
- at most one comment per issue revision and five per issue
  ([once per revision](#once-per-revision-at-most-once)), only from the fixed
  templates, never with issue text;
- the installer checks, when it imports or revalidates the publication
  credential, that the credential reports the `repo` (or `public_repo`)
  scope. A fine-grained token reports none and is refused with a message that
  names the opt-out.

**Upgrade impact.** Existing installations pick up the new default on their
next run:

- an OpenShift configuration file without `admissionFeedback`, with
  `install.publication`, turns the comment on at its next
  `./install.sh openshift up`;
- an existing quickstart `delivery` installation whose `quickstart.json` has
  no `admissionFeedback` field turns the comment on when you rerun
  `./install.sh quickstart --config quickstart.json` (the rerun records
  `admissionFeedback: true` in the file).

To keep it off, set `"admissionFeedback": false` in the file before the run.

**A fine-grained publication token fails the next run.** If the existing
installation's publication credential is a fine-grained token (for example
`gh` authenticated with `GH_TOKEN` set to one), that run is refused at the
installer's publication credential step. The refusal is not "before any
change": `up` has already applied its bootstrap tier (operators, sandbox
runtime, Group, namespaces, installer identity) and stops when
`./install.sh local` imports the credential, and the quickstart has already
created or reused the kind cluster. The refusal comes before the Helm
upgrade, so the runtime keeps its previous release, but the idempotent
preparation steps before it (including the credential import) have run.
Rerunning is safe. Set `admissionFeedback` to
`false`, or switch the `gh` session to an OAuth or classic token with the
`repo` scope, then run again.

## Turn it off

- OpenShift: set `"admissionFeedback": false` in the `install` block and run
  `./install.sh openshift up --config FILE` again.
- Quickstart: pass `--no-admission-feedback` on the first run. For an
  existing installation, set `"admissionFeedback": false` in its
  `quickstart.json` and rerun `./install.sh quickstart --config
  quickstart.json` (a flag that contradicts the file is refused, as for every
  quickstart answer).
- `./install.sh local`: run it again without `--admission-feedback`.

When it is off, nothing is journaled, the journal grants are revoked, and the
release manager runs no feedback step. Admission decisions are then visible
only in the [flow console](flow-console.md) and the `admissions` table.

## Enable it

```bash
./install.sh local ... --profile verification --independent-review --publication \
  --admission-feedback
```

`./install.sh openshift up` and the quickstart pass this flag for you
([defaults](#openshift-beta-and-quickstart-defaults)).
`--admission-feedback` requires `--publication` and is accepted only by `plan`
and `local` (not with `--configure-prepared`). It sets the chart value
`admissionFeedback.enabled`, which renders `AI_SDLC_ADMISSION_FEEDBACK=true` for
the components and the migrator only when `publication.enabled` is also true.
The migrator then grants:

- the admission controller: `SELECT` and `INSERT` of the row's key, decision
  and codes (`pending` only, by row security);
- the release manager: `SELECT` and `UPDATE` of the state, comment ID and
  times.

Neither role can change a row's issue, revision, decision, codes or reasons.
Disabling the option revokes the grants. A configuration upgrade refuses a
journal with a send in `intent` that started within the last 10 minutes (see
`store.AdmissionFeedbackMigrations`). An older intent is past any live send,
so a release manager stopped mid-send and a feature disabled since never
block upgrades.

## Stop feedback

An admitted issue can still end without a pull request: the generator
finishes without proposing a change, verification refuses the candidate and
its repair is spent, or a stage stops for an infrastructure reason. Before
issue #1327 the author saw nothing on the issue and could not tell a refusal
from a hang. With admission feedback enabled, the release manager also posts
**one comment** on the issue when its lane stops **terminally at generation
or verification**, or at review because the acceptance criteria cannot all
be met (`criterion-conflict`, issue #1022), because the review requested
changes and no repair is left (`review-changes-requested`, issue #1504), or
because the review stopped without a verdict (`review-stopped`, issue #1650).
There is no separate option: `--admission-feedback`
(`admissionFeedback.enabled`) enables both, and disabling it stops both. Stop
comments therefore follow the same defaults: on for `./install.sh openshift
up` and the quickstart's `delivery` profile when publication is on, off for a
plain `./install.sh local` ([defaults](#openshift-beta-and-quickstart-defaults)),
with the same opt-out ([turn it off](#turn-it-off)).

The comment names the stop with a fixed name, says in plain words what
happened and what the author can do, and how to retry. It is built from
fixed templates (`runtime/k8s/internal/stopfeedback`) selected by the stop
name, plus the lane's **flow identity**: its work item, attempt, issue
revision (intake generation) and stop time, all journal values. Each stop
comment says it is the current stop for the issue and replaces any earlier
stop comment there, so a reader can tell it from a stale comment of an
earlier lane (issue #1552). A verification stop's comment also names the
verification's [enumerated outcome](#verification-outcome). The comment
**never contains issue text, model or generator output, SCC output, test
names, test or compiler messages, paths, or the verification failure
summary**: the issue is public, and the failure summary stays internal to
repair. The stop name itself is chosen by fixed rules from
enumerated journal values, never by a model. Example:

```markdown
<!-- ai-sdlc:stop-feedback v1 -->
**ai-sdlc stopped work on this issue at generation.**

Stop: `generation-no-change`. The generator finished without proposing a change: it read this issue and the repository and found nothing it could change to meet the acceptance criteria.

Flow: work item `8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b`, attempt 1, issue revision 3, stopped at 2027-01-15T08:00:00Z. This is the current stop for this issue: it replaces any earlier ai-sdlc stop comment here.

What you can do: Make the acceptance criteria concrete and observable: name the behavior, endpoint, field or file that must change and the result a test can check. If the change already exists, say so or close the issue.

To try again, edit the issue if needed, then remove the trigger label, wait about 30 seconds and add it again (a maintainer the installation authorizes must apply it). The stops are described in https://github.com/os-santiago/ai-sdlc/blob/main/docs/operations/admission-feedback.md#stop-feedback.

<sub>Posted once for this attempt by ai-sdlc stop feedback. It contains no generated content.</sub>
```

The stops, all derived from enumerated journal values only:

| Stop | Stage | When | What the author can do |
|---|---|---|---|
| `generation-no-change` | generation | An initial generation (attempt 1) ended with SCC's no-change exit 10 ([no-change exit 10](executor-failure-diagnostics.md#no-change-exit-10)) | Make the acceptance criteria concrete and observable, or close the issue if the change exists |
| `repair-no-change` | generation | A verification repair exited 10, or a verification or review repair's net tree was unchanged ([a repair without a change](verification-repair.md#a-repair-without-a-change)); the comment says the change was sent back for repair, without naming the stage that sent it | Make the criteria demonstrable by a test that fails before and passes after the change, and unambiguous |
| `generation-stopped` | generation | Any other generation stop without a candidate (budget, crash, capture refusal, expiry, a review repair that exited 10). When the stopped attempt's [model-failure exit](executor-failure-diagnostics.md#model-failure-exit-27) recorded a model call stop the provider caused (issue #1634), the comment adds one fixed `Cause:` line naming the model provider: `model-provider-rate-limited` (the provider kept answering HTTP 429 past the gateway's retry window), `model-provider` (a provider failure or no answer in time) or `model-provider-request-too-large`. A call the provider never saw (`model-gateway`, issue #1747: the installation's model gateway refused it before forwarding it, or could not be reached) adds a `Cause:` line naming the model gateway instead, and an answer cut at the token limit with no retry available, its bounded retries spent or not confirmable (`model-answer-truncated`, issue #1846), one naming the answer token limit. A `model-deadline` stop, an older observation or a failed read adds none | Split a large request, or retry; ask the operator if it repeats. For a provider cause, retry later; the operator checks the provider's rate limits or quota, or widens the gateway's retry window |
| `verification-refused` | verification | Verification refused the candidate on its comparison (`comparison-failed`) and no repair can follow, for any refusal other than the next two rows' | Make each criterion observable by a test |
| `module-mismatch` | verification | A `verification-refused` stop whose stop record names the `module-mismatch` decision: every file the candidate changed is in a module other than the one the issue declares ([module mismatch refusals](verification-repair.md#module-mismatch-refusals)) | Check that the declared module is the one that must change; name the behavior it must show, or declare the right module |
| `already-satisfied-unconfirmed` | verification | A `verification-refused` stop whose refusal is the `no-failing-test` of an [unconfirmed already-satisfied decision](#already-satisfied-but-unconfirmed): tests the candidate wrote or changed for the criteria already passed on the current code (`evidence=new-tests`), and the independent check did not confirm it (`review=disagreed`, `uncertain` or `not-asked`) | Close the issue if the behavior already works; otherwise add a criterion that fails today (an input and the expected result that the current code gets wrong) |
| `already-satisfied-unconfirmed-modified` | verification | A `verification-refused` stop like `already-satisfied-unconfirmed`, except the candidate only updated existing test files (`evidence=modified-files`): the comment says the existing tests updated for the criteria already passed on the current code, not that tests were written for them (issue #1374) | Close the issue if the behavior already works; otherwise add a criterion that fails today (an input and the expected result that the current code gets wrong) |
| `verification-stopped` | verification | Verification failed for an infrastructure reason (`uncertain`, `expired`), or a queued verification was `rejected` because its authority proof no longer held | Retry later; ask the operator if it repeats |
| `criterion-conflict` | review | The independent review found that two acceptance criteria contradict each other, or that one cannot be met under the project's verification (for example it names a test level verification never runs, or one that cannot observe the behavior), and stopped without a repair ([criterion conflicts](independent-review-controller.md#criterion-conflicts)) | Reconcile the criteria: remove or reword the conflicting ones so that each can be shown by a test verification runs; ask for a behavior and its result rather than a test level |
| `review-stopped` | review | The independent review stopped without a verdict: `uncertain`, `expired`, at its step budget (`review-budget-exhausted`) or at its model provider (issue #1650; never a withdrawn authority, `revoked`). A review is one run per verified candidate, so the stop is terminal for the attempt. When the review's reason names a model call stop the provider caused ([model provider stops](review-model-guard.md#model-provider-stops)), the comment adds the same fixed `Cause:` line as a `generation-stopped` comment: `model-provider-rate-limited`, `model-provider` or `model-provider-request-too-large`. Before it, a review stop posted nothing, and the issue kept an earlier lane's stale comment as its current stop | Split a large request, or retry; ask the operator if it repeats. For a provider cause, retry later; the operator checks the provider's rate limits or quota, or widens the gateway's retry window |
| `review-changes-requested` | review | The independent review requested changes (`request-changes`) and no review repair can follow: the reviewed candidate is itself a repair child (the one repair was already spent, for example on verification) or the original attempt's request expired (issue #1504). The comment says the review found the change incomplete or incorrect against the acceptance criteria; it names no finding and carries none of the reviewer's text | Make the criteria cover the edge cases and error paths the change must handle, each as an input and an expected result; the operator can see the enumerated findings in the flow console ([enumerated findings](independent-review-controller.md#enumerated-findings)) |

### Already satisfied, but unconfirmed

Since issue #1337, a candidate whose only change is tests that already pass
on the base code (the repository-tests `already-satisfied` decision) is
recorded as resolved only when the independent reviewer confirms that the
tests show the acceptance criteria hold. Otherwise the verifier refuses it as
`no-failing-test`, and its stop log names the reviewer's outcome and the
evidence kind, for example
`refused-no-failing-test review=disagreed evidence=new-tests`. Before issue
#1371 the author then received the generic `verification-refused` comment,
which asks to make each criterion observable. That advice is misleading here:
the criteria were observable, and the tests that show them already pass on
the current code. The likely truth is that the work is already done.

The verifier therefore keeps the same two enumerated values in the
refusal's stop record (`verification_stops.review` and `evidence`,
migration 0079): `review` is `confirmed`, `disagreed`, `uncertain` or
`not-asked`, and `evidence` is `new-tests` or `modified-files`. They are
recorded only with a `no-failing-test` or `already-satisfied` decision, never
with reviewer text, and are empty for every other stop. The release manager
names the stop `already-satisfied-unconfirmed`, with the stage
`verification`, when a refused verification's stop record has the decision
`no-failing-test`, one of the two evidence kinds and a review outcome other
than `confirmed`. Every other refusal, including a `no-failing-test` without
that detail (a plain missing failing test, or a stop record written before
migration 0079), keeps the `verification-refused` comment. The comment is
still one fixed template with the flow identity, posted once for the attempt
(such a refusal records an empty failure summary, so no summary is shown):

```markdown
<!-- ai-sdlc:stop-feedback v1 -->
**ai-sdlc stopped work on this issue at verification.**

Stop: `already-satisfied-unconfirmed`. Tests written for these acceptance criteria already pass on the current code, so the requirement may already be met. The independent check did not confirm it, so the issue was not treated as done, and no repair is left.

Flow: work item `8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b`, attempt 1, issue revision 2, stopped at 2027-01-15T08:00:00Z. This is the current stop for this issue: it replaces any earlier ai-sdlc stop comment here.

What you can do: If the behavior already works, close the issue. If something is still missing, add an acceptance criterion that fails today: an input and the expected result that the current code gets wrong.

To try again, edit the issue if needed, then remove the trigger label, wait about 30 seconds and add it again (a maintainer the installation authorizes must apply it). The stops are described in https://github.com/os-santiago/ai-sdlc/blob/main/docs/operations/admission-feedback.md#stop-feedback.

<sub>Posted once for this attempt by ai-sdlc stop feedback. It contains no generated content.</sub>
```

A `modified-files` refusal is repairable: with verification repair enabled,
the repair is asked once for a test that fails on the base code, and only
the repair's own stop is commented (with this template if it ends the same
way). A `new-tests` refusal has no repair, so it is commented once it
settles.

The comment never includes the operator-only
[no-change diagnostic](executor-failure-diagnostics.md#no-change-diagnostic)
of a `generation-no-change` stop (#1331): the release manager is not granted
its columns, and the comment text does not depend on it.

A stop caused by a withdrawn authority (generation `authority-revoked`,
verification `revoked`: the label or authorization was removed, or the issue
closed) is never commented. Other review stops (a request for changes that a
repair can still follow, or an uncertain or expired review), and publication and
merge stops, are not covered, and neither is any stop of an
[external review repair](external-review-repair.md) child (attempts 2 to 5)
or of a work item that reached publication: such a lane still has a pull
request, so it ends at review, publication or merge.

**When a stop is terminal.** Each release manager feedback step (every 15
seconds) looks, for the credential's repository, at the newest attempt of
each work item:

- a generation stop counts once it has been the attempt's last change for 5
  minutes (`store.StopFeedbackGenerationSettle`, the
  [repository lane](repository-lanes.md) settle window): no stage continues a
  stopped generation;
- a verification refusal or stop counts once no repair was derived from it
  and none can be any more. No repair can be derived when the verified
  candidate is itself a repair child (a work item has one repair at most, and
  the verifier ends a refused repair as `terminal-rejection`: the flow
  console's `repair-refused`), when the verifier recorded a terminal repair
  hand-off outcome for the refusal (`terminal-rejection`, `not-authorized`,
  `no-test-report`, `exhausted`, `stale` or `expired`), or when the original
  attempt's request has expired (a verification repair is derived only
  before then). A refusal decided terminal by the first two rules counts
  once its last activity (the verification's creation or lease end, not the
  hand-off time) is 5 minutes old (the generation settle window); the
  terminal hand-off must already be recorded for the second rule to apply,
  so the comment never precedes the decision. One
  that is terminal only because the original request expired waits 30
  minutes (`store.StopFeedbackVerificationSettle`, the lane check's maximum
  idle time), since a forwarded repair's derivation can wait for a signed
  hand-off. Before issue #1552 every verification stop waited the 30 minutes,
  and a refusal whose hand-off was terminal on the original attempt waited
  for that attempt to expire, so the issue kept showing an earlier lane's
  stale comment. A refusal that gets a repair is not commented; the repair's
  own stop is;
- a review stopped as `criterion-conflict`, with its cleanup complete,
  counts once its last activity (creation or lease) is 5 minutes old (the
  same settle window as a generation stop): no repair or later stage
  follows it;
- a review stopped as `request-changes`, with its cleanup complete, counts
  as `review-changes-requested` by the same settle window once no review
  repair was derived from it and none can be any more: the reviewed
  candidate is itself a repair child, or the original attempt's request has
  expired (the verifier's repair hand-off records `terminal-rejection` or
  `expired` then). A request for changes that a repair follows is not
  commented; the repair's own stop is. When review repair is not
  authorized at all, the stop is commented only once the original
  request expires;
- a review stopped without a verdict (`uncertain`, `expired`,
  `review-budget-exhausted` or a `model-*` provider stop; not `revoked`),
  with its cleanup complete, counts as `review-stopped` by the same settle
  window (issue #1650);
- stops older than 24 hours are never commented, so enabling the option
  does not comment on old work.

The stop is reported only while it is still the issue's latest word: the
issue's newest intake revision is eligible and planning has processed it,
the work item is neither completed nor withdrawn and has no newer attempt,
and no other work item of the issue was planned or started a generation after
the stop (an earlier stopped lane of the same issue does not count). An issue
planned as several work items gets one comment per stopped work item, even
while its other work items continue.

**At most once.** The release manager records a row in the `stop_feedback`
journal (migration 0075; migration 0077 admits the `review` stage and its
`criterion-conflict` stop, and only together; migration 0079 admits the
`already-satisfied-unconfirmed` stop, at the `verification` stage only;
migration 0086 admits the `review-changes-requested` stop, at the `review`
stage only; migration 0093 admits the `review-stopped` stop, at the
`review` stage only) and sends it through the same states as admission
feedback: `pending`, `intent` before the forge call, then `sent`,
`uncertain` (final, never retried) or `superseded`. There is at most one row
per issue and work item, so repeated scans never add a second comment for the
same lane. A relabeled issue gets a new work item, so a new attempt that
stops again gets its own comment, up to 5 stop comments per issue
(`store.StopFeedbackPerIssue`; superseded rows do not count). An issue at
the bound is left out of the scan, so it never takes the place of another
issue's stop in a step's batch of 16. A pending row is
superseded, and never sent, when the stop is no longer current (above: for
example the issue was edited or relabeled, or a newer attempt started), the
stop itself is older than 24 hours, or the row waited longer than 24 hours.
The write fence re-checks currency and the option immediately before the
forge call; if it cannot read currency, the send is blocked and the row goes
back to `pending` instead of being superseded. An intent older than 10
minutes becomes `uncertain`.

### Verification outcome

A verification stop's comment names the stopped attempt's newest failed
verification by two closed-set values only, each checked against its set
before it is rendered:

- the stop record's decide reason (`verification_stops.decision`, for
  example `candidate-failed`, `regression` or `verification-timeout`);
- the verifier's terminal repair hand-off outcome
  (`verification_repair_handoffs.outcome`), with a fixed explanation:
  `terminal-rejection` (the repaired change was also refused, so the repair budget is spent),
  `not-authorized`, `no-test-report`, `exhausted`, `stale` or `expired`.

A value outside its set, a forwarded hand-off, or a failed read leaves the
outcome line out, and the comment is still sent. Example, from the run that
motivated issue #1552:

```markdown
Stop: `verification-refused`. Independent verification refused the proposed change: ...

Flow: work item `0b5e3c1a-2d4f-4a6b-9c8d-7e6f5a4b3c2d`, attempt 2, issue revision 7, stopped at 2026-12-20T20:23:37Z. This is the current stop for this issue: it replaces any earlier ai-sdlc stop comment here.

Outcome: verification decision `candidate-failed`; repair `terminal-rejection` (the repaired change was also refused, so the repair budget is spent).
```

The [verification failure summary](verification-failure-summary.md) (failing
test names, failure and compiler messages, paths) is never posted. It is
candidate-controlled repository data, and only the verifier's exact manifest
literals are filtered from it, so private fixture values could survive. The
release manager has no grant on it. The operator sees what failed in the
flow console and the verifier's logs.

**Grants.** With the option enabled, role provisioning also grants the
release manager `SELECT`, `INSERT` of the row's key, attempt, intake
generation, stage, stop and stop time (`pending` only, by row security) and
`UPDATE` of the state, comment ID and times on `stop_feedback`, plus
`SELECT` of `request_id` and `exit_code` on `execution_failures` (admitted by
migration 0075's read-only policy) to name a no-change generation, and
`SELECT` of `created_at` on `work_items` to tell a lane planned after the
stop, and `SELECT` of `verification_id`, `decision`, `review` and
`evidence` on `verification_stops` (admitted by migration 0079's read-only
policy) to tell an unconfirmed already-satisfied refusal and name the
decision, and (admitted by migration 0088's read-only policy) `SELECT` of
`verification_id` and `outcome` on `verification_repair_handoffs` to tell a
terminal repair hand-off and name it. Never a hand-off payload, and nothing
on `verification_failures`. Every other stage table it reads is already
granted for publication. It cannot
change a recorded row's issue, work item, attempt or stop. Disabling the
option revokes the grants. A configuration upgrade refuses a journal with a
send in `intent` that started within the last 10 minutes
(`store.StopFeedbackMigrations`), as for admission feedback.

**Upgrade.** Migration 0079 adds the two stop record columns (empty for
every existing record), the release manager's read policy on stop records
and the new stop; it adds no table or role, and a configuration upgrade
admits a source without it (`store.StopFeedbackDetailMigrations`). The
verifier's role provisioning extends its insert grant to the two columns. A
verifier whose grant predates them records the stop and its decision without
the detail, so the author gets the generic `verification-refused` comment, as
before.

Migration 0086 admits the `review-changes-requested` stop and pairs the
`review` stage with it and `criterion-conflict` only; with it comes the
review findings record of the [enumerated findings](independent-review-controller.md#enumerated-findings)
(`store.ReviewFindingMigrations`). The release manager needs no new grant:
it already reads the review runs and the repair lineage for publication.
Apply the migration before or with the new release manager (the migrator
Job runs first in an upgrade): against a schema without it, recording the
new stop is refused and the feedback step fails, counted and logged, until
the migration is applied.

Migration 0093 admits the `review-stopped` stop and the review reasons of
[model provider stops](review-model-guard.md#model-provider-stops) (issue
#1650). It only relaxes constraints (`store.RelaxationMigrations`), and the
release manager needs no new grant. Against a schema without it, recording
the new stop is refused the same way until the migration is applied, and the
review broker stops a provider failure as `uncertain`, as before.

Migration 0088 adds only the release manager's SELECT-only policy on the
verification repair hand-offs. It adds no table, column, role, grant or row,
so a configuration upgrade admits a source without it as a relaxation
(`store.RelaxationMigrations`). Role provisioning grants `verification_id`
and `outcome` with the option. **Roles must be re-provisioned with the
migration** (the chart's migrator Job applies the migration and reconciles
roles before the new release manager starts): the candidate scan reads the
hand-off table to decide terminality, so against a schema or a release
manager role without the policy and grant the scan fails, counted and
logged, and no stop comment is posted until both are applied. Only the
outcome read at send time degrades, to a comment without the outcome line.

The comment is posted by the same writer, with the same publication
credential and the same single effect (create one comment), as admission
feedback. Stop feedback never edits an earlier comment: each stopped lane
gets its own comment, the newest one names itself the current stop, and a
stop that a later pull request replaced gets one
[superseding note](#superseded-stop-comments).

### Superseded stop comments

A stop comment asks the author to retry. Before issue #1744, when the retry
then delivered (an automatic retry, the next attempt of the same work item,
or a manual retry, a new lane after the trigger label was applied again),
the stop comment stayed the issue's newest ai-sdlc comment, so a delivered
issue still read as stopped. Now, when a later attempt of the issue opens a
pull request, the release manager posts **one short note** that supersedes
the issue's newest stop comment and names the pull request:

```markdown
<!-- ai-sdlc:stop-feedback v1 -->
**The earlier ai-sdlc stop on this issue no longer applies.**

A later attempt for this issue opened pull request #127. It supersedes the `generation-no-change` stop reported for work item `8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b`, attempt 1, stopped at 2027-01-15T08:00:00Z: no retry is needed for that stop. Follow the pull request for the result.

This is the current status for this issue: it replaces any earlier ai-sdlc stop comment here. Superseded stops are described in https://github.com/os-santiago/ai-sdlc/blob/main/docs/operations/admission-feedback.md#superseded-stop-comments.

<sub>Posted once for this stop by ai-sdlc stop feedback. It contains no generated content.</sub>
```

The rules, all on journal values:

- **Which stop.** Only the issue's newest stop comment that was posted
  (`sent`) or may have been (`uncertain`), stopped within the last 7 days.
  An older stop comment of the same issue is already replaced by the newer
  one, and a stop comment that was never posted (`pending`, `superseded`)
  needs no note. A newer stop comment still to be sent only defers the
  note: once it is posted it replaces the older one (whose note is then
  `superseded`), and if it is superseded unsent, the older one gets its
  note.
- **Which pull request.** The newest publication, in the same repository,
  of a later attempt of the same work item, or of another work item that
  covers the issue, published after the
  stop and within the stop feedback history window (24 hours, so enabling
  the option never comments on old work). The number is the `pullRequest`
  the publication's proof records; a proof without a JSON integer in
  1..2^31-1 there (or that is not JSON) gets no note and never fails the
  step.
- **At most once.** The note is journaled on the stop row itself
  (`stop_feedback.note_*`, migration 0097): `pending`, then `intent` before
  the forge call, then `sent` (with the note's comment ID) or `uncertain`,
  never retried. A pending note whose stop comment a newer posted stop
  comment replaced (a newer lane stopped and posted its own), or that is
  older than the pending age, is `superseded` and never sent; the write
  fence re-checks the first immediately before the forge call.
- **No generated content.** The note is built from fixed text and the stop
  row's identity and the pull request number only. It never edits or
  deletes the stop comment: the writer's only effect is still creating one
  comment.

A stop comment is sent before any note in the same step, so a step posts at
most one comment. The release manager logs `stop feedback: note-sent`,
`note-uncertain` or `note-superseded`; journal failures count as stop
feedback stops, as above.

Migration 0097 adds the six nullable `note_*` columns, their checks and a
partial index to `stop_feedback`; it fills no row, so every existing stop row
has no note. Role provisioning grants the release manager `UPDATE` on those
columns with the option. **Roles must be re-provisioned with the
migration**; against a schema or role without them, the note step fails,
counted and logged, and stop comments are posted as before. A configuration
upgrade admits a source without 0097 (`store.StopFeedbackNoteMigrations`),
and a note send in `intent` younger than 10 minutes blocks an upgrade and a
repository disconnect like a stop comment send.

```sql
SELECT issue_number, work_item_uuid, stop, note_state, note_pull_request, note_comment_id, note_finished_at
FROM stop_feedback WHERE note_state IS NOT NULL ORDER BY note_created_at DESC LIMIT 20;
```

## Readiness feedback

When the intake holds an eligible issue because the repository is not ready
at its base revision ([repository readiness](repository-readiness.md),
issue #1339) with a definitive cause (`baseline-red`,
`cache-incomplete`, `verification-unrunnable`), the release manager posts
**one comment** per hold episode, under this option. The comment is a fixed
template per cause, opens with `<!-- ai-sdlc:readiness-feedback v1 -->`,
says the issue needs no change and starts by itself once the repository is
ready, and links the readiness document. It never contains issue text, test
names or build output.

- A hold is commented on once its current cause has lasted 2 minutes since
  its first observation (`store.ReadinessFeedbackSettle`, measured from the
  hold's `cause_since`). A `cache-incomplete` cause waits 30 minutes longer
  (`store.CacheRecheckAfter`): the intake re-checks it automatically after
  that time, because the CI cache fill may still be running after an
  install. The hold keeps the cause through the re-check, so the comment
  goes out 32 minutes after the cause was first seen if the hold still names
  it, possibly while the re-check runs. A hold is commented on only while a scan renewed it in the last
  10 minutes, and never while its cause is `checking`.
- One live row per hold episode (`readiness_feedback`, unique on repository,
  issue and the hold's start among rows that are not superseded): a hold
  whose cause changes is the same episode. A pending row whose hold changed
  cause before the send is superseded, and the later definitive cause can
  then be journaled. At most 3 comments per issue over its lifetime.
- The row moves `pending` → `intent` before the forge call, and the write
  fence re-checks that the hold continues and the option is still on; a
  released hold's pending row is superseded, and an intent older than the
  stop feedback bound is uncertain, never sent again.

The release manager logs `readiness feedback: sent`, `uncertain` or
`superseded` and `readiness feedback stopped safely` (metric
`ai_sdlc_stops_total{loop="readiness-feedback"}`). Migration 0078 creates
the journal; role provisioning grants it to the release manager only with
admission feedback on.

## Observe it

The release manager logs `admission feedback: sent`, `uncertain` or
`superseded` for each step that did something, and
`admission feedback stopped safely` (metric
`ai_sdlc_stops_total{loop="admission-feedback"}`, see [metrics](metrics.md))
when the journal or the send failed. The journal holds the history:

```sql
SELECT issue_number, decision, codes, state, comment_id, created_at
FROM admission_feedback ORDER BY created_at DESC LIMIT 20;
```

Stop feedback logs `stop feedback: sent`, `uncertain` or `superseded` for
each step that did something. It logs `stop feedback stopped safely` and
increments `ai_sdlc_stops_total{loop="stop-feedback",stage="unclassified"}`
only when the **journal** failed: the sweep, candidate read, record, begin,
release or finish, or the write fence's currency read (that send is blocked
and its row returns to `pending`, to be retried on the next step).

A **forge** failure is different: the comment may or may not have been
posted, so the row is recorded `uncertain` and never retried. The step logs
`stop feedback: uncertain`, writes no "stopped safely" line and does **not**
increment the counter. To find these sends, search the release manager log
for `stop feedback: uncertain`, or query the journal (an intent that never
finished also becomes `uncertain` after 10 minutes):

```sql
SELECT issue_number, work_item_uuid, attempt, stop, state, comment_id, created_at
FROM stop_feedback ORDER BY created_at DESC LIMIT 20;

SELECT issue_number, work_item_uuid, stop, started_at, finished_at
FROM stop_feedback WHERE state = 'uncertain' ORDER BY finished_at DESC;
```
