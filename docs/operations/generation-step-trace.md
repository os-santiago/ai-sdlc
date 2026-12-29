# Generation step trace

A generation can spend its whole step budget without a change that
verification accepts. For example, it can end with `generationEnded=step-budget`,
no CI tool run and no test change, and be refused with `no-test-change`. The
model calls show only counts and tokens, so that alone does not show what the
generator did with its steps. The step trace records, for each tool step, only
enumerated facts (issue #974):

- the tool class;
- the outcome class;
- the input and output sizes, in buckets;
- whether the step changed the workspace.

It never records a path, an argument, a tool result, file content or model
text.

## Source

SCC writes a JSONL audit log to `run/audit.jsonl` in the executor workspace
(`--audit-log`). The trace reads only these fields of it:

- a `tool_call` event's tool name and argument byte count (SCC logs a digest
  of the arguments, never the arguments);
- a `tool_result` event's tool name, success and result byte count.

The log itself is not content-free and is not safe to share: a failed
result's `error` text can name a path or quote part of the arguments, and
other events carry model names and digests. The trace drops every such field;
only the trace leaves the Pod.

After the original worker exits and the candidate is exported, the controller
runs the fixed helper `/workspace-transfer trace` in the executor Pod. The
helper:

- opens only `run/audit.jsonl`, never through a symlink, FIFO or device;
- reads at most 4 MiB of it and skips any event longer than 64 KiB;
- writes only the encoded trace.

The controller accepts only output that matches the grammar below.

The trace is best effort and is evaluation data only:

- **Not required.** A trace that cannot be read (for example from an older
  transfer image, or with a missing log) leaves the candidate without one and
  changes nothing else.
- **Bounded in time.** It is read only while the lifecycle claim and the
  command's lifetime, whichever ends first, still leave the capture its own
  20 s bound, so it never uses up the capture margin.
- **Never used for decisions.** Verification, review, publication and merge
  never read it, and it grants nothing.
- **Untrusted.** The generator controls the sandbox that holds the log, so a
  forged log can only produce wrong counts within the closed vocabulary.

## Steps

Each `tool_result` is one step, in the order SCC recorded them. This includes
a call SCC refused before running it (malformed arguments, a read-only phase).
The step's input size comes from the matching earlier `tool_call` of the same
iteration and tool, first in first out. A refused call has no `tool_call`, so
its input bucket is 0.

| Class | Tools |
|---|---|
| `r` read | `read_file` |
| `l` list | `list_dir` |
| `s` search | `search_text` |
| `q` query | `code_query` |
| `e` edit | `edit_file`, `write_file` |
| `b` build_test | a generator CI tool, `mcp__ai-sdlc__<tool>` (for example `build_test`) |
| `h` shell | `run_shell` |
| `o` other | any other tool (`git`, memory, web, other MCP tools) |

- **Outcome:** `k` (ok) or `f` (error).
- **Size buckets:** 0 (none), 1 (below 1 KiB), 2 (below 16 KiB), 3 (below
  256 KiB) and 4 (larger). A failed step's output bucket is 0.
- **Workspace change:** a step changed the workspace when it is a successful
  edit or write.
- **Test files:** SCC's audit log names no path, so the trace cannot tell
  whether a single step changed a test file. Instead, the record keeps the
  number of test files the captured candidate changes. These are counted by
  the test globs of the project manifest that the authorizing policy binds,
  and are unknown (`-`) without a bound manifest. The paths are matched, never
  kept.

A trace keeps the first 64 steps (the largest generation step budget, the
64-call model cap of [#1003](https://github.com/os-santiago/ai-sdlc/issues/1003); 48 before)
and counts every step up to 9999. A generation can overshoot its step
budget by one batch of tool calls.

## Encodings

| Form | Grammar | Where |
|---|---|---|
| Helper output | `<steps>:<per-step>` | the `trace` helper's stdout |
| No-change helper output | `<steps>:<per-step>;<refused>` | the `no-change-trace` helper's stdout, read only for a `generation-no-change` stop (#1331): the same trace plus the count of traced writes SCC refused by its policy ([no-change diagnostic](executor-failure-diagnostics.md#no-change-diagnostic)); never stored as a trace |
| Exploration helper output | `<steps>:<per-step>~<repeatReads>~<guardStop>` | the `exploration-trace` helper's stdout, read only for an unchanged exit-25 stop with an exploration-only trace or any unchanged exit-23 stop (#1845, below): the same trace, the count of repeated identical reads, and `1` when SCC logged its exploration guard stop (else `0`); never stored |
| Stored record | `<steps>:<testFiles>:<per-step>` | `execution_candidates.generation_trace` (migration 0056, widened by 0060), at most 264 bytes |
| Counts | `n<steps>.r<n>.l<n>.s<n>.q<n>.e<n>t<testFiles>.b<n>.h<n>.o<n>.x<errors>` | flow event attribute `trace`, worker log line |

Each step in `<per-step>` is four characters: the class, the outcome, the
input bucket and the output bucket. For example, `rk12` is a successful
read with small arguments and a result below 16 KiB, and `ef10` is a failed
edit. The database checks the stored grammar (migration 0060 raised the step
repetition from 48 to 64):

```text
^(0|[1-9][0-9]{0,3}):(-|0|[1-9][0-9]?):([rlsqebho][kf][0-4][0-4]){0,64}$
```

The column is written once, in the capture insert. It is `NULL` for a
candidate without a trace, including every candidate captured before this
release.

## Where it shows

- **Worker log.** A captured candidate logs
  `candidate reconciliation: candidate-captured generationEnded=step-budget trace=n35.r22.l0.s6.q0.e5t0.b0.h0.o2.x2`.
  A time-budget candidate logs `generationEnded=time-budget` the same way, and
  a livelock candidate (SCC's exit 23) `generationEnded=livelock`, and a
  candidate exported after a failed model call (exit 27)
  `generationEnded=model-failure`. A clean generation whose last edit no
  passing `build_test` run covered (exit 28,
  [build check](verification-repair.md#build-before-finishing-build-check))
  logs `generationEnded=unbuilt-final-edit`; its trace includes the steps of
  any continuation the build check or the
  [scope check](verification-repair.md#scope-check-before-handoff) started
  (SCC appends to one audit log). The scope check adds no trace field.
  A step-budget or livelock run that left no change, and so was not captured, adds
  `trace=...` to its `stopped safely: worker-exit` line. When the run spent
  its budget reading, the line also says `noProgress=exploration-budget
  rereads=<n>` (see [Exploration budget](#exploration-budget) for when). A generation
  whose capture was refused also adds `trace=...`, for example
  `stopped safely: repair-no-change ... trace=n11.r4.l0.s1.q0.e4t-.b2.h0.o0.x0`
  ([capture stops](executor-failure-diagnostics.md#candidate-capture-stops)),
  including a time-budget run that left no change (`capture-no-change`),
  with `t-` because the refused delta's test files are not counted. Neither
  trace is stored: there is no candidate to keep it with. An initial
  generation that exited 10 (`generation-no-change`) reads the trace through
  the `no-change-trace` helper instead and logs and stores only its
  [no-change diagnostic](executor-failure-diagnostics.md#no-change-diagnostic)
  counts (`noChangeCounts=...`), never the trace itself.
- **Flow console.** The `execution/candidate` event carries the counts as
  attribute `trace` (flow-event v3). In `/api/factory`, the `generating`
  milestone carries `trace`: the summary line of the lineage head's newest
  captured candidate, for example
  `35 steps: 22 read, 6 search, 5 edit (0 test files), 0 build_test, 2 errors`.
  The line always shows read, search, edit and build_test. It shows list,
  query, shell and other only when they are nonzero. A trace cut at 64 steps
  adds `(first 64 traced)`. The per-flow stepper and the progress bar's
  tooltip show the line.

## Exploration budget

A generation can spend its whole step budget reading
([#1845](https://github.com/os-santiago/ai-sdlc/issues/1845)). A run that
left no change is named `exploration-budget` in two cases:

- **Step budget (exit 25)** with an **exploration-only** trace: every step
  traced (64 at most), no edit or write step at all, not even a failed one, at
  least 12 read-class steps (read, list, search, query), and read-class steps
  at least half of the steps.
- **SCC exit 23** whose audit log holds SCC's exploration guard stop event
  (`{"type":"guard","guard":"exploration","action":"stop"}`, from
  os-santiago/sc-agent-cli#661, opt-in with `SC_EXPLORATION_TURNS`). Exit 23 is
  also SCC's tool livelock (consecutive responses without tool calls). A
  livelock never logs that event and is **never** named, however read-heavy its
  trace. Neither is an exit 23 whose exploration form cannot be read.

The worker log line keeps the `worker-exit` stage, so the metric label and
every decision are unchanged, and adds the name and the count:

```text
candidate reconciliation stopped safely: worker-exit ... workerExitCode=25 ... trace=n60.r43.l2.s5.q0.e0t0.b0.h10.o0.x0 noProgress=exploration-budget rereads=17
```

- **`rereads`** is the number of successful `read_file` steps whose call had
  the same arguments (the same path and range) as an earlier successful
  `read_file` call. SCC's audit log names no path. Its `tool_call` carries a
  12-hex SHA-256 prefix of the arguments (`args_digest.sha256`), and the trace
  compares only that prefix inside the pod; neither a digest nor a path leaves
  the pod. A high count against `r` says the model read the same files again,
  for example after SCC's context compaction cut their earlier results.
- The count and the guard flag are read through the `exploration-trace`
  helper only for such a stop, within the trace's own reserve. If it cannot be read, for example from
  a helper of an earlier release during a rolling upgrade, an exit 25 line
  keeps `noProgress=exploration-budget` without `rereads`; an exit 23 line
  carries no `noProgress` field, because only the helper can confirm the
  guard's stop event.
- SCC releases with the exploration guard (os-santiago/sc-agent-cli#661), when
  `SC_EXPLORATION_TURNS` is set, stop such a run early. They steer it once and
  then exit 23 with `[SC_EXPLORATION_BUDGET]` (see the operator-only stderr
  line) instead of running out the step budget. The launcher passes 23 through
  unchanged.
- SCC's audit log carries no tool call id, so a result is paired with its call
  by iteration and tool name, first in first out: the finest key available.

The name is a deterministic reading of counts, for the operator only. Like
the trace, it comes from a log written inside the sandbox: a forged log can
change only the counts and the name on this line.

## Upgrade

Migration 0056 adds only the nullable column. It adds no table, role or
grant: the worker's existing insert covers the column, and role provisioning
grants the console's observer the column. The configuration upgrade fence
admits a source without 0056 (`store.GenerationTraceMigrations`). The trace
needs the worker and transfer images of the same release. Until the transfer
image has the `trace` helper, candidates are captured without a trace.

Migration 0060 ([#1003](https://github.com/os-santiago/ai-sdlc/issues/1003))
widens the column's check from 48 to 64 steps together with the model call
cap. It only relaxes the check and keeps every row, so a configuration upgrade
applies it (`store.RelaxationMigrations`). New traces keep up to 64 steps.
Records stored before it, and traces from a previous transfer helper during a
rolling upgrade, keep only the first 48 steps of a longer run. Readers still
accept exactly that cut (`steptrace.LegacyMaxSteps`), so the console and the
worker log keep showing them, with `(first 48 traced)`.
