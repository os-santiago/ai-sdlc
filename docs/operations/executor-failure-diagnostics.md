# Executor failure diagnostics

A nonzero exit from the original executor stops the attempt before candidate
export, with four exceptions: the [step-budget exit](#step-budget-exit-25),
the [time-budget exit](#time-budget-exit-26), the
[livelock exit](#livelock-exit-23) and the
[unbuilt-final-edit exit](#unbuilt-final-edit-exit-28), whose change is
exported for independent verification and review. A fourth code, the
[model-failure exit 27](#model-failure-exit-27), is exported only when the
controller itself stopped the worker after a failed model call. The controller
reobserves that same Pod and container instance, including the termination
container ID and zero restarts. Within the original live claim it appends the
bounded exit code to `execution_failures`, then cleans up.

The worker can insert identity/code fields and read this table. It cannot supply
the database observation time, update or delete a diagnostic. Identical repeated
observations retain the original timestamp; contradictory observations reject.
No failure observation grants a candidate, retry, claim renewal or release.
One observation is also a precondition: a candidate after the
[step-budget exit](#step-budget-exit-25), the
[time-budget exit](#time-budget-exit-26), the
[livelock exit](#livelock-exit-23) or the
[unbuilt-final-edit exit](#unbuilt-final-edit-exit-28) is captured only when
its code-25, code-26, code-23 or code-28 row exists for the same request and
Pod, and a candidate after the
[model-failure exit](#model-failure-exit-27) only with its code-27 row and the
failed call's durable ledger state. The row still grants nothing by itself;
the comment in migration 0034 predates this and migrations are not edited.

`workerExitCode` is the observed launcher exit code. The launcher can collapse
several SCC errors to code 1, so this does not always identify the underlying SCC
cause; the [SCC termination record](#scc-termination-record) names it. The
durable row holds only this bounded code; source text, prompts, model responses
and arbitrary process output are not retained in the database.
If observation or persistence fails, cleanup still runs and the attempt remains
stopped. A false `failureRecorded` must never be treated as durable evidence.

### SCC termination record

The launcher passes through only SCC's codes 10, 20, 21 and 23 and maps 22 to
the budget codes 25 and 26. Every other SCC exit code and every death by
signal becomes 1, or 124 once the run context ended. Since #1030 the launcher
therefore records SCC's original termination after every SCC run, in the
worker container's termination message file (`/dev/termination-log`, the
Kubernetes default, policy `File`). The kubelet copies it into the container's
terminated state, and the controller reads it with the same observation that
binds the failure to the original Pod and container instance. A worker-exit
stop then names it:

```text
candidate reconciliation stopped safely: worker-exit cleanupPending=false workerExitCode=1 failureRecorded=true scc=signal:SIGSEGV sccRunEnded=false
worker diagnostic (operator only, untrusted SCC output): scc=signal:SIGSEGV stderr="Error: ...\n    at ..."
```

`scc` is one label of a bounded set:

| Label | Meaning |
| --- | --- |
| `exit:<0-255>` | SCC exited with this code. |
| `signal:<name>` | SCC died by this signal: `SIGABRT`, `SIGALRM`, `SIGBUS`, `SIGFPE`, `SIGHUP`, `SIGILL`, `SIGINT`, `SIGKILL`, `SIGPIPE`, `SIGQUIT`, `SIGSEGV`, `SIGSYS`, `SIGTERM`, `SIGTRAP`, `SIGUSR1`, `SIGUSR2`, `SIGXCPU` or `SIGXFSZ`; any other is `signal:other`. |
| `io-held` | SCC exited 0, but a process it started (for example a build daemon) kept SCC's output open past the launcher's 250 ms wait delay, so the launcher reported a failure. |
| `output-limit` | SCC wrote more than 256 KiB of output and the launcher killed it. |
| `start-failed` | SCC could not be started. |
| `wait-error` | SCC's end could not be observed. |

`sccRunEnded=true` means the launcher's run context (the profile's
`maxSeconds`, or the assignment's expiry) had ended; the launcher then killed
SCC's process group, so the label is normally `signal:SIGKILL` and the
launcher's code 124. A label is present only on a worker-exit stop whose
observation matched the drive. It is absent when the launcher failed before
SCC ran (its setup refusals are also code 1), when the worker image predates
the record, or when the message did not parse.

The second line is printed only when SCC wrote to stderr. `stderr` holds the
last lines of SCC's stderr (stdout is not kept): at most 20 lines and 2 KiB,
each line at most 240 characters, Go-quoted onto one line. A raw line is cut
at 1 KiB before sanitizing and then loses its partial last word.

**Untrusted text.** SCC's stderr can quote repository or model text, and SCC,
its tools and every process they start run as the same user in the worker
container, so they can write the termination message file too. The launcher
writes the record after SCC and its process group ended, replacing anything
in the file (after a successful SCC run, without stderr), but a detached
process could still overwrite it. Therefore:

- The launcher removes terminal escape sequences, keeps only printable ASCII
  and redacts credential-shaped values with the secret-scan rules
  (`secretscan.Redact`, the same rules as the
  [verification diagnostic](#why-a-refused-run-failed)) before it writes the
  record. The whole record stays within the kubelet's 4 KiB per-container
  limit.
- The controller accepts the message only in exactly the launcher's format
  (`executor.ParseSCCTermination`): the `ai-sdlc.scc-termination/v1` header
  with a label of the set above, then at most 20 non-empty printable ASCII
  lines within the bounds. Anything else is dropped whole, never echoed or
  truncated, and the observation itself is unaffected. The tail is sanitized
  again before it is logged.
- **Where it goes.** The record is in the worker Pod's status until the Pod is
  deleted, and in the worker controller's log lines above. It is never stored
  in the database, never counted in a metric, and never passed to a model, the
  independent reviewer or a repair prompt. It never changes the stop, its
  stage, `failureRecorded` or any decision: a forged record can at most
  mislead the diagnosis of a run that already stopped.

The record does not salvage the attempt: an SCC crash after edits still stops
before export. Exporting such a workspace for verification, like the budget
and livelock exits, is a separate decision.

`workerExitCode=0` in a stop line means that the stop was not a worker exit,
not that the worker exited 0. When the worker has already exited while a model
response waits for publication, the stop names that exit code instead, for
example `model-publication-worker-exit-124`. Code 124 is the launcher ending
the run at the profile's `maxSeconds` while the call was still in flight: the
generation ran out of time, not a transport fault. The publication still stops
the call as uncertain, as before.

A model call stop also names the request it stopped:
`request=<sequence> requestHeldSeconds=<n> requestWindowLeftSeconds=<n>`, the
mailbox sequence of the request, the whole seconds from the controller's read
of it to the stop, and the whole seconds left of its mailbox window at the stop
(negative once the window had passed). These are finite numbers only, never
request or response content.

`model-publication-before-observation` means the publication's pod
observation, made before anything is sent to the mailbox, was read and
refused: a changed or restarted instance, a terminated worker whose
termination does not name the pinned container, a permission refusal, or an
observation that ran out of the session or the publication's time. Before
#1016 an unreadable pod was logged under this name too. It does not mean
that the worker exited 0 (an exit of the pinned worker is named
`model-publication-worker-exit-<code>`, above).
`model-publication-before-observation-unavailable` means that pod could not
be read at all (a transport failure or a 429/5xx answer), after the
observation's own repeats. One publication, observation included, has 21
seconds (`modelbroker.PublicationBound`), never beyond the mailbox window or
the current authority. A transiently failed observation is read again while
3 seconds have not passed since the first attempt or until 3 attempts were
made, so a quick failure can repeat several times, and a repeat starts only
while at least 15.25 seconds remain for the new read, the 250-millisecond
pause and the 10 seconds the respond exchange and the after-observation
keep. A call that ran to the broker's cut-off (the window end minus 15
seconds) has 15 seconds left, so it gets no repeat at all. Until #1016 the
bound was 5 seconds, which left the observation no room to repeat either:
one slow or refused pod GET right after a completed model call stopped that
call uncertain. The respond exchange itself is never repeated.

When the installed `maxSeconds` is above the 600-second default, SCC receives a
shorter time budget than the launcher's kill: one call window plus 15 seconds
earlier, at most an eighth of `maxSeconds`, and taken only from the seconds above
600 (825 of 900 seconds with the default window). SCC checks that budget before
each model call, so a run that runs out of time then normally ends with SCC's
exit 22, which the launcher reports as the
[time-budget exit 26](#time-budget-exit-26), with no call in flight, instead of
exit 124. At
the default 600 seconds SCC keeps the full 600, exactly as before, so a
time-out with a call in flight still ends with 124. Code 124 also remains
possible above the default when the last call or tool outlasts the margin, for
example a slow model whose call window is longer than an eighth of the budget;
the stop line above still names it.

#### No-change exit 10

SCC exits 10 (`engine.SCCNoChanges`) when a run ends cleanly without changing
the workspace. Nothing is exported and the attempt stops. Since #1327 the
stop is named by the generation it ended:

| Generation | Worker log stage and metric | Flow console diagnostic |
| --- | --- | --- |
| Initial generation (attempt 1, no repair or external review reference in the signed assignment) | `generation-no-change` | `generation-no-change` |
| Verification repair | `repair-no-change` | `repair-no-change` ([a repair without a change](verification-repair.md#a-repair-without-a-change)) |
| Review or external review repair | `worker-exit` | `worker-exit-10` |

`generation-no-change` means "the generator finished without proposing a
change": it read the issue and the repository and decided, or failed to find,
nothing to edit. It is not a crash, a time-out or a refusal by verification.
The usual causes are acceptance criteria that do not name an observable
change, or a change the generator believes is already present. The stop line
reads, for example,
`candidate reconciliation stopped safely: generation-no-change cleanupPending=false workerExitCode=10 failureRecorded=true`,
and `/api/factory` shows the flow as `outcome=failed`,
`category=generation-stopped`, `cause=generation-no-change`. The request
stops as `uncertain` with exit code 10 in `execution_failures`, so older
journals show the new name too. With admission feedback enabled, the issue
author is told about the stop ([stop feedback](admission-feedback.md#stop-feedback)).
The operator also gets why, from a fixed set
([no-change diagnostic](#no-change-diagnostic)).

##### No-change diagnostic

Since #1331 a `generation-no-change` stop carries an operator-only
diagnostic: a cause from a fixed set and bounded counts, never model text.
The stop line ends with, for example,
`noChange=model-gave-up noChangeCounts=t7.p0.f0.n12.r8.l2.s2.q0.e0.b0.h0.o0.x0.d0`.
The same two values are stored with the worker-exit observation
(`execution_failures.no_change_cause` and `no_change_counts`, migration 0076),
carried by the flow console's stop event as the attributes `noChange` and
`noChangeCounts`, and shown in `/api/factory` as the flow's `noChange`
(`cause`, `counts` and a one-line `summary`) and on its generating milestone
([flow console](flow-console.md#factory-view)). They never reach an issue
comment, a model, the reviewer, a metric label or any decision: the stop, its
stage, the stop feedback comment and every later stage are exactly as without
them. Only an initial generation's observed exit 10 is diagnosed; a repair's
exit 10, any other exit and an exit the observation contradicts carry none.

The causes, tested in this order (the first that holds applies):

| Cause | Holds when | What it suggests |
| --- | --- | --- |
| `step-or-call-budget-exhausted` | the turns reached the generation's call limit (the smaller of its model allocation's and its signed assignment's), or its tool steps reached the signed profile's step budget | A retry with the same budgets ends the same way: raise the budget or split the issue. |
| `baseline-tests-pass` | strong evidence only: a `maven-build-test` run (the test pipeline, as journaled) passed with no candidate tree at the generation's source revision; every journaled tool run passed (none failed, errored, timed out, is still started or was abandoned); and a complete step trace (no step beyond the 64 traced) shows no write attempt. With weaker evidence the stop falls through to the causes below, usually `model-gave-up` | Existing baseline tests pass at the source revision; the requirement was not shown to be met. A pass covers only the module it built. This is what an already-delivered requirement looks like (quarkus-super-heroes#87), and also a new feature the tests do not exercise. Check whether an earlier change delivered it (for example a closed duplicate issue) before reopening it. |
| `writes-refused-by-policy-or-scope` | at least one write was refused by SCC's own policy (a path outside the workspace or matching a deny pattern, or a read-only phase) and no write succeeded | The generator aimed outside what it may write: check the publication scope and the paths the issue names. |
| `no-repository-reads` | no step inspected the repository (no `read_file`, `list_dir`, `search_text`, `code_query` or `run_shell`) and none tried to write | The generator answered without looking: often an issue it read as a question, or one it judged out of scope at once. |
| `model-gave-up` | the generator inspected the repository and never tried to write | It decided, or failed to find, nothing to change: sharpen the acceptance criteria, or check that the change is not already present. |
| `other` | none of the above: for example writes that failed on their own (an edit whose old text did not match), writes that succeeded and were undone, or a step trace that could not be read | Read the counts. |

The counts are `t<turns>.p<baseline passes>.f<tool runs not passed>.n<steps>.r<read_file>.l<list_dir>.s<search_text>.q<code_query>.e<writes>.b<build tools>.h<run_shell>.o<other tools>.x<failed writes>.d<refused writes>`,
or `t<turns>.p<n>.f<n>.n-` when the step trace could not be read, with `-`
for unknown turns or tool runs (`p` and `f` are unknown together); the whole
value is at most 57 characters. Their sources differ in trust:

- **Turns** are the platform's own: the model calls of the generation's
  allocation whose response the controller handed off to the generator
  (`model_calls.response_handed_off_at`). The call and step limits come from
  the model allocation and the signed assignment and profile.
- **Tool runs** are the platform's own too: the generator tool call journal
  (`tool_calls`) of the generation's allocation, where the controller records
  each catalog run, its catalog pipeline (`tool_calls.pipeline`, migration
  0076) and its outcome. `p` counts the `maven-build-test` runs that `passed`
  with no candidate tree (no diff applied) on the generation's source revision
  (`model_budgets.source_sha`), so the base revision unchanged. Other
  pipelines never count: an `npm-lock-update` run never has a tree. A run
  journaled without a pipeline (by an earlier release, or a worker role
  provisioned before the column grant, which records the outcome without
  it) never counts either. `f` counts the runs of any pipeline that did not
  pass: `failed`, `error`, `timeout`, still `started` or `abandoned`. An
  unknown outcome is not a pass. A generator that only claims to have run
  tests, or whose trace shows build-tool steps, never makes `p` nonzero.
  The controller's base-dependency check runs only after a failed run, so it
  can never make the cause hold.
- **Steps, writes, failed and refused writes** come from SCC's audit log in
  the sandbox, read through the fixed helper's `no-change-trace` operation
  after the worker exited: the content-free [step trace](generation-step-trace.md)
  plus one integer, the traced writes whose result has phase
  `read_only_phase` or an error that starts with SCC's fixed `Access denied`
  prefix. Only that prefix is tested; no error text, path or argument leaves
  the pod. A generator that forges its audit log can only produce wrong
  counts, and so a wrong cause, within this closed vocabulary.

Class counts cover the first 64 traced steps; `n` counts every step. A trace
with more than 64 steps cannot show that nothing was written, so it never
yields `baseline-tests-pass`. A trace whose steps are not exactly its first
64 (or all of them) is not read at all (`n-`). The diagnostic is best effort:
the journal reads and the trace read are bounded by the claim, keeping 10
seconds for recording the observation. With less than a second beyond that
reserve, no diagnostic is made. The diagnosed insert gets 4 of those 10
seconds, so the plain fallback still has its 5. When the store refuses the
diagnostic (for example a worker role provisioned before
its column grant) the observation is recorded without it, exactly as before,
and the stop line still carries it. A later bounded generation retry (#1327)
may choose its feedback by cause, but must stay bounded on its own: the cause
is advisory. `nochange.RetryAdvised` is the retry policy for it: only
`no-repository-reads`, `model-gave-up` and `writes-refused-by-policy-or-scope`
may be retried with feedback. The following must not be retried:
`baseline-tests-pass`, `step-or-call-budget-exhausted` (the same budgets end
the same way), `other` and any unknown cause. `baseline-tests-pass` is not
proof that the requirement is met, but a retry would have nothing new to tell
the generator (the same tests pass the same way), and an operator should first
check for an earlier delivery.

#### Step-budget exit 25

SCC ends a generation with exit 22 (`BUDGET_EXCEEDED`) when it runs out of its
time budget or its tool-step budget. The launcher tells them apart from facts
it measures itself, never from SCC's output, summary or audit log, which the
generated tools can write:

- The pinned SCC checks its time budget before its step budget, before every
  model call, on the wall clock (`Date.now()`), measured from its own start,
  which is later than the launcher's clock starts. The launcher configures no
  token budget, so time and steps are the only budgets that end a generation
  run.
- The launcher reads SCC's run on its monotonic clock and on the wall clock.
  The monotonic clock stops while a host or VM is suspended, and the wall
  clock can be stepped (NTP), so it compares the larger reading.
- If SCC exits 22 while both readings are strictly below its time budget
  (`--max-seconds`, above), the time budget cannot have ended it: the launcher
  exits **25**, the step budget.
- At or after that point the launcher exits **26**, the
  [time budget](#time-budget-exit-26). A step budget reached at the deadline
  looks the same; either way the generation ended on a budget. Reviewer runs
  always keep 22.
- A generation with a call allocation (a first attempt's `modelCalls` or a
  repair child's `remainingCalls`) also ends as SCC's exit 22 would when it
  asks for a call beyond that allocation: **25** before its time budget,
  **26** at or after it. The model mailbox does not publish the call. It
  publishes the call budget marker, and the launcher ends SCC between steps
  ([#957](https://github.com/os-santiago/ai-sdlc/issues/957),
  [repair reserve](review-repair.md#repair-reserve)). The mailbox log says
  `model call allocation ended calls=N`. A failed marker publication is
  retried inside the refused request first (a few bounded tries, pauses
  apart, so an agent that ends on the first refusal still gets the marker),
  then on the agent's next request beyond the allocation, at most three
  times, and that request is never published either. A controller stop
  after a failed model call keeps its exit 27, even when both markers appear
  together.

A step budget ending is a generator efficiency signal, not a safety signal: in
the evaluation batteries the generator had usually made its change and seen the
manifest test pass before it spent its remaining steps re-running variants. On
exit 25 the controller first retains the observation in `execution_failures`
(code 25). Only once that row exists does it run the same export and capture as
a clean exit, with every bound (workspace bundle checks, size and change
limits, the nonempty reconstructable delta, completed model handoffs). The
store accepts a nonzero export receipt only for code 25 and only with that row
for the same Pod, so every such candidate carries its durable marker. If the
workspace holds no change (its tree equals the source tree, or the rejected
candidate's tree for a repair), the attempt stops as `worker-exit
workerExitCode=25 failureRecorded=true`. If the observation cannot be retained,
it stops before export.

A high step budget also lengthens the conversation every call resends. Late
in a long first attempt (for example 52 steps of a 64-step budget) the request
approaches the mailbox's 128 KiB bound, which the mailbox keeps by compacting
older tool results, and the gateway keeps its upstream body within the
upstream's limit the same way (issue #1015, see
[upstream request limits](model-gateway-adapters.md#upstream-request-limits)).
The request size is not a budget: it never ends the generation by itself —
except when the request is refused as `upstream-request-too-large` (HTTP 413)
because it cannot be compacted under the upstream's limit, which ends the run
as `model-provider-request-too-large` with [worker exit 27](#model-failure-exit-27).

A captured step-budget candidate is logged as `candidate reconciliation:
candidate-captured generationEnded=step-budget`, and the durable records are the
`execution_failures` row with code 25 next to an `execution_candidates` row for
the same request, and the export receipt (`execution_effects` kind `export`)
with `exitCode` 25. Verification, review, publication and merge do not read
either: the candidate is the same unvalidated data as any other, and it must
pass the repository tests in the pinned offline image, the test that must fail
on the current code and the strict independent review. It is never stronger
evidence than a clean exit, and a clean exit is not evidence of completeness
either.

This is the default for every installation and changes no configuration: the
execution configuration, its digest and every compiled workload are unchanged.
It applies on the bundled agent-CLI path as on a model upstream; there the
16-call ledger usually ends a run first, as a provider refusal rather than an
exit 22.

#### Time-budget exit 26

Issue #986 (quarkus issue 23): a review repair made 15 model calls in about
14 minutes through a hosted model bridge, started its first CI tool run at the
end, and SCC ended on its time budget with exit 22. The flow stopped as
`worker-exit-22` and the repair's edits were lost, although a step-budget run
with the same edits would have been exported.

The launcher now exits **26** when SCC exits 22 at or after its time budget
(the rule above). SCC ends such a run only between steps, before a model call,
so the workspace holds what its completed tool steps wrote; the launcher kills
SCC's process group before it exits, and the export starts only once the
worker container is observed terminated, so nothing writes to the workspace
during the export. On exit 26 the controller does what it does on exit 25,
with one more bound:

- It retains the observation in `execution_failures` (code 26) first. Without
  it, the attempt stops before export.
- A time-budget run ends close to the end of its lifecycle claim. The export is
  cut so that the capture keeps its own bound (20 s) before the claim, or the
  command's lifetime, ends, as the [step trace](generation-step-trace.md) read
  does. When less than one second is left before that reserve, the attempt
  stops as `capture-claim-lapsed` without exporting.
- The export and capture run with every bound of a clean exit. The store
  accepts a code-26 export receipt only with the code-26 row for the same Pod.
- A run that left no change goes to the capture, which refuses it with its
  named reason: `capture-no-change`, or `repair-no-change` for a repair whose
  net tree is the rejected candidate's. The stop carries the trace counts, and
  the observed exit 26 stays in `execution_failures`.

A captured time-budget candidate is logged as `candidate reconciliation:
candidate-captured generationEnded=time-budget trace=...`, with the same durable
records as a step-budget candidate (code 26 instead of 25). It is the same
unvalidated data as any other candidate and goes through the same verification
and independent review. Exit 124, the launcher's kill at `maxSeconds` with a
call or tool still in flight, still stops before export: SCC did not end the
run itself.

This changes no configuration: the execution configuration, its digest and
every compiled workload are unchanged.

#### Livelock exit 23

Issue #1023 (quarkus issue 27, runs 10 and 13): SCC ended a review repair, and
later a first attempt of about 25 minutes, with its exit 23 (`engine.SCCLivelock`)
after detecting repeated identical actions. The flow stopped as
`worker-exit-23` and the generation's edits were lost, with no repair offered,
although a step-budget run with the same edits would have been exported.

Exit 23 is SCC's own code, passed through by the launcher unchanged (the
launcher passes only 10, 20, 21 and 23 through; its own budget codes are 25 and
26, and nothing else maps to 23). SCC stops a livelocked run between steps —
that between-steps stop is SCC's own behaviour and is not exercised by this
runtime's tests — so the workspace holds what its completed tool steps wrote;
the launcher kills SCC's process group before it exits, and the export starts
only once the worker container is observed terminated. On exit 23 the
controller does what it does on the
[step-budget exit 25](#step-budget-exit-25), for a first attempt and for
a repair alike:

- It retains the observation in `execution_failures` (code 23) first. Without
  it, the attempt stops before export.
- It exports and captures with every bound of a clean exit. The store accepts a
  code-23 export receipt only with the code-23 row for the same Pod.
- If the workspace holds no change (its tree equals the source tree, or the
  rejected candidate's tree for a repair), the attempt stops as before, as
  `worker-exit workerExitCode=23 failureRecorded=true` with the trace counts. A
  repair whose net tree is otherwise unchanged is refused by the capture as
  `repair-no-change`.

A captured livelock candidate is logged as `candidate reconciliation:
candidate-captured generationEnded=livelock trace=...`, and the flow console's
`execution/candidate` event carries `generationEnded=livelock` and `exitCode`
23. It is the same unvalidated data as any other candidate: repeated actions
say nothing about whether the change is right, so it goes through the same
verification and independent review, and a refusal there can offer a repair as
for any other candidate. A livelock without a change is still a stop.

This changes no configuration: the execution configuration, its digest and
every compiled workload are unchanged.

#### Model-failure exit 27

Issue #1054 (quarkus-super-heroes issue 33, bug-fix scenario, 2026-12-08): after
about 21 minutes and 15 answered model calls, call 16 hit the gateway's
deadline and the generation stopped:

```text
candidate reconciliation stopped safely: model-provider ... request=16 requestHeldSeconds=250 requestWindowLeftSeconds=49
gateway: {"event": "model-call", "outcome": "failed", "seconds": 250.0, "budgetSeconds": 250, "reason": "deadline"}
```

The workspace already held the generation's edits, and they were lost. A model
call that fails at the provider is still a stop of that call: the broker
abandons it (`model_calls` state `ambiguous`, or `stopped` when it was never
dispatched) and stops the ledger on its uncertain outcome, as before. What
changed is what follows when the failure is `model-provider` (a gateway
deadline, or a backend failure after the gateway's own
[retry](model-gateway-adapters.md#transient-upstream-failures)) or
`model-deadline` (no time left to dispatch the call):

1. **Nothing can still answer the call.** The broker abandoned it before any
   response existed, so nothing is, or ever will be, published to the worker
   for it, and the generation loop has returned, so no other request is read
   or answered and no tool call runs. Every other model stop (authorization,
   reservation, storage, and every publication step, where a response may
   already have reached the worker) still stops at once.
2. **The worker is stopped.** The controller runs the fixed helper
   `/executor-control stop <pod-uid> <assignment-sha256>`, which links the
   stop marker `stop.json` (`ai-sdlc.executor-stop/v1`, bound to the Pod and
   the assignment) into the workspace volume. The launcher watches for it
   while SCC runs, kills SCC's process group (SCC was blocked on the failed
   call, between steps) and exits with its own code 27. The controller waits
   for that exit for at most 30 seconds, observing only the originally bound
   worker instance.
3. **The observation is retained** in `execution_failures` (code 27), with
   the model call stop it followed (`model_stop`, migration 0091, issue
   #1634): `provider-rate-limited`, `provider`, `provider-request-too-large`,
   `gateway` (migration 0096, issue #1747), `answer-truncated` (migration
   0107, issue #1846) or `deadline`. It decides nothing; the flow console and `/api/factory`
   show the stop as `model-<stop>` (for example
   `model-provider-rate-limited`) instead of `worker-exit-27`, and a
   `generation-stopped` [stop comment](admission-feedback.md#stop-feedback)
   names the model provider as the cause. A worker role provisioned before
   the column grant retains the observation without it, as before.
4. **The workspace is exported** from the terminated worker, with every bound
   of a clean exit, its export cut to keep the capture's own bound like a
   time-budget run's. The ledger stopped on the uncertain call proves the
   lifecycle for that export and capture only while the code-27 row exists for
   the request and Pod.
5. **The change is captured** when the workspace differs from its source tree
   (for a repair, from the rejected candidate's tree). The store accepts a
   code-27 export receipt only with the code-27 row for the same Pod, a ledger
   stopped as `uncertain-outcome` and nothing else, and exactly one call not
   handed off: the allocation's last call, abandoned. The failed call counts
   in `modelCalls`. The capture seals the ledger as `candidate-captured`, so
   verification, review and a repair follow as for any candidate. The
   repair's capacity read accepts that one abandoned call (issue #1015; it
   stays reserved, so the repair cannot spend it); before #1015 it refused
   the parent and the repair never ran.

A request that does not fit the upstream's request limit even with its
earlier tool results compacted (issue #1015, see
[upstream request limits](model-gateway-adapters.md#upstream-request-limits))
fails at the gateway with HTTP 413. The broker names that stop
`model-provider-request-too-large` and follows it exactly like
`model-provider`. With the compact upstream encoding, a bridge kit sized for
the gateway's 144 KiB ceiling and compaction to a declared smaller limit, it
is expected only for an upstream whose declared or actual limit is too small
for the prompt itself.

A call the upstream still refuses with HTTP 429 once the gateway's
[retry window](model-gateway-adapters.md#transient-upstream-failures) or the
call's budget is spent (issue #1634: a token-paced provider), or a paced call
whose budget runs out ([paced calls](model-gateway-adapters.md#paced-calls-retry-by-budget),
issue #1816, `"retryStop": "budget-exhausted-while-paced"`, also when an
attempt that the pacing left at most half the budget runs into the call's deadline), fails at the
gateway with HTTP 502 and `X-AI-SDLC-Model-Failure: upstream-rate-limited`.
The broker names that stop `model-provider-rate-limited` and follows it
exactly like `model-provider`:

```text
candidate reconciliation stopped safely: model-provider-rate-limited ... workerExitCode=0 failureRecorded=false request=3 ...
gateway: {"event": "model-call", "outcome": "failed", "reason": "backend", "retried": 11, "retriedReason": "backend", "retriedStatus": 429, "retryWaitSeconds": 247.5, "upstreamStatus": 429, "retryStop": "budget-exhausted-while-paced", ...}
```

A call that never reached the model provider (issue #1747) is named
`model-gateway` and followed exactly like `model-provider`: the worker's
model gateway refused it before forwarding it (any failed status with
`X-AI-SDLC-Model-Failure: gateway-refused`: unauthenticated, still
benchmarking, busy, a malformed request, or a request its tool allowlist
refuses), or the broker never finished writing the request to the gateway (a
refused connection, or its deadline or a cancellation before the request was
sent). The gateway logs a refusal as a `model-call` event with
`"outcome": "refused"` and its reason, and logs nothing for a request it never
received. `model-provider` stays for a call the gateway forwarded, including
one the broker gave up on while the gateway waited for the upstream, which
the gateway logs as `"outcome": "abandoned"`
([per-call events](model-gateway-adapters.md#per-call-events)). Before
#1747 both read `model-provider` although the provider never saw the call:
a stop at 22:00:48Z had no `model-call` event of any outcome and no request
at the model endpoint.

### Truncated model answers

A model answer the upstream cut at its token limit (`finish_reason:
"length"`, or Anthropic's `max_tokens`; issue #1846) is never retried by the
gateway, because the same request would be cut again. The gateway answers it
with HTTP 502 and `X-AI-SDLC-Model-Failure: answer-truncated`, and its
`model-call` event stays `"outcome": "failed", "reason": "truncated"`.

- **Within the budget.** While the generation's allocation has handed fewer
  than two truncated turns (`modelbroker.MaxTruncatedTurns`), the broker does
  not stop the generation. It completes the call with a fixed, content-free
  *truncated turn*: an empty assistant message with `"finish_reason":
  "length"` and no tool call, so no partial answer ever reaches the engine.
  The broker hands it to SCC as an ordinary answer, and SCC answers again,
  ideally in smaller steps. The turn spends one of the allocation's model
  calls like any other, and the next request is the next sequence. The
  worker's mailbox logs it:

  ```text
  model response truncated turn sequence=28
  ```

- **Past the budget.** The next truncation stops the generation as
  `model-answer-truncated` instead of `model-provider`. That stop is followed
  exactly like `model-provider`: the worker is stopped and its workspace is
  exported and captured.

The budget is counted in the ledger by the turn's fixed digest, so a
controller restart does not reset it. A count the broker cannot read stops
the generation as `model-answer-truncated`.

The generator's answer token limit stays the profile's `maxTokens`: 4096 by
default, and up to 8192 with `generationAnswerTokens` and the
`--model-upstream` option. A model that keeps writing whole files past it
will not converge. Prefer smaller issues or a model that makes incremental
edits.

Every other outcome stops as the model call did before #1054, with its
`model-provider` or `model-deadline` stop and its request diagnostics: the
stop helper refused (for example an older mailbox image), no exit within the
30 seconds (an older worker image, which ignores the marker), another exit
code, an observation that could not be retained, no room left in the claim
for the capture, or a workspace without a change. A failed export or a refused
capture is named as for any export or capture.

A worker that exits with code 27 without the controller's stop (the generated
tools can write the same volume) is not exported: it stops as
`worker-exit workerExitCode=27`. The marker only ever ends SCC's own run.

A captured model-failure candidate is logged as `candidate reconciliation:
candidate-captured generationEnded=model-failure trace=...`, and the flow
console's `execution/candidate` event carries `generationEnded=model-failure`
and `exitCode` 27. It is the same unvalidated data as any other candidate: the
generation was cut short, so verification and independent review decide.

The stop needs the worker and mailbox images of this change together: the
mailbox image's helper writes the marker and the worker image's launcher
honors it. With either one older, a model-provider failure stops as before.
This changes no configuration: the execution configuration, its digest and
every compiled workload are unchanged.

#### Scope check continuation (no exit code of its own)

Issue #1296. For a first attempt with generator tools and a publication scope,
the launcher runs the
[scope check](verification-repair.md#scope-check-before-handoff) after SCC's
clean exit and before the build check: when the workspace's changes are
outside the publication scope (counted exactly as verification counts the
exported delta) and the generation's budgets fit, SCC runs once more with a
fixed note listing the violations. It adds no exit code and no capture label.
The continuation's own end maps as a build check continuation's does: a
clean end goes on to the build check (and possibly exit 28); a call-budget,
step-budget, livelock or controller stop end keeps its code (25, 26, 23 or
27); and one that fails on its own, or that the run's own time cuts, gets the
finished candidate restored and exits 28, so the controller bounds its export
as for any cut generation. If that restore fails, the workspace is exported
as it is, which can include the continuation's partial edits: the candidate
is not restored, and verification decides. The scope check never edits a
candidate still outside the scope a second time, though the build check
after it may start its own continuations, which can; verification then
refuses a candidate outside the scope as `out-of-publication-scope` or
`delta-too-large` as before.

To tell whether a scope continuation ran, look in the generation's state
directory for `run/prompt-scope-check.md` and `run/summary-scope.json` (the
first run's summary, moved aside). The step trace includes the
continuation's steps, since SCC appends every run to one audit log. A
candidate inside the scope, or a check that could not tell, leaves neither
file.

#### Unbuilt-final-edit exit 28

Issue #1097. With generator tools offered, the launcher runs the
[build check](verification-repair.md#build-before-finishing-build-check) after
SCC's clean exit: a declared module whose files changed after its last passing
`build_test` run, or that no passing run covered, has an unbuilt final edit.
While the generation's step, time and tool budgets allow, SCC runs again (at
most twice) with a fixed note asking for those builds. Exit 28 is what remains:
SCC finished cleanly, the final candidate still holds an unbuilt final edit,
and no continuation fits (or the last one also ended that way). A
continuation that failed on its own, or was killed when the run's own time ran
out, also exits 28, after the launcher tried to restore the finished
candidate it kept before that continuation. The restore is best effort: if
it fails, the workspace is exported as it is, which can include the
continuation's partial edits, and verification decides. A clean exit also
becomes 28 when the launcher cannot remove the candidate's ignored new files
before the export ([ignored files are not exported](verification-repair.md#ignored-files-are-not-exported)).
It is the launcher's own code, outside SCC's documented codes.

The controller handles it like the [livelock exit 23](#livelock-exit-23): it
retains the observation (code 28) first, exports and captures with every bound
of a clean exit (the store accepts a code-28 export receipt only with the
code-28 row for the same Pod), and stops as `worker-exit workerExitCode=28`
if the workspace holds no change. A salvaged exit 28 can end near the claim's
end (a continuation cut by the run's own time, then the snapshot restore), so
its export is cut to keep the capture's own bound like a time-budget run's,
and without room for it the run stops as `capture-claim-lapsed` without
exporting. A captured candidate is logged as
`candidate reconciliation: candidate-captured generationEnded=unbuilt-final-edit
trace=...`, and the flow console's `execution/candidate` event carries
`generationEnded=unbuilt-final-edit` and `exitCode` 28. Verification and
independent review decide as for any candidate; the label only tells the
operator that the generator's last edit was not built by its CI tool.

The code needs the worker image and the controller of this change together.
This changes no configuration: the execution configuration, its digest and
every compiled workload are unchanged.

#### Syntax-invalid exit 29

Issue #1831. After the generator's last edit, the launcher runs a
deterministic syntax gate over every changed file (`internal/syntaxgate`,
`internal/executor/syntax_check.go`). Python files are compiled with the
worker image's own `python3 -I -B -S` (`compile()` builds the code object in
memory: no bytecode is written and no repository code runs). Go files go
through `go/parser`, JSON through `encoding/json` and YAML through `yaml.v3`
(every document of a stream; aliases are not expanded). No model is called
and nothing is fetched. Every other file is skipped with a recorded reason:
`unsupported-language`, `base-unparseable` (the file's base version already
failed to parse; a base that is not a regular file, such as a link, counts
as no base), `jsonc` (TypeScript configuration such as `tsconfig.json`,
`tsconfig.app.json` or `jsconfig.json`, a file in a `.vscode` directory,
`devcontainer.json`, `.eslintrc.json`), `templated-yaml` (a YAML file
containing `{{` not preceded by `$`: a GitHub Actions `${{ ... }}`
expression, an OpenShift Template or any other YAML without a directive is
parsed as plain YAML), `fixture-path` (a
JSON or YAML file in a `testdata/`, `fixtures/` or `__fixtures__/`
directory, or a Go file under `testdata/`; a Python file is never skipped
as a fixture), `not-regular-file`, `parser-limit`, `over-limit` and
`interpreter-unavailable`. The Python checker runs in a fresh private
directory with an empty environment (apart from `LC_ALL`); isolated mode
keeps a module planted in the repository or on `PYTHONPATH` out of it.

The gate lists the files the export holds. It lists the candidate with the
repository's ignore rules, and the launcher removes every ignored new file
(a virtualenv, a type checker's cache) before every exported exit, with or
without generator tools ([ignored files are not exported](verification-repair.md#ignored-files-are-not-exported)),
so the gate never parses or nudges on a vendored file and the export holds
no file the gate did not see. Only files in a language the gate parses are
read, changed tracked files first, within 64 MiB. A file that does not fit
is skipped as `over-limit` and the gate goes on with the rest, so a large
new file never hides an edit to an existing one.

The gate runs twice:

- **After a clean SCC exit**, once the scope and build checks are done. If a
  changed file does not parse and the generation's step and time budgets
  allow, SCC runs again on the same workspace. This holds with or without
  generator tools: the continuation needs three steps after one model call
  per earlier run, and time for one model call window (plus one tool window
  when the profile offers tools) before SCC's time budget ends. Its prompt is the original
  prompt plus a fixed note (`## Syntax check (ai-sdlc)`). The note names each
  file, its line, its language and the parser's message, sanitized to
  printable ASCII and at most 200 bytes. A path that is not a clean
  repository path (for example one with a space) is listed Go-quoted with
  non-ASCII and control bytes escaped. The note asks for a `build_test` run
  only when the generation offers tools. The launcher does this at most twice
  (`MaxSyntaxNudges`). The continuation works like a build-check
  continuation: the finished candidate is snapshotted first, and a
  continuation that fails or is cut is restored and salvaged.
- **After the export is aligned**, on every exit the controller would export
  (0, 23, 25, 26, 27 and 28). A candidate that still holds an unparseable
  changed file exits 29 instead, or 30 or 31 when a launcher budget ended
  the generation ([exits 30 and 31](#engine-budget-exits-30-and-31)).

Exit 29 is never exported, captured or verified. The controller retains the
observation and stops the attempt as `generation-syntax`. The candidate
spends no verification attempt and no verification repair. The worker logs
`candidate reconciliation stopped safely: generation-syntax ... workerExitCode=29 ... syntaxFile=<path> syntaxLine=<line>`.
The location comes from the termination record's `syntax=<path>:<line>`
field. It is accepted only as a clean repository path with a bounded line,
and it is kept with the observation (`execution_failures.syntax_path` and
`syntax_line`, migration 0106). The flow console's `execution/stop` event is
`failed` with diagnostic `generation-syntax` and the attributes `syntaxFile`
(the base name, since a flow-event value cannot hold `/`; a name starting
with `_` or `.`, such as `__init__.py`, is shown as `file:__init__.py`) and
`syntaxLine`.
Each gate run also writes one line to the launcher's stderr, which is the
executor container's log:
`ai-sdlc syntax gate: stage=<continue|final> outcome=<passed|refused|unavailable> checked=N findings=N skipped=N first=<path>:<line> skipReasons=... skippedFiles=...`.

When the gate cannot tell, it leaves the exit code as it was, and
verification decides as before. This covers an unreadable workspace, a Git
directory with `info/attributes`, more changed content than the gate reads,
and a missing interpreter (the Python files are then skipped as
`interpreter-unavailable`). Python syntax is CPython's syntax as of the
worker image's interpreter. Syntax that only a newer CPython accepts would
be refused unless the file's base version also fails to parse.

The code needs the worker image and the controller of this change together.
This changes no configuration: the execution configuration, its digest and
every compiled workload are unchanged.

#### Engine budget exits 30 and 31

Issue #1865. SCC checks its time and step budgets only between steps,
before each model call. A tool edit takes effect when its call runs, so a
budget can end a generation in the middle of a multi-step edit and leave a
changed file that does not parse. The syntax-check continuations run only
after a clean exit, and a budget exit has no budget left for one. The final
syntax gate still refuses such a candidate, but the cause is the budget
and the unparseable file is its symptom. The launcher therefore keeps the
budget in the exit code instead of replacing it with 29:

| Launcher exit before the gate | Gate refuses | Exit | Stop |
|---|---|---|---|
| 26 (time budget) | yes | 30 | `engine-budget-seconds` |
| 25 (step budget) | yes | 31 | `engine-budget-steps` |
| 0, 23, 27 or 28 | yes | 29 | `generation-syntax` |
| any | no, or cannot tell | unchanged | as before |

Exits 30 and 31 are, like 29, never exported, captured or verified, and
spend no verification attempt or repair. The controller keeps the first
unparseable file's location with the observation (migration 0110 admits
it for 30 and 31; without it the observation is kept without the
location). The worker logs
`candidate reconciliation stopped safely: engine-budget-seconds ... workerExitCode=30 ... syntaxFile=<path> syntaxLine=<line>`.
The flow console's `execution/stop` event is `stopped-safely` (a budget,
not a model fault) with diagnostic `engine-budget-seconds` or
`engine-budget-steps` and the same `syntaxFile` and `syntaxLine`
attributes, so the factory counts it as `generation-stopped`. The engine
self-report row keeps the launcher's budget (`launcher_budget` `seconds`
for 30, `steps` for 31): before these codes such a run exited 29 and read
`engineBudget=seconds.none.disagree`, although SCC and the launcher agreed.
The time-budget code is decided on the launcher's clocks exactly like
exit 26 ([telling them apart](#telling-a-time-out-from-a-step-budget-stop)).

What to do: the generation ran out of budget, so raise `generationSeconds`
(or `generationSteps`), or split the issue. A review repair has the same
budget as a fresh generation
([repair time budget](review-repair.md#repair-time-budget)).

The worker image and the controller of this change go together. A
controller from before it stops an exit 30 or 31 as a generic
`worker-exit-30` or `worker-exit-31`, never exported.

#### Telling a time-out from a step-budget stop

Exit 25 is a step-budget stop. Exit 26 is a time-out, or a step-budget stop
reached at SCC's time budget. A generation no longer reports exit 22. Before
these launchers, code 22 covered both budgets; for those older records, or to
look into an exit 26, use the durable records:

- **Elapsed time.** Compare `execution_failures.observed_at` with the attempt's
  `execution_lifecycles.created_at`. A time-out ends at or after SCC's
  `--max-seconds` (above), plus the setup before SCC starts. A step-budget stop
  usually ends well before it.
- **Model calls.** Count the attempt's `model_calls`. With a model upstream,
  where one call is allowed per step, a step-budget stop typically uses close to
  `maxSteps` calls; a time-out uses fewer calls of longer duration.
- **SCC's audit and summary.** `run/summary.json` reports `exitReason`
  `budget_exceeded` for both, and SCC's audit log in `run/audit.jsonl` shows
  which budget ran out (the [isolated tool-budget evidence](../evidence/2026-11-17-scc-tool-budget.json)
  checked a step-budget marker). These files exist only while the executor
  workspace does; cleanup removes them, so they are not durable evidence. The
  [generation step trace](generation-step-trace.md) keeps a content-free
  summary of the audit log's tool steps with the candidate, and in the
  worker's log line.

The first managed Saferus attempt on 2026-11-17 stopped before this capability
existed. Its seven successful model HTTP responses do not explain its nonzero
executor exit, and cleanup removed the transient diagnostic files. This change
cannot reconstruct that historical cause. Installing a migration over a runtime
with workflow history requires a separately validated upgrade/recovery path;
the empty-install preparation and initial activation commands do not provide it.

When publishing a model response into the executor pod fails because the
mailbox helper exits nonzero, the stop names the helper's bounded exit code,
for example `model-publication-helper-exit-124`:

| Code | Meaning |
|---|---|
| 124 | The helper's own 5-second deadline ended, or it received a termination signal |
| 3 | The response staging file vanished before it could be linked into place |
| 1 | Any other refusal: the request cannot be read (missing or still pending), a response already exists, the response is malformed or mismatched, or the helper's environment (Pod UID, bridge directory) is invalid |

If the controller's own exec deadline ends first, the stop is
`model-publication-helper-transport` instead.

A code 1 after a call that took about 300 s usually means SCC had already
abandoned the request, so the mailbox removed it before the broker published.
Before the mailbox kept long calls active, Node's `fetch` gave up after 300 s
without response headers; see
[calls longer than 300 seconds](../security/offline-model-mailbox.md#calls-longer-than-300-seconds).

As with every publication failure, the call stays uncertain and is never
retried by this diagnostic.

## Model call timeout chain

For a profile call window `W` (`callSeconds`, 60 seconds when omitted), every
timeout in the generator's model path ends after the one that decides it:

| Bound | Value | Set by |
| --- | --- | --- |
| Gateway upstream budget (`budgetSeconds`) | at most `W - 20` | the model upstream document; the installer and the worker's benchmark admission refuse a larger one |
| Broker call cut-off | 15 seconds before the mailbox window ends | `modelbroker.Dispatcher.Deliver` |
| Mailbox window | `W` | the mailbox's `--wait-seconds` |
| SCC attempt and connect timeouts | `W + 15` | `executor.SCCToolConfiguration` and `SC_PROVIDER_CONNECT_TIMEOUT_MS` |

SCC therefore never abandons, and retries, a call that the broker may still
complete; such a call ends at the broker or the mailbox first. A call that
ends at the broker with a provider failure or deadline no longer ends the
generation's work: see [model-failure exit 27](#model-failure-exit-27). SCC makes one
model call at a time and ends a run (exit 0 included) only after its last call
returned, so a zero exit with one of its calls still in flight does not occur.
A test checks the SCC end of the chain for every window
(`TestSCCOutwaitsTheMailboxWindowForEveryCallWindow`).

### Upstream retries inside the gateway budget

The chain ends at the gateway's `budgetSeconds`, but an upstream can run its
own timeout and retry behind it, which the chain does not see. In #1054 the
local evaluation model service (`tools/local_model_service`, `"seconds": 300`)
answered call 16's first attempt with an invalid turn after 71 seconds and
retried within its own 300 seconds, while the gateway gave the whole call 250
seconds: the retry had at most 179 seconds, not the 229 the service planned
for, and the gateway ended the call as `deadline`. An upstream whose own budget
exceeds the gateway's cannot complete a late retry; the gateway's deadline
always wins. Keep an upstream's total time per call (its first attempt and any
retry together) at or below the gateway's per-call budget (`upstream.seconds`,
and the derived timeout the benchmark serves): for the local model service,
set `seconds` no higher than that budget. The broker sends its remaining wait
to the gateway (`X-AI-SDLC-Call-Seconds`), but the gateway does not pass a
deadline on to an `openai` upstream, so the upstream's own setting is what
bounds it. Since #1054 such a late failure no longer loses the generation's
edits, but the call, and the rest of the generation, are still lost.

## Model authorization stops

The broker checks current execution authority before it reserves a model call,
before it sends the call to the provider, and again before it publishes the
response into the executor pod. A refusal names the check and the step that
refused, for example `model-authorization-publication-snapshot`. The
`reservation`, `dispatch` and `publication` checks share these issue-evidence
steps:

| Step | Meaning |
|---|---|
| `snapshot` | The issue evidence is missing or changed: a new issue revision or labels, a withdrawn or changed admission or plan, other criteria, or another authority revision. Also unchanged evidence whose own observation is older than the evidence window while the repository's intake watermark is fresh |
| `snapshot-stale` | The issue evidence is unchanged, but the repository's intake poll watermark is older than the evidence window (twice `pollSeconds`, at most 300 s): intake scans are failing |

Intake records the poll watermark only after a complete scan. One incomplete
scan (`intake scan incomplete at <step>; cursor retained`, see
[intake backoff](intake-backoff.md): a GitHub error, rate limit,
an issue that changed while it was read, or the 90-second scan bound) keeps
the previous watermark. The next scan starts after a backoff of 2^failures ×
30 seconds (a GitHub `Retry-After` can make it longer), except after a
transient failure (a GitHub `5xx` or a request that did not complete), which
is retried after at most one poll interval. The watermark is recorded only
when a scan completes. With the installed 30-second poll interval the
60-second window can end before then, even though nothing about the issue
changed. Battery 29 lost a 16-call attempt to this at the publication check
(issue 187), and on the beta OpenShift cluster two `snapshot-issue-status-5xx`
scans in a row (then retried after 1 and 2 minutes) stopped a generation as
`execution-authority-snapshot-stale` and a verification as
`candidate-import-fence`.

Only this repository-wide staleness is `snapshot-stale`. With a fresh
watermark (scans complete) an issue whose own observation is older than the
window is held behind another issue's lane, deleted or transferred: no
complete scan is known to refresh it, so it is `snapshot` and refuses at once,
as before. Nothing below waits for it, and a queued generation in that state
is retired instead of retained ([source availability](source-availability.md)).

### Bounded wait for stale evidence

On `snapshot-stale` the authorization is checked again instead of refusing at
once. The bound of one wait is `2 × pollSeconds + 90 s`, at most 5 minutes:
150 seconds with the installed configuration (`intake.EvidenceRefreshWait`).
Intake retries a transient GitHub failure after at most one poll interval, so
with short failed scans (a quick 5xx) the bound covers the next scan failing
as well and the one after it completing, about four failed scans in a row.
This coverage is conditional, not guaranteed: the bound counts one scan
duration, so failed scans that themselves run long (up to the 90-second scan
bound each) can outlast it. Nor does it cover: a longer outage, a
DNS failure or a rate limit (both keep the exponential backoff), a longer
`Retry-After`, or with `pollSeconds` above 105 the 5-minute cap, can end the
wait before a complete scan, and the stop is then `snapshot-stale`.

| Where | Checks every | Also ends | Stop when the wait ends |
|---|---|---|---|
| Broker, `reservation` check | 3 s | 35 s plus 15 s before the mailbox request expires | `model-authorization-reservation-snapshot-stale` |
| Broker, `dispatch` check | 3 s | 35 s before the call deadline (the call's or mailbox's expiry less 15 s) | `model-authorization-dispatch-snapshot-stale` |
| Broker, `publication` check | 3 s | 10 s before the mailbox request expires | `model-authorization-publication-snapshot-stale` |
| Generation loop, between model calls | 100 ms | the claim | `execution-authority-snapshot-stale` |

Every wait also ends at the claim and model scope expiry. Before reservation
and dispatch the broker keeps 30 seconds for the provider, the provider's
default completion timeout and the smallest one an installation may select,
plus 5 seconds for the last authorization check (its own bound): a wait that
would leave less refuses instead of reserving or claiming a call that cannot
be answered in time. A check that passes without waiting is not affected.
While the generation loop waits it neither observes the worker nor reads or
delivers model requests.

A request still waits in the mailbox while the generation loop waits, so it
can age. The broker therefore refuses a request with less than those 35
seconds left before its mailbox deadline (its expiry less 15 s) as
`model-provider-time`, after the reservation check and before anything is
reserved: no call is spent, and the stop is not a provider failure. The
30 seconds are fixed, not the gateway's configured completion timeout: that
timeout is a maximum, a fast model answers well within it, and using it as a
minimum would refuse most calls. The 30 seconds are not a guarantee that a
slow model answers in time; the call keeps its own deadline as before. The
database reservation and claim between the check and the provider call take
part of the 5-second margin.

Each wait starts at its own first stale refusal, so on one call the waits can
add up: at most 150 s each at reservation, dispatch and publication with the
installed configuration, always inside the call's mailbox window (the
reservation and dispatch waits end at least 50 s and 35 s before their
deadlines, the publication wait 10 s before the mailbox expires, whichever
comes first). The generation loop can wait another 150 s per stale period
between calls. All waits spend the run's own time budget; none extends the
claim, scope, call or mailbox deadline.

Every repeated check is a complete authorization. A stale result still runs
every other check (`reload`, `record`, `claim-read`, `prepared`, `binding`),
so a stopped lifecycle, an expired claim, a changed placement or a changed
snapshot refuses at once by its own step, even while the evidence is also
stale. Stale evidence never authorizes a step, and the window itself is
unchanged.

`snapshot` never waits. Other steps (`claim`, `record`, `reload`,
`model-policy` and so on) also refuse at once, as before. Before the stale
step existed, stale evidence was reported as `snapshot` by the broker and as
`execution-authority` by the generation loop.

### Verification and stale evidence

The verifier repeats its current proof (the signed request, the candidate, the
issue evidence and the installed policy) before every effect: before each
create, before each import, around collecting results and before it records
the outcome (its fence). When the only fault is repository-wide stale issue
evidence (the intake watermark is old because scans are failing), the
fence waits the same way: it checks the complete proof again every 3 seconds
until the evidence is fresh, the same bound (`2 × pollSeconds + 90 s`, at most
5 minutes) ends, the verification claim has 15 seconds left, or the
verification's own deadline ends, whichever comes first. The wait never renews
the claim, so it is in practice at most about 165 seconds (the claim lasts
180 seconds). While it waits nothing is created, imported, collected or
recorded. Before an import the claim is renewed again after the fence, as
before the import itself. A ready runner waits only 240 seconds
(`repositorytests.ReadySeconds`) for its import marker, so from the creation
of the verification config and pods until every run is imported no fence or
renewal waits for
fresh evidence: there stale evidence stops the run at once, as before. The
waits apply before the config is created and again once every run is
imported, while the tests run and their results are collected. If the
evidence is still stale when the wait ends,
the fence stops as before at its own step (for example
`candidate-import-fence`).

The verifier reads stale evidence like the worker does: a changed snapshot
(another issue revision, a withdrawn admission or plan, other criteria, work
that is no longer running) and every other refusal (policy, receipt, recipe,
claim) still stop at once, also during a wait, and so does one issue's old
observation while the watermark is fresh: it is rejected as before.
Repository-wide stale evidence is unavailable
evidence, never a rejection: a queued verification or review whose proof is
only stale is observed again on the next poll (`observation-unavailable`)
instead of being rejected, and a verification-failure repair handoff stays
pending instead of ending as `stale`.

Queued verifications and reviews are taken oldest first, so a request whose
evidence stays stale repository-wide for a long time (intake cannot scan at
all because of a DNS outage or a rate limit) holds the head of its queue: newer requests of the repository wait
behind it until the evidence is fresh again or the request expires
(`verification.MaxCommandAge`, 30 minutes). Before, such a request was rejected
at once. Nothing is authorized meanwhile; the hold is bounded by the expiry.
An issue that was transferred or deleted and is no longer listed while the
other scans complete has only its own observation stale, so its request is
rejected at once and does not hold the queue.

The independent review, publication and merge stages do not wait yet: stale
evidence still stops their in-flight checks at once (review as `uncertain`,
publication at the proof step `verification`, merge at its published proof).

### Manifest step

`manifest` refuses when the project manifest the process holds is not the one
the authorizing policy binds (its `projectSHA256`): a concurrent policy reload
installed another manifest or cleared it. Preparation resolves the
assignment's workspace context (workspace mark, generation toolchain and
verification command) only from the bound manifest, so it refuses at this
step instead of preparing with another load's manifest or none. The refused
preparation releases its claim as `aborted`, and the worker logs
`candidate reconciliation stopped safely: authority-or-storage`. A built-in
reference repository, or one with no manifest at all, prepares as before.
The broker reports `manifest` like the other steps
(`model-authorization-<check>-manifest`).

## Model reservation stops

A model request that can never be admitted stops with a deterministic,
enumerated reason, apart from an uncertain storage outcome. Logs name only the
stage; request text is never logged.

| Stop stage | Meaning |
|---|---|
| `model-request-too-large` | The request is over the 128 KiB call bound; refused before anything is read or reserved |
| `model-reservation-request-too-large` | The ledger refused the request's size (defense in depth behind the check above) |
| `model-reservation-model-policy` | The ledger refused the call window, the request shape, the call reference or the durable ledger binding (for example a repair child's allowance that does not bind its lineage); the transaction rolled back |
| `model-reservation-budget-exhausted` | The request does not fit the remaining call or byte budget of the ledger (the work item's, an allocation's, a repair allowance, or the independent review's 1 MiB input budget) |
| `model-reservation-<decision>` | Another committed ledger decision that reserved nothing: `inactive`, `pending`, `response-handoff-pending`, `sequence-mismatch`, `pod-mismatch`, `model-mismatch` or `replay-mismatch` |
| `model-reservation` | A database error: the reservation may or may not have committed, and the call is stopped as uncertain |

The worker logs these as `candidate reconciliation stopped safely:
model-reservation-budget-exhausted ...`, and the independent review as
`independent review stopped safely: model-reservation-...`. The execution's
flow event still reports the claim's stop reason (`uncertain`, as for other
controller stops); the stage in the stop line is the bounded diagnostic.

The [mailbox compacts](../security/offline-model-mailbox.md#request-compaction)
a growing conversation before it reaches the broker, so a long generation or
review repair keeps each request under the bound. A request it cannot compact
is refused in the pod with `413 request_too_large` and never reaches the
broker.

## Review request stops

The independent review broker refuses a reviewer model request before any
reservation or provider call, and names the reason:

| Stop line | Meaning |
|---|---|
| `independent review stopped safely: model-request-binding` | The request does not bind: an unreadable or changed reviewer profile, a mailbox envelope for another attempt or with a wrong digest, a model or `max_tokens` outside the signed profile, a gap in the recorded turns, or a request after a final verdict |
| `independent review stopped safely: model-request-turn-budget` | The request binds, but its sequence is beyond the signed profile's `maxSteps` (at most 8): the reviewer spent its turns without a final verdict |

The broker sends the last permitted turn (`sequence == maxSteps`, from turn 2)
with [`tool_choice: "none"`](review-model-guard.md#final-turn-no-tool-calls)
and refuses a tool call there as `model-review-budget-exhausted`, and an
answer without a valid verdict line as `model-response-policy`. A
`model-response-policy` stop line also names the rule that refused the
answer (`refusal=<rule>`, and `first=<rule>` after a re-ask; a
`tool-arguments` rule adds `argument=<tool>:<check>`, see
[read tool arguments](review-model-guard.md#read-tool-arguments), issue
#1860), and the review
stops with the reason `response-policy-<rule>`
([response-policy stops](review-model-guard.md#response-policy-stops), issue
#1856). Unlike the
stops in the table above, these come after the provider answered.
`independent review stopped safely: model-review-budget-exhausted` means the
reviewer reached its step budget without a verdict: a read request beyond
its remaining read steps that no
[forced verdict turn](review-model-guard.md#step-budget-forced-verdict)
answered, or a last turn without a verdict. The provider received that turn's
request (and possibly one forced or re-asked request), and the run's reason
is `review-budget-exhausted`, not `uncertain`. With the opt-in
[format re-ask](review-model-guard.md#format-re-ask-opt-in), such a turn is
re-asked once per review before it stops; the re-ask's own steps stop as
`model-reask-authorization`, `model-reask-reservation` or
`model-reask-provider`. A well-behaved reviewer therefore never
reaches `model-request-turn-budget`; it appears with a worker that sends
another request regardless, or with a controller image older than this
change. Before this stop had its own name, it was reported as
`model-request-binding` (battery 31, issue 227). Like every review stop, it
fails the run without replay.

An approved review of an external review repair candidate also needs one
bounded verdict line per declared item, read from the provider's exact final
message. Without them it stops as `independent review stopped safely:
item-verdicts` (see [per-item addressing](external-review-repair.md#per-item-addressing)).

## Mailbox read stops

The generator's drive (`candidate reconciliation stopped safely:
execution-read-<step>`) and the independent review's drive (`independent
review stopped safely: model-mailbox-read-<step>`) read each model request
from the executor pod with the fixed `/model-mailbox read` helper. A failed
read names one bounded step:

| Step | Meaning |
|---|---|
| `before-observation`, `after-observation` | The pod observation before or after the read failed |
| `helper-transport-exec` | The exec upgrade or its stream failed: a dropped connection or refused dial, an abnormal closure, or an upgrade answered with a Kubernetes `Status` body and code 429, 500, 502, 503 or 504 |
| `helper-transport-relay` | The API server accepted the upgrade, but its own hop to the kubelet failed: from Kubernetes 1.30 its stream translator answers `101`, then sends an `InternalError` status with code 500 on the error channel (for example "error dialing backend") and closes normally |
| `helper-transport-deadline` | The exchange's own 5-second deadline, or the caller's deadline, ended before a complete answer. A hung helper also ends here, not as `helper-exit-124`: the exchange's deadline fires before the helper's own 5-second limit can report its exit |
| `helper-transport-expired` | The assignment expired during the read |
| `helper-transport-upgrade` | The exec upgrade was refused without a Kubernetes `Status` body on both protocols: WebSocket first, then the single SPDY attempt (see [helper exec protocols](#helper-exec-protocols)). Not repeated |
| `helper-transport` | Any other exchange failure: a permission refusal; another refused upgrade answered with a `Status` body, for example a vanished pod; a certificate or TLS verification failure; a protocol violation (unknown channel, text frame, oversized output, missing, malformed or other failure status, unexpected stderr); or a cancelled controller |
| `helper-exit-N` | The helper exited with code N (1 to 255) |
| `envelope-<rule>` | The helper printed an envelope that the controller refused. `<rule>` names the first rule broken (see [envelope refusal rules](#envelope-refusal-rules)). Controllers older than issue #1842 report every rule as plain `envelope` |

Batteries 36, 37 and 39 lost whole attempts at
`model-mailbox-read-helper-transport` and `execution-read-helper-transport`
although the work was fine (issue #826). The read helper only reads the
pending request file and receives no stdin, and the drive publishes a
response only after the read has returned, so repeating a read never
duplicates an effect or reads after an acknowledgement. An `exec`, `relay` or
`deadline` failure is therefore repeated within the same read, bounded by
attempt starts as for
[transient pod reads](../security/offline-executor-runtime.md#transient-reads-reasons-and-the-readiness-grace): another
attempt starts while 3 seconds have not passed since the first or until 3
attempts were made, and only while a whole 5-second attempt plus the
after-observation still fit before the assignment expiry and the drive's
deadline. Each attempt keeps its own 5-second bound. The step names the last
attempt's cause. An expiry, the plain `helper-transport` causes and a helper
exit stop at once. The `respond` exchange that publishes a response is never
repeated. Other connection errors before the upgrade (for example a refused
connection while the API server restarts) count as `exec` and are retried
within the same bounds. Controllers older than this change report all these
causes as `helper-transport`.

### Envelope refusal rules

Issue #1842: a generator stopped after 17 successful calls with `step=envelope`, and the stop did not say which rule refused the request. The controller's read (and the tool read) now names the rule as `envelope-<rule>`. `modelmailbox.Decode` and `Envelope.Validate` check the rules in this order, and the first broken rule is named. There are two exceptions. For a tool request, the tool call cap (16) is checked after `expired` and the digest format, so an expired tool request past the cap names `expired`. For both request kinds, `status` is checked before the digest binds the payload:

| Rule | Meaning |
|---|---|
| `size` | The envelope is larger than its decode bound. A controller read cannot reach this rule because each read's output bound already refuses a larger answer (`helper-transport`). It is named so that every refusal names a rule |
| `fields` | Not one JSON object with exactly the nine envelope members, each present once and not null |
| `encoding` | A member has the wrong JSON type, or the payload is not valid base64 |
| `version` | Another protocol version or envelope kind |
| `identity` | Another attempt or pod UID |
| `sequence` | Sequence 0, or past the call cap (64) or the tool call cap (16) |
| `expired` | The window (`expiresAt`, minted by the pod as publication time plus the call window) passed on the controller's clock |
| `digest` | `requestSHA256` is malformed or does not bind the payload |
| `status` | A request carries a status |
| `request-size` | The payload is empty or over 128 KiB (800 KiB for a tool request) |
| `request-shape` | The payload is not exactly one JSON object with unique members |
| `field` | A request member outside the allowlist |
| `model` | The model is missing, not a string or over 128 bytes |
| `messages` | `messages` is missing, not an array, or has fewer than 1 or more than 256 items |
| `stream` | The request asks for streaming |
| `tool` | A tool request's `tool` or `target` is missing or too long |

The read helper runs the same `Decode` and `Validate` inside the pod, on the pod's clock, and exits 1 on any refusal (`helper-exit-1`). So an `envelope-<rule>` stop at the controller can come only from:

- **`envelope-expired`**: the only rule that depends on the clock. The request's window passed between the helper's check and the controller's, or the pod clock runs behind the controller's. The stop line records controller timestamps only. It proves a pod clock behind when the window ended before the read started, and otherwise leaves the cause open (see below):

  ```text
  generator model read stopping: step=envelope-expired transient=false consecutive=1 windowPassedMs=95000 readMs=300 podClock=behind
  ```

  `windowPassedMs` is how long before the refusal the window ended, and `readMs` is how long the read took. The verdict compares the window's end with the start of the read on the controller's wall clock. When the window ended before the read started (`podClock=behind`), the helper accepted an envelope that had already expired by the controller's clock. That proves the pod clock was behind, for example a drifting guest clock under a VM-based sandbox runtime. Otherwise the window ended while the read was in flight (`podClock=window-ended-during-read`). That value does not prove the cause. The request may have aged in the mailbox until the end of its window: a drive that waits on stale issue evidence, or a long streak of tolerated transient reads, does not read requests while it waits. Or the pod clock may be behind by less than the read took.
- **Any other rule**: the read helper image and the controller were built from different rules (a version skew between the mailbox image and the worker).

Neither case raises a limit. The mailbox already keeps the generator and the controller within the same request bounds before publication. A request over 126 KiB is compacted by replacing earlier tool results (`CompactRequest`). One that cannot be compacted, or that is over 1 MiB, is refused with `413 request_too_large`. Any other invalid request is refused with `400 invalid_chat_request`, or with `400 reviewed_profile_rejected` on a mailbox restricted to the reviewed profile, whatever the rule. These refusals are logged in the mailbox container with their rule and counts only:

```text
model request refused reason=messages bytes=131000 messages=257
reviewed model request rejected reason=profile bytes=2048 messages=3
```

An expired model request cannot be delivered. Before the keepalive commit (240 seconds), the mailbox answers the generator `504 mailbox_deadline` when the window ends. In a window longer than that, the mailbox has already sent `200` and cuts the body instead, so the generator sees a transport failure. In both cases the mailbox has numbered the call, while the call ledger requires consecutive sequences. So the stop is final, and it names the call window as the limit that ended the run.

An expired tool request is different. The mailbox answers it `504 tool_deadline`, with no keepalive, and the tool dispatch admits skipped sequences. A controller read that refuses it still stops the run, as `execution-tool-read-envelope-expired`, because an integrity or window refusal of a read is never tolerated.

### Transient read failures across polls (generator)

A generator drive also answers generator tool calls, reading each pending
call with the fixed `/model-mailbox read-tool` helper (one exchange, 15-second
bound). A failed tool read stops as `candidate reconciliation stopped safely:
execution-tool-read-<step>` with the steps above (`execution-tool-read` when
the failure has no named step). Controllers older than issue #1008 report
every tool read failure as plain `execution-tool-read`.

In quarkus-super-heroes#27, one failed tool read ended a generation that was
running normally (issue #1008). Both generator reads, the model request read
and the tool read, now treat a failure of the transport class as "nothing
observed this poll" and read again on the next drive cycle:

- `helper-transport-exec`, `helper-transport-relay`, `helper-transport-deadline`
  (for the model read, only after the in-read repeats above);
- `helper-exit-124`: the helper reached its own 5-second limit or received a
  termination signal;
- `before-observation` or `after-observation` only when the pod GET itself
  failed (a transport error or a 429/5xx answer after the pod read's own
  repeats) while the session was still valid. A certificate or TLS
  verification failure on the pod GET is a configuration fault, as on the
  exec path, and is never tolerated. An `after-observation` failure may
  follow a request the read already validated: it is not delivered, it is
  read again on the next cycle, and until it is delivered a zero worker exit
  stops the run as `execution-sequence` instead of passing it unanswered.
  A later read at that sequence must return the same request: a different
  one stops the run as `execution-sequence` before anything reaches the
  model.

The third consecutive transient failure on the same read stops the run, as
`execution-read-<step>` or `execution-tool-read-<step>`. Any read that
observes the mailbox (a request or "nothing pending") resets the count. A
streak is also bounded in time, measured from the start of its first failed
read: 110 seconds for tool reads (the shortest tool window, 120 seconds, less
the 10-second answer margin) and 50 seconds for model reads (the shortest
model call window, 60 seconds, less the same margin). A transient failure
after that bound stops the run. The bound is checked only when a failure
ends, so a request read right after a long streak may have waited longer;
that stays safe, because an expired request fails envelope validation and a
live one's run ends at its own deadline.

Every other failure still stops at once: an invalid or misbound envelope
(`envelope-<rule>`), any other helper exit, a permission refusal, a refused upgrade
or protocol violation (plain `helper-transport`), an expired assignment
(`helper-transport-expired`), a cancelled controller, and a pod observation
that was read but did not match the binding (identity, specification,
restarts or images). An observed worker exit is handled as before. A
tolerated failure returned no request, so nothing is delivered or run for it;
a tool call still runs at most once, only after a successful read. The worker
log names each tolerated failure, the stop, and the recovery:

```text
generator tool read tolerated: step=helper-transport-exec consecutive=1 limit=3
generator tool read recovered: consecutive=1
generator model read stopping: step=helper-transport-relay transient=true consecutive=3 limit=3
generator tool read stopping: step=envelope transient=false consecutive=1
```

The independent review's drive (`model-mailbox-read-<step>`) is unchanged.

## Readiness stops

An attempt that stops before the executor runs logs a `readiness` stage. A
refused toolchain copy is named `readiness-toolchain-*` (see
[project manifest installation](project-manifest-installation.md)). Every
other refusal of the starting pod now names one bounded step; the stop,
cleanup and the exact pod acceptance are unchanged:

| Stage | Meaning |
|---|---|
| `readiness-uid` | The recorded pod UID is malformed (a programming guard) |
| `readiness-request` | Reading the pod failed (no answer within 5 s, or the connection failed) |
| `readiness-permission` | Reading the pod was denied |
| `readiness-status` | The read returned a status other than 200 |
| `readiness-deadline` | The start budget or the claim ended while the pod was still starting |
| `readiness-template` | The pod differs from its compiled template plus the observed RuntimeClass additions |
| `readiness-phase` | The pod left Pending/Running |
| `readiness-containers` | A worker or mailbox container restarted, terminated or reported an unexpected state |
| `readiness-containers-before-init` | A worker or mailbox container was created or ran before every init container completed |
| `readiness-containers-unstable` | A worker or mailbox container observed earlier (created or running) changed its container ID or vanished |
| `readiness-containers-created` | A worker or mailbox container reported waiting with a container ID that is not the kubelet's created state, or returned to it after running |
| `readiness-init-count` | The init container statuses were not the compiled ones (extra, missing, or an empty list when one is required) |
| `readiness-init-identity` | An init container was out of order, restarted or has a previous termination |
| `readiness-init-image` | An init container runs another image than its pin |
| `readiness-init-terminated` | An init container terminated out of order, without a container ID, or with a terminated container ID different from its status |
| `readiness-init-running` | An init container ran before the previous one completed, or without an ID or image |
| `readiness-init-created` | An init container reported waiting with a container ID that is not the kubelet's created state, or before the previous one completed |
| `readiness-init-waiting` | An init container waited for a reason other than PodInitializing or ContainerCreating |
| `readiness-init-state` | An init container reported no single state |
| `readiness-init-unstable` | An init container observed earlier vanished, changed its container ID, or returned to created after it ran |
| `readiness-bind` | The executor session could not be bound to the running pod |
| `readiness-bind-unstable` | The bound session observed other init containers than readiness did |

### The created-but-not-started state (issue #790)

Between two kubelet status updates a container can be *created* by the
container runtime but not yet *started*. The kubelet then writes it as
`waiting` with its container ID, its image, and no reason or message
(`convertToAPIContainerStatuses`, `ContainerStateCreated` in
`pkg/kubelet/kubelet_pods.go`). Before this change, readiness required every
waiting container to have no container ID, so this legitimate state refused
the pod and stopped the attempt at plain `readiness` with 0 model calls.

Evidence from evaluation battery 25: an init-state recording of
`executor-a22df1c0-…-1` shows `install-runner` terminated with exit code 0 at
03:58:57Z, `copy-toolchain` running at 03:58:59Z, and the pod Failed at
03:59:02Z with `copy-toolchain` terminated by SIGTERM (exit code 143): the
controller deleted a healthy pod a few seconds into its init sequence. Two
consecutive attempts did this, with no RuntimeClass failure logged. The
recorder polls every 0.3 to 2 s and did not capture the status the controller
refused. Checked against the kubelet source, the candidates fall into three
groups: `started: false` and an empty `state.terminated.containerID` are
already accepted; a shorter or reordered list and a previous state are not
written for this pod (the kubelet writes one status per spec container in spec
order, and a previous state needs a restart); the created state is written and
was refused. This is the best-supported cause; the refused status itself was
not captured.

Readiness now accepts exactly that state and nothing broader:

- waiting with no reason and no message, a well-formed container ID, no
  restart and no previous termination; an image ID, when already reported,
  must match the pin (a started container must report one);
- an init container only when every earlier one exited 0; a worker or mailbox
  container only after the init sequence completed;
- the created container's ID is held like any other: it must be observed
  again with the same ID (for a worker or mailbox container too), and a
  container observed running or terminated is never accepted as created
  again;
- a running pod (`Bind` and every later session observation) still requires
  every init container terminated and both main containers running;
- a created container whose start fails never becomes acceptable: the kubelet
  then reports a reason (for example `RunContainerError`), a restart or a
  failed pod, which refuses it (`readiness-init-created`,
  `readiness-containers-created`, `readiness-init-identity` or
  `readiness-phase`). If it simply stays created, the start budget ends at
  `readiness-deadline`. Either way the attempt fails closed.

A waiting status with a container ID and any reason (for example
`CreateContainerError`, or `PodInitializing` with an ID) is still refused, as
is every other rule above. The repository-tests observation of the verifier
accepts the same created state as waiting.

## Helper exec protocols

Every fixed helper (mailbox read and respond, source import, start, stop,
export, trace, review and repository-tests transfers) runs through one pod
exec. The controller opens it over WebSocket (`v5.channel.k8s.io`) first.
That needs the API server's stream translator (feature gate
`TranslateStreamCloseWebsocketRequests`, on by default from Kubernetes 1.30).
OpenShift 4.21 (Kubernetes 1.34) disables the gate, so the WebSocket reaches
the container runtime, which refuses V5 with a plain `403` (issue #1168;
CRI-O logs `unable to upgrade websocket connection`). When the WebSocket
upgrade is refused before a `101` (a bad handshake) without a Kubernetes
`Status` body, nothing ran, so the same exchange makes exactly one SPDY
attempt (`v4.channel.k8s.io`), within the same deadline, as kubectl does. A
`101` with another subprotocol never falls back: the helper may already have
started. Once SPDY has opened a stream after such a refusal, the controller's
API client (one per controller cycle, shared by its sessions) uses SPDY
directly for every later helper; a new client tries WebSocket first again.

The SPDY exchange keeps the WebSocket guarantees: the same per-channel byte
limits (output over its bound, stderr or status over 8 KiB fails the
exchange), the exchange's deadline over the whole upgrade and stream (the
connection takes the deadline and is closed when it ends, so a stalled
upgrade answer cannot outlive it), stdin delivered and then closed, an
explicit, strictly decoded status (the kubelet writes one on success too),
the helper's exit code, and `Forbidden` mapped to a permission refusal. It is
never a retry: a refusal answered with a `Status` body (a permission refusal,
a vanished pod, a throttled or unavailable API server) makes no SPDY
attempt, and a failure after either stream opened is not repeated, because
the helpers are not idempotent.

Differences from the WebSocket path:

- A connection that ends before any status is the transient `exec` cause
  (`helper-transport-exec` for reads), as an abnormal WebSocket closure is.
  A status-less end while the connection stays open is a protocol violation.
- A single SPDY stream reset by the peer reads as a clean end of that stream
  (client-go's SPDY library does not expose the reset to the reader). The
  explicit status still has to arrive and decode, and every helper's output
  is validated by its consumer (strict receipts, envelope validation, the
  export's bundle decode and source binding), so a truncated output fails
  there instead.
- A helper that exits nonzero before reading all of its stdin is named by
  its exit code; over WebSocket that case stays an interrupted exchange.

When both upgrades are refused, the stop names it: `source-helper-upgrade`,
`export-helper-upgrade`, `execution-read-helper-transport-upgrade`,
`import-helper-upgrade` (independent review) or `*-import-transfer-upgrade`
(verification). `./install.sh local --platform openshift` prints whether
the cluster translates WebSocket exec (`execProtocol`, inferred from the
cluster FeatureGate configuration after its preflight); either answer works.

## Source import stops

Before the generator starts, the controller imports the pinned source into
the executor pod. A failed import used to stop as a bare `source` (the
OpenShift 4.21 beta, issue #1168). It now names the step; the independent
review's import names the same steps as `import-<step>`:

| Stop | Meaning |
|---|---|
| `source-input` | The source was empty, over the wire bound, or not the assignment's source and tree (a programming guard; nothing was sent). |
| `source-before` | The observation before the import failed. |
| `source-helper-upgrade` | The exec upgrade was refused on both protocols (see [helper exec protocols](#helper-exec-protocols)). |
| `source-helper-transport` | The import helper exchange failed otherwise (a dropped stream, its deadline, a permission refusal, a protocol violation). |
| `source-helper-exit-N` | The import helper exited with code N (1 to 255). |
| `source-receipt` | The import receipt did not match the source. |
| `source-after` | The observation after the import failed. |

A bare `source` remains when the lifecycle refused the effect before or after
the import itself (authority or storage).

## Candidate export stops

After the generator's worker exits (exit 0, the step-budget, time-budget, livelock or unbuilt-final-edit exit, or the model-failure exit after the controller's own stop), the
controller exports its workspace. A failed export used to stop as a bare
`export`. It now names the step:

| Stop | Meaning |
|---|---|
| `export-before` | The observation before the export failed (a transport or permission error). |
| `export-before-running` | The worker was not terminated when the export began. |
| `export-helper-upgrade` | The exec upgrade was refused on both protocols (see [helper exec protocols](#helper-exec-protocols)). |
| `export-helper-transport` | The export helper exchange failed otherwise. |
| `export-helper-exit-N` | The export helper exited with code N (1 to 255). For a refused workspace, N names the rule: 3 a path outside the bundle rules, 4 a link, hard link, special node or setuid/setgid/sticky file, 5 one file over the size limit (for example a compiled test binary left in the workspace), 6 the total content over its limit, 7 too many entries or files. Any other failure is 1, and 124 is the helper's own time limit. |
| `export-decode` | The exported bundle was invalid or bound to another source. |
| `export-after` | The observation after the export failed. |
| `export-after-identity` | The worker's exit changed between the two observations. |

The export has a 46-second budget. The first observation keeps 35 seconds for
the 30-second export and the observation after it, so a quick failure of the
first observation can still be retried for about 5 seconds instead of losing a
finished candidate.

## Candidate capture stops

After the export, the worker captures the workspace as an unvalidated
candidate ([candidate capture](../security/candidate-capture.md)). A refused
capture used to stop as a bare `capture`, and the request's stop reason was
`uncertain`, whatever the cause. Each refusal now names one reason from a
closed list (`candidate.CaptureRefusals`, issue #984). The worker logs
`candidate reconciliation stopped safely: capture-<reason>`, counts the stop
under the same bounded stage, and stops the execution request with stop reason
`capture-<reason>` (migration 0059). The one exception is a repair that
changed nothing net, which stops as `repair-no-change`.

| Reason | Stage in the log and metric | Meaning | Flow console |
|---|---|---|---|
| `repair-unchanged-tree` | `repair-no-change` | A repair's net tree equals the tree it was asked to change: for a verification or review repair, the rejected candidate's tree; for an external review repair, its starting tree once the declaration is taken out. The repair can have edited files and run `build_test` and still addressed nothing. | `stopped-safely`, `repair-no-change` |
| `no-change` | `capture-no-change` | The export's tree equals the original source tree, including after a [time-budget exit](#time-budget-exit-26) that changed nothing. | `stopped-safely` |
| `export-size` | `capture-export-size` | The export was empty or over the wire bound. | `failed` |
| `bundle` | `capture-bundle` | The export, or its tree digest, did not decode. The export step already checks the bundle (`export-decode`), so this is unexpected. | `stopped-safely` |
| `external-review-declaration` | `capture-external-review-declaration` | An external review repair's declaration of the items it addressed was malformed, or named an unknown or repeated item. | `failed` |
| `external-review-scope` | `capture-external-review-scope` | An external review repair changed a file outside the publication's allowed scope (`externalreview.CheckDelta`). | `failed` |
| `delta-build` | `capture-delta-build` | The delta could not be built, reconstructed or encoded within its bounds, for example too many changes, or an export bound to another source. | `failed` |
| `store` | `capture-store` | The capture transaction refused or failed. It rechecks the export receipt (Pod, exit code, digest and size) and every model call's confirmed handoff, so a pending or ambiguous call stops here. | `stopped-safely` |
| `proof-phase` | `capture-proof-phase` | Current authority was refused before or after the insert (policy, intake generation, preparation, placement, model policy or binding), or the lifecycle was not in the phase capture needs. | `stopped-safely` |
| `claim-lapsed` | `capture-claim-lapsed` | The execution claim ended during the capture, or a [time-budget exit](#time-budget-exit-26) left less than one second before the capture's own bound, so it was not exported. | `stopped-safely` |
| `timeout` | `capture-timeout` | The capture's own 20-second bound, or the caller's deadline, passed within the claim. | `stopped-safely` |
| `canceled` | `capture-canceled` | The caller canceled the capture before any deadline passed. | `stopped-safely` |
| `prepared-input` | `capture-prepared-input` | A prepared input did not decode: the original source, the assignment, the repair's starting tree or its review items. An assignment refused only because its expiry or its external review round's deadline passed is `claim-lapsed` (or `timeout`/`canceled` when the capture's context ended first), never `prepared-input`. | `stopped-safely` |
| `lifecycle` | `capture-lifecycle` | The lifecycle could not capture at all: a concurrent capture held it, or it had already stopped or captured. The claim is not stopped again. | `stopped-safely` |
| `internal` | `capture-internal` | The capture panicked. | `stopped-safely` |
| `format-failed` | `capture-format-failed` | The manifest's formatter (the [format step](project-manifest-installation.md)) exited nonzero on the exported candidate, typically because it cannot parse a changed file (issue #1831, migration 0106). A formatter timeout, an invalid runner result, or a result that is no verdict (a formatter the runner could not find or start, or a shell's 126/127: `skipped/formatter-unavailable`; a formatter a signal killed, or a shell's 129 to 192: `skipped/infrastructure`) is not this refusal: the candidate is captured unformatted, as before. | `failed` |

Like `uncertain` before it, every reason is terminal for the attempt. It
grants no candidate, retry, claim renewal or release, and only the claim
holder can write it. The reasons that refuse the exported work itself
(`export-size`, `external-review-declaration`, `external-review-scope`,
`delta-build`, `format-failed`) show in the flow console as a `failed` execution, and in
`/api/factory` as category `generation-refused` (a safe stop is
`generation-stopped`). A retry of the same work would be
refused again. Every other reason is a safe stop. Of the safe stops, the
ones that point at a fault rather than an expected outcome stay incidents
(andon) in `/api/factory`, as their `uncertain` stop was before:
`capture-internal`, `capture-store`, `capture-prepared-input`,
`capture-proof-phase` and `capture-bundle`. `capture-no-change`,
`repair-no-change`, `capture-claim-lapsed`, `capture-timeout`,
`capture-canceled`, `capture-lifecycle` and the refusals of the work are not. The authority and lifecycle
reasons (`claim-lapsed`, `timeout`, `canceled`, `proof-phase`, `lifecycle`) are still
`ErrAuthority`; the others are a separate `ErrCaptureRefused`, so the two are
never mistaken for each other.

A refused capture's stop line also carries the generation's
[step trace](generation-step-trace.md) as `trace=...`, as a step-budget run
without a change does, whenever the trace was read. For example, in
`candidate reconciliation stopped safely: repair-no-change cleanupPending=false workerExitCode=0 failureRecorded=false trace=n11.r4.l0.s1.q0.e4t-.b2.h0.o0.x0`,
the test file count is `t-` (unknown): the delta may not exist, so its test
files are not counted. The trace is not stored, because there is no candidate
to keep it with.

A worker running against a schema without migration 0059 has the named stop
reason refused and stops the request as `uncertain`, as before. Its log line
and metric still name the reason. Migration 0059 only relaxes the stop reason
check, so configuration upgrades may apply it (`store.RelaxationMigrations`).

## Verification transport stops

The verifier logs `verification reconciliation stopped safely: <stage>`. For
the repository-tests recipe, a stop while its three runs (`baseline`, `tests`,
`candidate`) execute now names one bounded step. A stop that concerns all
three runs is `runs-deadline` (the runs outlived their deadline), `runs-renew`
(renewing the verification claim failed) or `runs-context` (the verification's
deadline ended between observations). After the runs,
`already-satisfied-review-renew` means renewing the claim failed while the
independent reviewer was confirming an already-satisfied decision (issue
#1102): the stop is uncertain and records no decision. Any other stop names the run and its
step, for example `candidate-import-transfer-timeout`:

| Step | Meaning |
|---|---|
| `import-renew`, `import-fence` | The claim renewal or the authority fence before an import failed. A fence whose only fault is repository-wide stale issue evidence (failing intake scans) first waits for a complete intake scan (see [verification and stale evidence](#verification-and-stale-evidence)) |
| `unimported-success` | The pod succeeded before its source was imported |
| `observe-request`, `observe-permission`, `observe-status` | Reading the pod failed, was denied, or returned another status |
| `observe-template`, `observe-phase`, `observe-container`, `observe-progress` | The pod differs from its template, failed, has a refused container state, or ended without a completed tests container |
| `observe-service` | A `verification.services` sidecar terminated before the tests container finished, was OOM-killed, or exited other than as a kubelet stop (0, 137, 143). Its failure could have made the tests fail, so the run counts as no result |
| `import-before-*`, `import-after-*`, `ready-after-*` | The same observation steps around the import and the ready marker; `-state` means the observed containers changed |
| `import-transfer-*`, `ready-transfer-*` | The helper exchange through the API server failed: `-request`, `-permission`, `-timeout`, or `-upgrade` when the exec upgrade was refused on both protocols (see [helper exec protocols](#helper-exec-protocols)). `-timeout` covers the exchange's own bound as well as the verification's deadline; before #1731 an own-bound expiry was named `-request` |
| `import-window` | The runner's marker window had already closed when its import was due (see the import log line below), so no import was attempted |
| `import-exit`, `ready-exit` | A helper exited nonzero |
| `import-receipt` | The import receipt did not match the source |
| `import-repeat` | A second import was refused |
| `observe-uid` | The recorded pod UID is invalid |

Since issue #1861, `runs-renew`, `import-renew` and `import-fence` also name
why the renewal or fence failed, from a closed set: for example
`runs-renew-evidence-stale` or, after a failed cleanup,
`cleanup-after-runs-renew-evidence-stale`. The metric uses the same stage.
The stop itself is unchanged. A failure that carries no cause keeps the bare
stage.

| Cause | Meaning |
|---|---|
| `claim-bound-stale` | The issue evidence stayed stale (intake scans failing) until the fence's wait reached the claim's 15-second reserve. The wait never renews the claim. With a fresh 180-second claim the reserve ends 165 s in, after the default wait bound (150 s at `pollSeconds` 30), so this needs `pollSeconds` 38 or more, or a claim capped by the command's expiry |
| `evidence-stale` | The evidence stayed stale until the wait's own bound (`2 × pollSeconds + 90 s`, at most 5 minutes) or the verification's deadline ended it. With the defaults a stale wait after every run is imported stops here |
| `no-wait-stale` | Stale evidence where no wait is allowed: before every run is imported |
| `issue-observation-stale` | Intake scans complete, but none observed this issue within the evidence window (held behind a lane, deferred, deleted or transferred). It refuses at once and never waits |
| `evidence-unavailable` | The current proof could not be read (an observation, the policy or the manifest), rather than refused |
| `proof-refused` | The current proof was refused: a changed snapshot, policy, receipt or candidate |
| `proof-changed` | The current proof passed but names another command |
| `claim-lost` | The verification claim is no longer held: replaced, its lease or command expired, or the request is gone |
| `claim-unavailable` | Renewing or checking the claim failed for another reason (identity, connection, timeout) |

A fence that paused to wait for fresh evidence also logs one line when it
ends, also when the verification's deadline ended it during its first
pause: `verification evidence wait: checks=<n> waitedSeconds=<s>
outcome=<fresh, verification-window or a cause above>`. Its timestamp less
the waited seconds is when that fence began, to the second. The evidence was
already stale then, possibly for longer: the line does not say when it went
stale. The line carries counts and causes only.

The stop and cleanup are unchanged. A failed cleanup after such a stop keeps
the step, for example `cleanup-after-runs-renew`.

### Repository-tests import bound and log (#1731, #1740)

The three runs' pods start together, and each runner waits `ReadySeconds`
(240 seconds) from its own start for its import marker. The controller
imports the runs one after another (baseline, tests, candidate), each as
soon as its runner is ready, so the candidate's window must hold all three
imports and their ready steps. 240 seconds holds three imports of about
69 seconds each, about 100 MiB at the 1.5 MiB/s observed over SPDY exec into
a Kata sandbox. Until #1740 the wait was 120 seconds: with 30-second imports
of a 45 MiB tree the candidate's import had only 13 seconds left and stopped
as `candidate-import-transfer-timeout`.

Each import gets a bound scaled by the wire size of the tree:
30 seconds plus one second per MiB, at least 30 and at most 75 seconds. The
ceiling keeps a 15-second reserve for the ready step inside the fixed
90-second bound one run's import and ready share. The bound is also capped
by the run's own marker window: the tests container's start time (as the
kubelet reports it) plus `ReadySeconds` (240) minus the same 15-second
reserve. A runner whose window has already closed gets no import and stops
as `import-window`. The longer wait lengthens each run pod's deadline
(`activeDeadlineSeconds`) by 120 seconds; a pod whose tests finish still
ends at once.

Every import logs one line with sizes and durations only (never a path, a
SHA, a pod UID or helper output):

```text
repository tests import: run=baseline bytes=lt64MiB startedAgoSeconds=12 boundSeconds=66 elapsedSeconds=31 outcome=ok
```

- `bytes` is a size class: `lt1MiB`, `lt4MiB`, `lt16MiB`, `lt64MiB` or
  `ge64MiB`.
- `startedAgoSeconds` is how long ago the tests container started, by the
  kubelet's start time and the verifier's clock, or `unknown`. A value
  larger than the runs can explain (or negative) points at clock skew
  between the node and the verifier: a node clock behind shortens the cap
  and, at 225 seconds or more, stops every import as `import-window`.
  In a healthy sequence the values grow by about one import plus 12 seconds
  per run (for example 2, 44 and 91 for 30-second imports); the third run's
  `boundSeconds` shows how much of its window the earlier imports left.
- `elapsedSeconds` equal to `boundSeconds` with `outcome=import-transfer-timeout`
  means the transfer stalled or ran slower than about 1 MiB/s; a smaller
  `elapsedSeconds` with another outcome names a different fault.

An `observe-container` or `observe-service` stop (also around the import, for
example `candidate-import-before-observe-container`) adds the refused
container's role and condition after the stage, as `<role>:<condition>`.
So does an `observe-phase` stop for a failed pod. With `restartPolicy: Never`,
a tests or install-runner container that fails also fails the pod in the same
status update. The stop then names that container's own termination (the
tests container first), for example:

```text
verification reconciliation stopped safely: tests-observe-phase tests:oom-killed
```

An `observe-phase` stop has no detail when neither container terminated
nonzero on its own container ID, and for any phase other than `Failed`.

| Role | Container |
|---|---|
| `install-runner` | The init container that copies the runner |
| `transfer` | The import sidecar |
| `tests` | The tests container |
| `service` | Any `verification.services` sidecar (never its manifest name) |
| `unknown` | A status whose name the pod template lacks (never the reported name) |

| Condition | Meaning |
|---|---|
| `restarted-oom-killed` | The container restarted; its previous termination, recorded with an earlier instance's container ID, was an OOM kill |
| `restarted-signal` | The container restarted; that previous termination was a signal (exit code 129 to 192) |
| `restarted` | The container restarted or has a previous termination for any other reason, or one without an earlier instance's container ID |
| `image-mismatch` | Its image ID does not match the pinned image |
| `oom-killed` | It terminated with the runtime reason `OOMKilled` |
| `signal` | It terminated with an exit code from 129 to 192 (128 plus a signal number, for example 137 or 143) |
| `exit-nonzero` | It terminated with another nonzero exit code |
| `unexpected-state` | Any other refused state: a duplicate or unknown status, a container the runtime could not start (a waiting error such as an image pull, or a termination with reason `StartError` or `ContainerCannotRun`), a container running when it may not, or a terminated state that does not belong to the container, because its container ID differs (for `observe-service`, a clean exit before the tests ended) |

Both values are fixed constants: the pod's container names, reasons and
messages never reach the log. The one exception is a termination message
that is exactly an enumerated runner code (see
[the runner's own failure](#the-runners-own-failure)). The detail appears
only in the log line. The `ai_sdlc_stops_total` metric keeps the stage
alone. The flow console still shows the stop as `uncertain`, because the verification stop record
(`verification_stops`) carries only the decision, not the stage. A failed
cleanup after such a stop keeps the detail, for example
`cleanup-after-tests-observe-phase tests:oom-killed`.

A manifest with `verification.dependencies` adds two stops before any pod is
created: `dependencies-key` (the base tree's dependency key could not be
computed) and `dependencies-unavailable` (the verifier namespace has no
sealed, bound cache claim `deps-<key>` for the base revision). Fill and seal
the cache for that revision; see [the dependency cache](dependency-cache.md).
After the runs, `candidate-dependencies-unavailable` (issue #1082) means the
candidate's runs failed only because the offline cache and its overlay lack
an artifact that the candidate's dependency version update needs. The
diagnostic lines that follow name it. The stop is not a refusal and is not
repaired; complete the overlay, then retry
([runbook](verification-repair.md#retry-or-close-after-an-infrastructure-stop)). See the
[missing-dependency rule](../architecture/generic-inner-loop.md#missing-dependency-rule-decidev6-issue-1082).
`verification-timeout` and `verification-out-of-memory` (issue #1303) mean
the runner observed a run being killed: by its own `timeoutSeconds`
deadline (the result line's `timedOut`), or by the out-of-memory killer
(the result line's `outOfMemory`: the tests container's cgroup `oom_kill`
counter grew across the failed run). The line names the first killed run,
for example `verification-timeout run=cross repetition=1` or
`verification-out-of-memory run=candidate repetition=2`, and the diagnostic
lines of the failed baseline and candidate runs follow (the cross run keeps
no output excerpt, only its failed test digests), showing where the run was
when it was killed. The exit code alone
is not the observation: a repository command that exits 124 or 137 by
itself stays `refused-candidate-failed`, and a sandbox without a readable
`memory.events` observes no out-of-memory kill. The stop is not a refusal
and is not repaired; raise `timeoutSeconds` or `verification.memory`, or
retry once the cluster's load eases. An out-of-memory kill can also be the
candidate's own memory leak: when the baseline run passed within the same
limit, check the change before raising it
([killed runs](verification-repair.md#a-killed-run-is-an-infrastructure-stop)).
A container the runtime itself OOM-killed (the runner too) is the
different `tests-observe-container tests:oom-killed` stop above.
`verification-window` (issue #1852) means the runs were still going when
the signed verification command's window was about to end: the verifier
stops them 60 seconds before the command's expiry, so the stop record
names the cause while the request is still live. It is not the manifest's
run budget, which is `runs-deadline`. Since #1852 the orchestrator adds the
verification budget, the candidate run pod's deadline (600 s of pulls,
import wait and margin, plus the longest service readiness, `repeat` x
`timeoutSeconds` and the analysis, at most 1,800 s), to the execution
command's window, which is capped at 55 minutes. The verification command
gets what is left of that window at the hand-off, at most 30 minutes. The
runs start after the source fetch, the dependency cache and overlay, and the
pod creates, so only `repeat` x `timeoutSeconds` <= 1,140 s minus that
preparation is guaranteed. 600 x 2 fits only when the image pulls and the
import wait are fast
([budget](project-manifest-installation.md)). The stop therefore means the
runs, with their pulls, needed more than the remaining window: a large
budget (600 x 2 with slow pulls, or 600 x 3), a slow preparation, or a
generation and hand-off that used more of the execution window than the
budget assumes. The window is checked between the runs' steps and bounds
every evidence wait in them. A status read or an import that is already in
flight when the window ends can still outlive the margin; it then stops
under its own stage, as a plain uncertain stop. Lower `timeoutSeconds` or `repeat`, or retry. The stop is not
a refusal and is not repaired. Before #1852 the same stop read
`runs-context`, which still names a verifier shutdown during the runs.
`already-satisfied` (issue #1100) means the candidate changed only test
files and its new tests already pass on the base code: the requested
behaviour appears to exist already. No diagnostic lines follow (every run
passed), and the stop is not repaired. Since issue #1337 it is logged only
after the independent reviewer's explicit confirmation (issue #1102, only
with verification repair enabled): `already-satisfied review=confirmed
evidence=new-tests`. Any other answer, or no reviewer, is logged as
`refused-no-failing-test review=<disagreed|uncertain|not-asked>
evidence=<new-tests|modified-files>`: with `new-tests` it is not repaired,
with `modified-files` (assertions added to an existing test file) it keeps
its repair, exactly as before `decide/v12`. See the
[already-satisfied rule](../architecture/generic-inner-loop.md#already-satisfied-rule-decidev7-issue-1100).

### The runner's own failure

The runner in the tests container records the test command's exit code as a
result and exits 0. It exits 1 only when it fails itself, and the
install-runner init container exits 1 when it cannot copy the runner. The
runner prints the reason to stderr, which is lost with the pod. It therefore
also writes one enumerated code, and nothing else, to the container's
termination message file (`terminationMessagePath: /dev/termination-log`,
`terminationMessagePolicy: File`, both stated in the pod template; never
`FallbackToLogsOnError`). The verifier appends that code to an
`exit-nonzero` condition of the tests or install-runner container, for
example:

```text
verification reconciliation stopped safely: tests-observe-container tests:exit-nonzero:services-not-ready
```

| Container | Code | The runner failed because |
|---|---|---|
| both | `usage` | Its arguments are not the compiled ones |
| `tests` | `settings` | The verification settings are missing, too large or outside the reviewed rules |
| `tests` | `pod-identity` | The pod UID file is missing or too large |
| `tests` | `tree-not-ready` | The transfer sidecar's ready marker for this pod and tree did not appear within the ready wait |
| `tests` | `tree-mismatch` | The imported tree does not match the source and tree digest |
| `tests` | `services-not-ready` | A `verification.services` sidecar did not accept a loopback connection within its ready wait |
| `tests` | `isolation` | The runner could not make itself non-dumpable |
| `tests` | `run-copy` | A copy of the tree for a repeated run could not be written |
| `tests` | `run-error` | A test run failed in the runner itself for a reason without a finer code below, not as a test result |
| `tests` | `analysis-copy` | The tree copy for `verification.analysis` could not be written |
| `tests` | `analysis-error` | An analysis command failed in the runner itself for a reason without a finer code below |
| `tests` | `result-write` | The result lines could not be written |
| `tests` | `setup` | The runner's own setup was invalid (no command, a relative workspace or scratch directory, or analysis without commands) |
| `tests` | `working-dir` | `verification.workingDir` is not a clean path, is missing, or crosses a symbolic link |
| `tests` | `leftover-process` | A process the repository started survived the reap after the command, so the result is untrusted |
| `tests` | `report-path` | The `junitPath` is not a clean path, or a component of it, or the report itself, is a symbolic link |
| `tests` | `report-unreadable` | The workspace or the report could not be opened or read |
| `tests` | `report-not-regular` | The report is not a regular file (a directory, FIFO or device) |
| `tests` | `report-too-large` | The report is larger than 64 MiB |
| `tests` | `report-parse` | The report is not well-formed JUnit XML (strict parsing, no custom entities, a `testsuites` or `testsuite` root) |
| `tests` | `report-too-many-tests` | The report has more than 8192 test cases (`MaxTests`), duplicates counted |
| `tests` | `report-name-too-long` | A suite, class or case name is longer than 1024 bytes |
| `tests` | `report-name-illegal` | A suite, class or case name contains a character XML 1.0 does not allow (see below) |
| `tests` | `report-too-deep` | Suites are nested more than 16 levels deep, or elements more than 256 |
| `tests` | `report-tag-too-large` | One tag holds more than 1 MiB outside its attribute quotes (too many attributes or namespaces), or the open elements declare more than 1024 namespaces together |
| `install-runner` | `install-source` | The runner binary could not be opened |
| `install-runner` | `install-destination` | The runner destination could not be created (it exists or the volume is unwritable) |
| `install-runner` | `install-copy` | Copying the runner failed or exceeded its size bound |

Without a valid code the condition stays `exit-nonzero`, for example when
the container was killed before writing one, or an older runner image ran.

**Illegal characters in a report.** Go's strict XML decoder refuses
characters XML 1.0 does not allow. Surefire writes the ANSI escape of
captured test output as `&#27;`, so a report with colored output in
`<system-out>` or a failure message used to stop the run with
`report-parse`. As it reads the report, the runner replaces each such
character with U+FFFD:

- raw C0 control characters other than tab, LF and CR;
- U+FFFE, U+FFFF and invalid UTF-8, including encoded lone surrogates;
- numeric character references to any of them, decimal or hex (`&#27;`,
  `&#x1b;`).

Every other byte is kept, so a report without such characters parses exactly
as before. The verdict reads only suite, class and case names and statuses.
A replaced character in a name could make two different names equal (`a`
followed by ESC, and `a` followed by U+FFFD). So when anything was replaced,
a name that contains U+FFFD refuses the report with `report-name-illegal`.
This also applies when that U+FFFD was already in the original report: names
are never compared after a replacement. Names keep their 1024-byte bound.

**Large reports.** Surefire writes each failure's message, stack trace and
captured logs into the report. So a run whose tests fail verbosely (for
example, a whole HTML page under assertion and Quarkus logs in
`<system-out>`) can produce a report of several MiB.

The runner decodes the report as a stream. It keeps only suite, class and
case names, statuses and one digest per open suite. It discards, as it reads
them, the text of `<system-out>`, `<system-err>`, failure and error bodies,
`<properties>` and every other element. The XML decoder still holds one
token at a time (one text run, or one tag with its attributes). Memory
therefore grows with the largest single token, not with the whole report,
except that a tag's attribute count is bounded separately (below). A numeric
reference with very many digits is consumed digit by digit.

The report may be up to 64 MiB (`MaxReportStreamBytes`). The runner checks
the size on the opened file and again on the bytes it reads, and refuses a
larger report with `report-too-large`. Elements may nest at most 256 levels
deep (`MaxElementDepth`), including inside ignored elements. Deeper nesting
stops the parse with `report-too-deep`, so the decoder's stack stays bounded.
And one tag may hold at most 1 MiB outside its attribute quotes
(`MaxTagBytes`), refusing with `report-tag-too-large`: the decoder allocates
per attribute, so without that bound a single tag of very many attributes or
`xmlns` declarations could allocate several times the report bound. The
bound does not count attribute values, which an honest report may legitimately
carry large, and it does not apply inside comments, CDATA sections or
processing instructions, where the decoder builds no attributes either.
The decoder also keeps every namespace declaration until its element
closes, so the open elements may declare at most 1024 namespaces together
(`MaxOpenNamespaces`); more stops the parse at once with
`report-tag-too-large`. Declarations of elements that already closed do not
count.

Replacing an illegal character during the read gives the same result as
replacing it in the whole report, even when a reference such as `&#27;` is
split between two reads. So every report that the former 4 MiB,
whole-document parser accepted yields the same tests and statuses, unless its
elements nest past that depth.

When a report has several faults, the reason names one of them:

1. `report-unreadable` or `report-too-large`;
2. `report-parse`, unless elements nested past the depth bound first;
3. `report-name-illegal`, for a name with U+FFFD seen before any other bound
   was exceeded;
4. the first other bound exceeded, in document order.

Names after the first exceeded bound are not checked.

**Trust model.** Repository code runs with the same uid in the tests
container and can write the termination message file too. The runner
replaces the file's content with its code when it fails, but repository code
can still write the file when the runner fails without writing, or forge a
code. The verifier accepts the message only when it is exactly one of that
container's codes: no surrounding space or newline, no other container's
code, nothing longer. Anything else is dropped, never echoed or truncated.
The code only refines this log line: it never changes the stop, its stage,
the `ai_sdlc_stops_total` metric, a refusal or a verdict. A forged code can
at most mislead the diagnosis of a run that already stopped.

### Why a refused run failed

A refusal such as `refused-baseline-failing` or `refused-candidate-failed`
names the rule, not the build error, and the test pods are deleted when the
verification ends. For each baseline or candidate run that exited non-zero,
the verifier therefore logs one more line after the stop:

```text
verification diagnostic (operator only, untrusted repository output): run=baseline repetition=1 exitCode=1 output="[ERROR] Non-resolvable import POM: ...\n...\n[INFO] BUILD FAILURE"
```

`output` is an excerpt of the test command's stdout and stderr: the first
`[ERROR]` lines (at most 12), then `...`, then the last lines (at most 24),
together at most 4 KiB. It is Go-quoted, so it stays on one line.

`failed` is set only for the cross run (issue #1321): the sorted digests
of the tests its report shows failed — digests, never names — so an
operator can confirm a `no-failing-test` refusal, which tests failed on
the base code with the candidate's test files and the summary discarded
as baseline or cross noise
([baseline noise rule](../architecture/generic-inner-loop.md#baseline-noise-rule-decidev10-issue-1317)).

**Which runs.** Only the runs whose failure refuses the candidate get an
excerpt: the baseline and the candidate (the runs that also execute any
`verification.analysis`). Their pods pass the runner the `diagnose`
argument. The cross run (the candidate's tests on the base code) is
expected to fail on almost every verification and runs candidate-written
tests, so it never keeps its output; its failed test digests are logged
instead, as above. Its result line stays exactly as before,
and `CrossResultSHA256` stays deterministic. Analysis commands' own output
is still discarded.

**Untrusted text.** The excerpt is written by repository code, the candidate's
included:

- The runner removes terminal escape sequences and keeps only printable
  ASCII. It then redacts:
  - the values of the manifest's `env` variables whose name has a `PASS`,
    `PASSWORD`, `PASSWD`, `PWD`, `SECRET`, `TOKEN`, `CREDENTIAL`, `KEY` or
    `APIKEY` segment (`DB_PASSWORD`, `SIGNING_KEY`), or ends in one of the
    long words (`PGPASSWORD`, `CLIENTSECRET`, `SIGNINGKEY`). `KEYSTORE_TYPE`
    and `MONKEY` do not match. Booleans and numbers of three digits or fewer
    are skipped. Values are matched after the filtering, so values split by
    control bytes are caught. Values shorter than four bytes are not
    redacted, because they would match common words, so such a value printed
    on its own can appear in an excerpt;
  - credential-shaped values: the secret-scan vendor rules; assignments
    (`PASSWORD=...`, `password: ...`, `password:x`,
    `quarkus.datasource.password:x`, `dbPassword:"x"`, `"token": "..."`,
    `{"password":"..."}`, but not a test
    location such as `TokenServiceTest.shouldRefresh:42`, and not a value
    that is only a boolean or a number of three digits or fewer, such as
    `token.enabled=true`; `password=12345678` and
    `password=123 maple river` go whole); XML elements named `<password>`,
    `<token>`, `<secret>` and similar, also as the last part of a dotted or
    dashed name (`<db.password>`, not `<tokenizer>`); the options
    `--password`, `--token` and `--secret`, also `--db-password`;
    authorization schemes (`Bearer ...`); URL user information (up to the
    last `@`, but not a path with an `@` after the host); and long encoded
    runs.

  A line cut at the 1 KiB capture bound loses its partial last word and any
  trailing start of such an `env` value. Each line is cut to 240 characters.
  The verifier sanitizes the excerpt again before it logs it.
- **Where it goes.** The excerpt is part of the baseline or candidate result
  line. That line is the tests container's output, so it is also in that
  container's log, kept by the kubelet on the node and readable through
  `pods/log` in `ai-sdlc-verifiers` until the pod is deleted (and in the
  node's log files until they rotate). For a passing verification, the proof's
  `BaselineResultSHA256` is a digest of the baseline line, so it covers the
  excerpt's bytes when the baseline failed. The proof never holds the text.
  Beyond that, the excerpt is only in the verifier's log line above. It is
  never stored in the database, never in the decision summary, never counted
  in a metric, and never passed to a model or the independent reviewer.
  Feeding failures back to generation is a separate design
  ([#837](https://github.com/os-santiago/ai-sdlc/issues/837)), and it would
  need its own trust review. Its first slice records only names and
  locations, never this excerpt: see
  [verification failure summaries](verification-failure-summary.md).
- The verifier's line never contains `stopped safely` (the phrase is
  rewritten inside the excerpt in any case or spacing), so tools that collect
  stop lines, such as the evaluation battery, do not copy repository output
  into their reports.
- Redaction is heuristic. It removes the common credential shapes and the
  manifest's secret-named values, but it cannot recognise every secret: a
  credential printed without a recognisable name or shape can remain. Review
  an excerpt before pasting it into a model prompt, an issue or a report.

**Upgrade order.** The verifier renders the `diagnose` argument, and the
runner in the `model-mailbox` image adds the field the verifier parses
strictly. Upgrade the mailbox image together with, or before, the verifier:

| Mailbox (runner) | Verifier | Result |
|---|---|---|
| new | old | Compatible: the old verifier passes no `diagnose`, so no run emits an excerpt |
| old | new | Every verification fails: the old runner refuses the unknown `diagnose` argument in the baseline and candidate pods |

(Without the argument, a new runner on every run would have broken every
verification with an old verifier, because the cross run fails on nearly
every passing verification and its line would carry the new field.)

Read the excerpt with `kubectl logs deploy/ai-sdlc-verifier -c verifier`.

In battery 24 a verification stopped at plain `candidate` 3 s after the
verifier's readiness probe timed out, while its pods were transferring source.
That image named the last run for a claim renewal, deadline or context stop
too, so plain `candidate` covers those as well as any candidate observation or
import step; it cannot be attributed further. It was not caused by the
RuntimeClass check: no in-flight path reads the class (see
[transient reads](../security/offline-executor-runtime.md#transient-reads-reasons-and-the-readiness-grace)).
Two causes remain possible and are not established: a short stall of the
verifier's dependencies (the API server or PostgreSQL), or the
created-but-not-started state above, which the repository-tests observation
also refused (`observe-container`) and now accepts.
