# Engine telemetry (SCC run summary)

Issue #1670 (epic #1658) makes ai-sdlc consume the run telemetry summary v2
that SCC, the coding engine in the executor pod, writes when it exits
(sc-agent-cli #643). Each execution attempt then has a bounded record of what
the engine says it did: steps, model calls, tool outcomes per registered tool
(every MCP tool folded as `_mcp`), tokens, the engine's own budget kind, and
the split between waiting for the model provider and the engine's own time.

Every figure is an **unauthenticated self-report**. Code running as the same
user in the sandbox can replace the line SCC writes, for example through
`/proc`. The record is evaluation data only. No stop, retry, capture,
verification, review, publication, merge or budget decision reads it. The
launcher's own inference from the worker's exit code stays authoritative.

## Contract

- **Hand-over.** For a current-profile generation, the launcher (the PID 1
  executor) opens a pipe for each SCC run. It passes the write end as
  descriptor 4, write-only, next to the sealed configuration on descriptor 3,
  and appends `--telemetry-fd 4`. It closes its own copy of the write end as
  soon as SCC has started, so SCC and its descendants hold the only writers.
  SCC refuses a descriptor that equals its configuration descriptor or that
  is a pipe read end.
- **Read.** The launcher reads the pipe concurrently while SCC runs. It
  keeps the first 32,769 bytes and drains and discards the rest, so a writer
  never blocks on a full pipe. After SCC exits, the collection waits at most
  2 seconds for end of file, then stops reading and closes its end. That
  wait runs in the background: the launcher decides the generation's exit
  code, its budget classification and every continuation on its own clocks
  first, and collects the runs' self-reports only after that decision. A run
  cut by the launcher's own context is killed with its process group, as
  before.
- **Judgement per run** (`runtime/k8s/internal/enginetelemetry`). Exactly one
  newline-terminated line of at most 32,768 bytes is accepted, and only when
  it is valid against the pinned schema
  (`enginetelemetry/testdata/run-telemetry.v2.schema.json`, copied verbatim
  from the pinned sc-agent-cli). The decoder also refuses duplicate members
  and non-integer numbers.
  - The reported `exitCode` must equal the exit status the launcher waited
    for. A signal death never matches.
  - The reported `totalMs`, `runMs` and `modelWaitMs` may not exceed the
    launcher's own elapsed time plus 1 second.
  - The counts must be consistent, as the engine writes them
    (sc-agent-cli `src/utils/telemetry.ts`): `tools.calls` equals `ok` +
    `error` + `refused` (added with the same saturation at 2^53-1), and
    `failedSteps` is at most `stepCount`. Otherwise the run is `tampered`
    with reason `invalid`.
  - Each run is recorded with one status, and `reason` says why:
    - `valid`;
    - `tampered`: `held-open`, `oversize`, `partial`, `multiple`, `invalid`,
      `exit-mismatch` or `timing-mismatch`;
    - `unavailable`: `no-line`, `read-error` or `not-started`.
- **Record.** A generation can run SCC more than once (scope-check and
  build-check continuations). The launcher keeps the first eight runs and
  counts the rest. It writes the record
  (`ai-sdlc.engine-telemetry/v1`) to `run/engine-telemetry.json` in the
  worker's state directory, next to the SCC termination record. The write
  never fails a generation.
- **Export.** After the worker terminated, the controller reads the record
  through the fixed transfer helper command
  (`/workspace-transfer engine-telemetry`, at most 10 seconds and
  `MaxRecordBytes`). It validates the record again, including every summary
  and each run's consistency. A record that is absent or refused is stored
  as `unavailable`/`no-record`.
- **Attempts stopped before an export (#1702).** Every attempt whose worker
  started gets a row, also when the controller stops it before the export:
  - when the controller observed the worker's exit (for example a worker
    that exits with another code after a model-failure stop), it reads the
    record as above;
  - when it stopped the attempt before it observed the worker's exit (for
    example a tool call it could not publish, `execution-tool-publish`, or a
    stop request the worker did not answer), it stores an `unavailable` row
    with the reason `stopped-before-exit`: no record, no runs and no counts.

  The fallback runs before the claim is released and the pod deleted, needs
  the same 2-second room as any engine row, and changes nothing the run
  returns.

## Data model

Migration `0094_execution_engine_metrics.sql` creates
`execution_engine_metrics`, with one row per attempt whose worker exit the
controller observed. Migration `0095_engine_metrics_stopped_before_exit.sql`
(a relaxation of the reason and consistency checks) adds the row of an
attempt stopped before its worker exited:

- **When it is written.** The row is written once, under the attempt's live
  claim, before the candidate capture (lifecycle phase `start-ready` or
  `export-ready`, the observed pod). This is on both the captured path and the
  stop path, for example a no-change exit.
- **Status.**
  - `valid`: every run was valid.
  - `partial`: some runs were valid, and the others were unavailable or
    dropped beyond the eighth.
  - `tampered`: at least one run was tampered. Any valid runs are still
    counted.
  - `unavailable`: there was no record, or no run was valid and none was
    tampered.
  - `reason` comes from the run that set the status: the first tampered
    run's reason for `tampered`, otherwise the first unavailable run's. It is
    `runs-dropped` when every kept run was valid but some were dropped,
    `no-record` when there was no record, and `stopped-before-exit` for an
    attempt stopped before its worker exited. A `stopped-before-exit` row has
    no record, zero runs, `launcher_budget` `none`, agreement `unknown`, and
    a `worker_exit_code` of 0 that carries no meaning; the table pins every
    other column to its empty value.
- **Totals over the valid runs only.** `iterations`, `model_calls`,
  `failed_model_calls`, `tool_calls`, `tool_ok`, `tool_errors`,
  `tool_refused`, `mcp_calls`, `refused_writes`, `prompt_tokens`,
  `completion_tokens`, `cached_tokens`, `model_wait_ms`, `run_ms`,
  `total_ms` and `files_written`. Additions saturate at 2^53-1.
  `max_request_bytes` is a maximum, not a total. The columns are NOT NULL,
  so an attempt without a valid run stores zeros there. Those zeros are not
  data: every reader shows the counts of such an attempt as unknown, never
  as zeros (#1702). Per-tool outcomes are kept
  in `tools`, by registered tool name, with `_mcp`, `_unknown` and `_other`.
  The attempt's merged names are bounded like one run's (51): `_mcp`,
  `_unknown` and `_other` are kept, other names in sorted order while room
  is left, and the rest are added to `_other`.
  Rewrite buckets are kept in `rewrites`.
- **Facts from the last run.** `exit_kind`, `budget_kind`, `no_change_cause`
  and `error_class` come only from the last run, and only when it is valid
  and no run was dropped. `engine_version` and `engine_revision` come from
  the latest valid run, both together, and are empty when that run reported
  none.
- **Budget.**
  - `launcher_budget` is the launcher's authoritative inference from the
    worker exit code: exit 25 is `steps`, exit 26 is `seconds`, anything
    else is `none`. A budget run whose final candidate the syntax gate
    refused keeps its budget: exit 31 is `steps` and exit 30 is `seconds`
    (issue #1865; before, such a run exited 29 and read `none`).
  - `budget_agreement` is `agree`, `disagree` or `unknown`. It only records
    whether the engine's `budget_kind` agreed with the launcher's inference.
    An engine exit 22 whose reported budget kind is `none` is `unknown`.
- **The record.** The validated record is kept in `record`, which the flow
  console cannot read, and `self_reported` is always true.

Row security is forced:

- The worker may insert a row for an attempt it holds, and may read rows.
- No role may update or delete a row.
- The flow console observer reads every column except `pod_uid` and
  `record`.
- No other component is granted anything.

Attempts before the migration have no row.

## Where it is shown

- **Flow console.** One `execution/engine` event per attempt (kind
  `progressed`), with these attributes:
  - `status` and `reason`;
  - `revision`, the engine commit's first 12 hex characters;
  - `engineExit`;
  - `engineBudget`, written as `<reported>.<launcher>.<agreement>`;
  - `engineCounts`, `engineUsage` and `engineTime`.

  Without a valid run (#1702), nothing was counted:
  - `engineUsage` and `engineTime` are omitted;
  - `engineCounts` is `u<runs>.v0`, with only the runs. A recorded event in
    the full form with `v0` is read the same way, its zeros ignored;
  - `generationEnded` names how the launcher itself ended the generation
    when it was not a clean exit (`step-budget`, `time-budget`, `livelock`,
    `model-failure` or `unbuilt-final-edit`), from the worker's exit code.
    An attempt with a valid run already uses all eight attributes and keeps
    the launcher's budget in `engineBudget`;
  - for `stopped-before-exit`, `engineBudget` and `engineCounts` are omitted
    too: there is no launcher inference and the runs are unknown. See [flow console](flow-console.md#event-contract-ai-sdlcflow-eventv3).
  The console reads these events only for the engine blocks below: every
  other factory, work and funnel figure (outcomes, incidents, stations,
  timings, windows) is derived without them.
- **`/api/factory`.**
  - Each flow carries `engine`: one block per attempt that carries a
    self-report, each marked `"selfReported": true`, with the launcher's
    budget beside the reported one. Without a valid run the counts other
    than `runs` and `validRuns` are `null`, `usage` and `time` are absent,
    and `launcherEnd` names the launcher's end; a `stopped-before-exit`
    block has no `counts` at all.
  - The document carries `engine` totals: attempts by status, budget
    agreement, model and tool calls including MCP, usage and time. These are
    also marked `"selfReported": true`. An attempt without telemetry (no
    valid run) is counted in `withoutTelemetry`, and by launcher end in
    `byLauncherEnd` (`stopped-before-exit` included), and is never added as
    zeros. A total that no attempt reported is `null`.
  - The eval report and the daily recount read `/api/factory`, so the totals
    reach their inputs. The eval report shows each row's per-attempt blocks
    and derives first-pass verification, tokens per delivered change,
    tool-call efficiency, no-change and budget-exhaustion rates by engine
    revision (#1671, see
    [the evaluation tools](../../tools/evaluation/README.md#joined-evaluation-report)).
    Per-tool outcomes and rewrite buckets are not in the event, so the report
    marks them unavailable. The factory view's
    [engine efficiency panel](flow-console.md#engine-efficiency-panel)
    (`engine.efficiency`, #1672) rates the same blocks per engine revision.
    Trend rules per engine revision are D4 (#1673).

## Limits

- **The trust boundary.** A self-report can be forged by same-uid code. The
  cross-checks catch an inconsistent forgery (a wrong exit code, an
  impossible time, a second line, a held pipe), not a consistent one.
- **Review generations.** Independent review runs are not covered yet.
- **Attempts without a row.** The row is written under the attempt's live
  claim. An attempt whose export fails has its claim stopped by the failed
  effect, so it gets no row. So does a model-stopped attempt with less than
  1 second of capture reserve left, or one whose claim lapses first.
- **Inherited descriptor.** SCC's tool and MCP children do not inherit the
  telemetry pipe. ai-sdlc passes `--telemetry-fd 4`, and at startup Node's
  libuv marks descriptors 0 to 15 close-on-exec unconditionally, so
  descriptor 4 was never inherited, even at the earlier pin. A higher number
  after a gap would have stayed inheritable. sc-agent-cli #653 (merged as
  `c095e136`) fixes that general case by closing the number once SCC holds
  its private close-on-exec copy, and the pin moved to it in #1693. The
  executor names real paths for `--summary-file` and `--audit-log` (in the
  worker's state directory), never `/dev/fd/4`, so closing the number takes
  nothing from them. Since sc-agent-cli #655 (pin `1f2367ab`) SCC refuses a
  `--summary-file`, `--output-file` or `--audit-log` path that names the
  telemetry descriptor, with a stderr note; the executor's real paths are
  not affected. A detached process that reopens the pipe through
  `/proc` still makes the run `tampered`/`held-open` (the trust boundary
  above).
- **Engine identity.** The engine's identity is its self-reported revision.
  An attested engine digest is E3 (#1662).

## Pin coupling

The scc pin (`ARG SCC_ENGINE_PIN` in `components/worker/Containerfile`,
`mirroredSCCPin` in the model mailbox tests, and `runtime/k8s/README.md`) must
include sc-agent-cli #643.

`TestValidatorMirrorsThePinnedSchema` fails when a pin bump changes the
schema until the validator and the copied schema follow it, and
`TestReadmeStatesThePinnedSCC` fails until the reviewed default in
`runtime/k8s/README.md` names the new revision. Each pin bump
re-checks the pin-coupled list of #1659/#1679 against the engine diff:

- mailbox tool-call parsing and its markup regex;
- the budget order and exit 22;
- the review view compression marker;
- MCP environment scrubbing;
- the `files_changed` count;
- the telemetry schema copy, byte-identical to sc-agent-cli's
  `schemas/run-telemetry.v2.schema.json` at the pin (compare the sha256);
- the telemetry consumer: descriptor 4 and `--telemetry-fd` in
  `runTelemetered`, and the summary checks and count invariants in
  `enginetelemetry` against sc-agent-cli `src/utils/telemetry.ts`.

`tools/scc_pin_bump.py` lists all of them in every pin-bump pull request.
