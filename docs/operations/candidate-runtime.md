# Candidate runtime

The opt-in `candidate` profile connects signed issue intake to isolated SCC
execution and durable, **unvalidated** candidate capture. It does not publish a
PR, merge, build a release or deploy Homedir. The default remains `maintenance`;
the existing Homedir example remains `shadow` until the candidate rollout is
validated against published images.

## Install

Use Linux amd64, the same kind/Podman prerequisites as the
[local installation](../installation.md), a working Codex authentication file,
and a reviewed image lock containing the candidate implementation. The installer
requires matching publication evidence for both worker and model-mailbox images.
A source checkout with an older image lock does not enable the new runtime.

```bash
./install.sh plan --config examples/homedir-candidate.local-install.json
./install.sh local --config examples/homedir-candidate.local-install.json \
  --github-auth gh-cli --codex-auth-file "$HOME/.codex/auth.json"
```

The installer configures gVisor, an offline executor namespace, least-privilege
controller RBAC, immutable image identities and bounded model budgets. It imports
credentials into owned Kubernetes Secrets; credentials never enter Helm values,
Git, candidate artifacts or executor Pods. Reapplying preserves the existing
identities and model Secret. To deliberately replace model authentication:

```bash
./install.sh local --config examples/homedir-candidate.local-install.json \
  --codex-auth-file "$HOME/.codex/auth.json" --refresh-model-credential
```

The Secret's public resource version changes the worker Pod template. A new Pod
receives a new model home; restarting only a container preserves CLI refreshes
within the current Pod. Credential rotation can interrupt an in-flight attempt;
that attempt is terminalized rather than replayed.

## Work and boundaries

Only eligible issues with the configured `ai-sdlc:shadow` trigger label enter the
runtime. The label name is retained for compatibility; the installation profile
controls whether accepted low-risk plans may execute. A new authority revision
causes intake to record current issue eligibility again. The orchestrator emits
an expiring signed command bound to repository, issue generation, admission,
source SHA and profile digest. The worker rechecks current observations and
policy before every effect. There is no public run/claim/advance endpoint.

The worker Pod contains a controller and a completion-only Codex gateway, using
the same reviewed worker image. Only the gateway mounts model authentication;
only the controller mounts database, component and Kubernetes credentials. The
separate gVisor executor Pod contains SCC and the model mailbox, with no network
access or service account token. The gateway cannot run workspace tools; SCC
executes its requested tools inside the offline executor.

The installation permits only `admit-issue`, `plan-admission` and `execute-work`
authority. It gives the worker narrow database columns and executor namespace
Pod/ConfigMap operations. No verifier, publisher, merge or deploy authority is
introduced by this profile. Candidate capture is never software acceptance.

## Failure recovery

Claims are nonrenewable and cannot be adopted by another process. On expiry or
a stopped controller, the reconciler closes model budgets without refund,
records uncertain provider outcomes, and fails work without a captured candidate.
It deletes only resource UIDs acknowledged in the durable lifecycle ledger.

Cleanup uses at most three bounded attempts. Pending cleanup blocks new claims,
including the cooldown between attempts. A lost create acknowledgement is
recorded as uncertain: the controller does not discover/adopt a resource by
name. Uncertain or exhausted cleanup keeps readiness false and requires operator
investigation. Pod active deadlines and namespace quotas bound abandoned
resources. Recovery does not replay a provider call or generated execution.

Returning to maintenance freezes authority and revokes execution database grants.
Finish recovery before downgrading if there are outstanding executor resources;
a maintenance installation does not have cleanup privileges.

## Validation and remaining gates

`tools/verify_candidate_runtime.py` runs `Runtime.PollOnce` with real Kubernetes,
SCC, PostgreSQL and a public pinned Homedir revision. Its issue authority and
model replies are synthetic. It checks candidate contents, no replay on a second
poll and removal of acknowledged resources. The `crash-after-model-start`
scenario exits the controller process abruptly, starts a fresh process, waits
for actual claim expiry and checks terminal budgets, ambiguous model outcome
and UID-based resource cleanup. These fixtures refuse an existing executor
namespace and require an explicitly disposable database.

The gateway also requires a separate real-model container validation. Neither
fixture nor gateway success establishes autonomous issue-to-production delivery.
The [independent verification boundary](independent-verification.md) has an isolated
recipe fixture but is not yet connected to live candidates. Independent
verification, authenticated audit consumption, PR publication,
current merge gates, Konflux release policy and test-production promotion remain
separate outerloop work. See the [architecture](../innerloop-outerloop.md).

The [recorded validation](../evidence/2026-11-15-candidate-runtime.json) separates
real infrastructure/model observations from synthetic issue/model fixtures and
lists the unverified delivery boundaries.

## Diagnose a stopped attempt

The worker logs one allowlisted stage with `candidate reconciliation stopped
safely`. Broker categories distinguish authorization, reservation, provider,
completion commit, publication and acknowledgement. Publication additionally
identifies envelope/encoding checks, before/after Pod observations, helper
transport/exit and receipt validation. These are operational categories, not
proof of a particular network, model or application root cause.

The diagnostic deliberately excludes exception text, request/response bodies,
source code and credentials. A completed HTTP response without a confirmed
handoff remains ambiguous; a stage label never permits retry or adoption.
Inspect the ledger and resource cleanup before supplying a new issue revision.
The [first live Homedir candidate installation](../evidence/2026-11-15-homedir-candidate-installation.json)
confirmed two model handoffs and then stopped with an unconfirmed third response.
Its resources were removed and no candidate or release was produced. The older
image had no failure-stage diagnostic, so its precise cause remains unknown.


A cleanup failure is reported separately as `cleanupPending=true`. The primary
fixed diagnostic stage is retained when both model handoff and cleanup fail;
raw helper/provider exceptions are still excluded. A successful cleanup recovery
cannot turn an ambiguous model call into a completed handoff or replay it.

### Opt-in controller check with the real completion adapter

`tools/verify_real_controller.py` exercises `RunController` with actual Codex CLI
completions, SCC, Kubernetes and PostgreSQL in an isolated fixture. Build
`go test -c -o /private/controller.test ./internal/execution`, select a disposable
`ai_sdlc_test` database through `AI_SDLC_TEST_DATABASE_URL`, and pass the same
`--kubectl`, `--kubeconfig`, `--worker-image`, `--mailbox-image`, `--test-binary`,
`--source-repository` and `--source-sha` arguments as `verify_lifecycle_model.py`.
Use an isolated fixture cluster; the helper resets only its explicitly selected
local fixture database. It starts its own loopback completion adapter using the
existing host Codex authentication. Do not point it at the installed model gateway.

The bounded task creates one prescribed text file. The helper compares the entire
candidate and persisted delta independently, verifies durable handoffs and confirms
UID-bound resource cleanup. This is synthetic work and authority; a pass does not
prove live issue intake, independent verification, PR publication or production.
The first real-controller observation used five model calls and removed all its
resources. It does not establish the cause of the separate Homedir #1581 failure.

### Tool steps and provider calls are different budgets

The installed generator profile uses 24 SCC tool steps, 600 seconds and 4,096
requested output tokens per response by default. Its separate durable model
allocation still permits at most 16 calls, 2 MiB cumulative input, 4 MiB
cumulative response reservations and 256 KiB per response. Increasing tool steps
does not increase these provider limits. The independent reviewer retains its
existing profile.

SCC counts individual tools, including tools in the same response, and checks its
step limit between batches. A 16-step run can therefore stop after six model
responses containing 18 tool calls. This is a cooperative execution budget,
not a strict per-operation security quota. A run that ends on its step budget
is not a success. When the launcher establishes that the step budget, not the
time budget, ended SCC, it exits 25 and the controller exports the workspace's
change, if any, through the same capture bounds as a clean exit; independent
verification and review then decide, exactly as for any candidate. A run that
SCC ended on its time budget exits 26 and is exported the same way, when the
claim still has room for the export and capture, and so is a run that SCC
ended on its livelock detection (its exit 23). The launcher's kill at
`maxSeconds` (124) and every other nonzero exit still stop before export. A
generation whose model call failed at the provider or its deadline is stopped
by the controller (exit 27) and exported the same way when it holds a change. See
[step-budget exit 25](executor-failure-diagnostics.md#step-budget-exit-25),
[time-budget exit 26](executor-failure-diagnostics.md#time-budget-exit-26),
[livelock exit 23](executor-failure-diagnostics.md#livelock-exit-23) and
[model-failure exit 27](executor-failure-diagnostics.md#model-failure-exit-27).
With generator tools, a clean generation whose last edit no passing
`build_test` run covered exits 28 when it had no budget left to build it, and
is exported the same way
([unbuilt-final-edit exit 28](executor-failure-diagnostics.md#unbuilt-final-edit-exit-28)).
With generator tools, the launcher also removes, before any exported exit,
every new file the candidate's ignore rules ignore, so the export holds
exactly what `build_test` and the build check see; a clean exit whose removal
fails exits 28 ([ignored files are not exported](verification-repair.md#ignored-files-are-not-exported)).

The offline regression runs the actual SCC process from an immutable executor
image against a deterministic loopback provider, with no credentials or external
network. It requires exit 22 with 16 steps and successful fixture completion with
24 steps, checks separate call/byte bounds, and confirms container cleanup:

```bash
python3 tools/verify_executor_tool_budget.py --provider podman \
  --image quay.io/os-santiago/ai-sdlc@sha256:EXECUTOR_DIGEST
```

Installer CI runs this check on its built executor. The
[measured result](../evidence/2026-11-17-scc-tool-budget.json) reproduces the budget
mechanism, not Saferus delivery or real-model success under the new profile.
An actual Saferus attempt retained exit 22 after six HTTP 200 completions, before
candidate creation. Its original 600-second bound was not reached and its fixed
environment supplied no total-token limit; tool-budget exhaustion is inferred
from those observations, not a budget dimension retained by the controller.

### Selecting the generation budget

A slow model endpoint can need more time than the default 600 seconds. A local
model on an integrated GPU, for example, generates about 20-30 tokens per second
and reads the prompt at about 250-500 tokens per second, so a single call can
take minutes. The candidate and verification installations accept two options:

```bash
./install.sh local ... --model-upstream upstream.json --generation-seconds 900 --generation-steps 64
```

`--generation-seconds` (600-1800, default 600) sets the profile's `maxSeconds`,
and `--generation-steps` (24-64, default 24) sets its `maxSteps`. A local
installation configuration can record the same choice as `generationSeconds`
and `generationSteps`. The values are written into the reviewed execution
configuration, so they are part of the profile digest that every signed
command binds. Without the options, the configuration, its digest, the chart
render and every compiled workload are byte-identical to earlier releases.

The provider-call ledger follows the model path, and so does the step range:

- With a [model upstream](model-gateway-adapters.md), the allocation derives
  from the steps: one call per step, with the response limit reserved per call
  (32 calls and 8 MiB at 32 steps, 48 calls and 12 MiB at 48 steps, 64 calls
  and 16 MiB at 64 steps). The input quota stays 4 MiB up to 32 steps and
  grows by the 128 KiB request bound per call above it, to 6 MiB at 48 steps
  and 8 MiB at 64 steps, so neither byte quota binds before the call count
  does. Any step budget from 24 to 64 is accepted; 64 is the runtime's
  per-allocation model call cap (see the cost note below).
- With the bundled Codex adapter, the allocation stays at its reviewed 16 calls
  and byte quotas. Reaching 32 tool steps within 16 calls needs two or more
  tools per response on average, so the call ledger, not the step budget, would
  usually end the run: a larger step budget would only look larger. The
  installer therefore refuses `--generation-steps` above 24 without
  `--model-upstream`. `--generation-seconds` is accepted on both paths. Raising
  the Codex provider quota is a separate reviewed decision.

#### Model call cap and cost

The runtime admits at most 64 model calls per generation allocation
([#1003](https://github.com/os-santiago/ai-sdlc/issues/1003); it was 48 since
[#968](https://github.com/os-santiago/ai-sdlc/issues/968), and 32 before). The
executor profile, the signed assignment's `modelCalls`, a repair's
`remainingCalls`, the model mailbox's request sequence, the step trace and the
database checks (migration `0060_model_call_cap_64.sql`, after
`0053_model_call_cap_48.sql`) all carry the same bound, and the allocation
byte bounds are 64 calls' worth: 8 MiB of requests and 16 MiB of reserved
responses. The per-call bounds are unchanged (128 KiB per request, 256 KiB
per reserved response), and so are the work item budget (128 calls, 16 MiB
in, 32 MiB out), which still holds two whole allocations, and the memory and
size limits of the executor Pod, the model mailbox (one request and one
response envelope at a time) and the bridge. A step trace grows to at most
5 + 4 x 64 bytes (`generation_trace` up to 264 characters). The migration only
widens those checks and keeps every existing row, so it is a relaxation
migration that a configuration upgrade applies.

With `--generation-steps 64` and a repair reserve, the first attempt gets 48
calls (with all 64 SCC steps, ended by the model mailbox at its 48th call
when its steps last that long,
[#957](https://github.com/os-santiago/ai-sdlc/issues/957)) and a repair at
least 16 (see
[review repair](review-repair.md#repair-reserve)). At 48 steps the split was
36 / 12: on a medium Java change (quarkus-super-heroes issue 27) the first
attempt ended on its step budget (35 of 35 steps, 18 of them reads) and so
did the review repair (12 of 12). The cost trade-off: a hard issue can now use
up to 4/3 the model calls (and provider tokens) of the 48-step installation,
64 instead of 48 across both attempts, and twice those of a 32-step one. An
easy issue that finishes early is unaffected: calls are spent only when the
generator makes them, and the cap only allows more. The generation time budget
(`--generation-seconds`, at most 1,800 seconds, see below) can end a slow
model's generation before its calls run out. The selected step budget is part
of the reviewed configuration: an installation that wants 64 calls is
reinstalled with `--generation-steps 64` (no runtime transition changes a
selected budget), and installations that keep 24 to 48 steps keep their
configuration bytes and digest.

#### Generation time maximum and cost

The generation time budget admits up to 1,800 seconds
([#986](https://github.com/os-santiago/ai-sdlc/issues/986); it was 900). With
a hosted model bridge that answers in about a minute per call, 900 seconds
held about 13 to 15 calls, well below the 36 calls a first attempt gets at 48
steps (48 at 64 steps), and a repair child got even less time. At 1,800 seconds the same bridge
can use about 28 to 30 calls in one generation.

The cost is wall-clock time per issue. A generation may now hold its executor
Pod, its worker slot and its claim for up to 30 minutes instead of 15, and an
issue that needs a first attempt and its one repair (review or verification)
can spend up to about 30 minutes of generation on each before verification and
review. The timing envelope below grows with it: at 1,800 s the lifecycle
claim is 2,060 s, the Pod deadline 2,220 s and the signed command 42 minutes
20 seconds (45 minutes 20 seconds with a toolchain start, and at most 47
minutes 20 seconds at the 300 s start bound), still under the
one-hour bound every command verifier enforces and under the 55-minute repair
window, so a repair child gets the same window as its original attempt. With
fewer workers than issues, a longer budget also delays the next issue in the
queue by as much. Model calls and tokens are bounded separately (the call cap
above): a longer budget lets a slow model reach them, it does not raise them.
An easy issue that finishes early is unaffected: SCC ends when the generator
does.

The runtime's bound is one constant (`executor.MaxGenerationSeconds`, and the
same value for the store's lifecycle binding). The generator tool window keeps
its own 120-900 s range, and `--generation-tool-seconds` plus one model call
window must still fit `--generation-seconds`. The reviewer keeps its 180 s
profile. No database check bounds the budget, so no migration is needed.
Installations at or below 900 seconds keep byte-identical configuration and
digests, and every compiled workload is unchanged at those budgets. Changing
an installed budget, for example from 900 to 1,800 seconds, requires a
reinstallation with the new `--generation-seconds`, like any other budget
change.

#### Answer-token bound

`--generation-answer-tokens` (4096-8192, default 4096), or
`generationAnswerTokens` in a local installation configuration, sets the
profile's `maxTokens`: the output tokens the generator may request for one
model answer. It is recorded in the reviewed execution configuration like the
other budget options. With the default the configuration bytes and digest are
unchanged.

The bound should fit a full rewrite of the largest file publication accepts.
A model whose `edit_file` patches are refused falls back to `write_file` with
the whole file. An answer that reaches the bound is truncated, the gateway
refuses it as `truncated`, and the attempt stops. Publication accepts files up
to the manifest's `maxFileBytes`, typically 32,768 bytes. In one evaluation,
rewriting an 8.8 KB Go file took 2,781 completion tokens (about 3.2 bytes per
token). Rewriting the next file, its test, reached 4,096 and was refused. At
that rate 4,096 tokens hold a rewrite of about 13 KB and 8,192 tokens about
26 KB. 8192 is the runtime's own cap: the executor profile, the model mailbox
and the broker request limits all refuse more. So the maximum fits most
publishable files but not every file near 32,768 bytes. One tool call's
arguments are also limited to 32 KiB.

Everything else derives from the recorded `maxTokens`: the mailbox's
`--max-tokens` cap in the executor Pod, the broker's request limits, and SCC's
`maxTokens` setting. The independent reviewer keeps 4096, since it answers
with a short verdict. The call ledger reserves the 256 KiB response limit for
every call, whatever the bound. That covers 8192 tokens at up to 32 bytes per
token, and each call's reservation is counted in the output quota, which
grows with the calls (8 MiB for 32 calls, 12 MiB for 48, 16 MiB for 64), so the answer bound
changes no byte quota.

With a model upstream, the worker gateway's startup benchmark uses the bound as
its answer envelope (`modelGateway.benchmark.completionTokens`). The benchmark
only admits the model: a model whose measured speed cannot write the longest
answer the profile admits within the upstream `seconds` ceiling fails its
benchmark and never reports ready. Each real call may still run up to the
ceiling (bounded by the broker's call window), so an admitted model can still
time out on an unusually slow answer. Raise `seconds` (and `callSeconds`) in
the upstream document, or keep a lower bound. A longer answer also takes more
of the generation time budget.

Values above 4096 require `--model-upstream`. The bundled Codex adapter checks
`max_tokens` (at most 8192) but does not pass it to the Codex CLI, so a larger
bound would change the reviewed configuration without changing any answer.

#### Timing envelope

All bounds below grow second for second with the seconds above 600:

| Bound | Default (600 s) | At 900 s | At 1,800 s | Margin it keeps |
| --- | --- | --- | --- | --- |
| Lifecycle claim: `maxSeconds` + 260 s (`store.ClaimOverheadSeconds`): 120 s Pod readiness, 80 s launcher start wait and baseline, 60 s capture margin | 860 s | 1,160 s | 2,060 s | 60 s for export and capture after a worst-case start and a whole generation |
| Executor Pod `activeDeadlineSeconds` | 1,020 s | 1,320 s | 2,220 s | 160 s beyond the claim |
| Launcher's absolute bound from process start | 980 s | 1,280 s | 2,180 s | 380 s beyond `maxSeconds`; ends 40 s before the Pod deadline |
| Signed execution command and the worker's bound on one poll | 22 min 20 s | 27 min 20 s | 42 min 20 s | 480 s beyond the claim for queueing, preparation and the verification handoff |

The claim covers every step the worker runs under it at its bound: the Pod's
readiness budget (`podtransport.StartBudget`, 120 s), the launcher's start
wait (60 s, which covers the source import and the start marker) and
baseline (20 s), the generation (`maxSeconds`), and the export
(`podtransport.ExportBound`, 46 s) inside the 60 s capture margin. A test
ties each of these bounds to the claim, so a change to one must move the
claim with it. The readiness wait counts from the claim, not from the Pod's
creation: the time the reservation and the config and pod effects take is
deducted from the readiness budget, so it never eats into the capture margin.
A review or external review repair child, whose expiry (and therefore claim)
can be cut by a deadline, has its generation cut to end 60 s
(`executor.CaptureSeconds`) before that expiry for the same reason, and
`execution.RepairStartSeconds` counts the claim's whole 260 s overhead when
a deadline-cut window is admitted. Before #775 the claim added only 120 s to `maxSeconds`, which
a slow readiness plus a whole generation could fill, leaving no time to
capture the candidate. The Pod deadline and the launcher's bound did not
change; the claim grew into the Pod's former 300 s margin, and the signed
command grew by the same 140 s so the handoff keeps its 480 s.

With a [generation toolchain](project-manifest-installation.md#optional-a-toolchain-for-the-generator),
the executor Pod first pulls the pinned verification image and copies the
toolchain. That start adds 180 s to the readiness budget (120 s to 300 s), to
the lifecycle claim (1,040 s at the default budget, 1,340 s at 900 s, 2,240 s
at 1,800 s) and to the Pod deadline (1,200 s at the default budget, 1,500 s at
900 s, 2,400 s at 1,800 s), so the
claim and the Pod keep their margins. The launcher's
bound starts with the worker, after the copy, and does not change. The
signed command and the worker's poll bound grow by the same 180 s (25 minutes
20 seconds at the default budget, 30 minutes 20 seconds at 900 s, 45 minutes
20 seconds at 1,800 s), so they
keep 480 s beyond the longer claim, well under the one-hour bound every
command verifier enforces. Without a toolchain none of them adds these 180 s.

Before this option, the Pod deadline (1,020 s) and the launcher's bound (980 s)
were fixed. Left fixed at 900 s, the claim would have reached the Pod deadline
with no margin, and the launcher would have kept only 80 s for its 60-second
start wait, 20-second baseline and source verification, so a slow start would
have killed a run that the claim still allowed. Growing both keeps the margins
of the default. The claim remains the binding limit: it covers setup, the whole
generation and capture, and the worker stops observing at its end, so the
longer Pod and launcher bounds only backstop a stalled Pod and never extend
the time the runtime grants. The command lifetime stays far below its one-hour
verification limit. A [review repair](review-repair.md) uses the original
command's remaining time, as before. A longer budget also spends more model
time on a failed attempt.

#### SCC ends before the launcher's kill

The launcher kills SCC at `maxSeconds`. SCC checks its own time budget only
before each model call and never interrupts one in flight, so with the same
deadline a call that is still running at `maxSeconds` is killed with exit 124.
Above the default, SCC therefore receives a shorter `--max-seconds`: one call
window plus its 15-second provider-wait slack earlier, capped at an eighth of
the budget and taken only from the seconds above 600. The last call it starts
can usually answer before the kill, and SCC then stops with exit 22 and its
summary (a time-out, exported as the
[time-budget exit 26](executor-failure-diagnostics.md#time-budget-exit-26)).
Examples: 600 s (default) keeps exactly 600, as before; 650 s gives 600; 700 s
gives 625; 900 s gives 825; 900 s with a 330-second call window gives 788;
1,800 s gives 1,725, and 1,575 with a call window of 210 seconds or more. SCC never receives less than the 600 seconds it had before. To make
time-outs end gracefully, select a budget at least one call window plus 15
seconds above 600. See [executor failure diagnostics](executor-failure-diagnostics.md).

### Generator tools

The generator can call reviewed Tekton catalog pipelines as tools while it
edits, for example `build_test(target)` to build and test one Maven module
with its current changes in the sandboxed `maven-build-test` pipeline (see
[generator tools](../architecture/tekton-task-integration.md#generator-tools)).
Tools are off by default. Enable them at installation:

```bash
./install.sh local --provider podman --profile verification \
  --repository os-santiago/quarkus-super-heroes --project-manifest quarkus.project.json \
  --tekton-ci --model-upstream upstream.json --generation-seconds 900 --generation-steps 48 \
  --generation-tool-calls 4 --generation-tool-seconds 300 ...
```

- `--generation-tool-calls N` (1-8) allows up to N tool calls per generation.
  `--generation-tool-seconds S` (120-900, default 300) is the longest wait for
  one call: the mailbox answers 504 after it, and the controller stops the run
  ten seconds before. The generator then reads a `timeout` result with the
  elapsed time and the budget, distinct from a build `failure` or an `error`,
  and the flow console's tool event carries status `timeout`. On
  `--platform openshift` with a Kata RuntimeClass (`kata` or `kata-*`), an
  omitted `--generation-tool-seconds` defaults to 600 instead on a first
  installation (#1194), lowered to the room the generation budget leaves for
  one model call but never below 300: builds inside a VM sandbox over network
  storage are slower than on kind. kind plans are unchanged. With a typical
  model upstream (`callSeconds` 600) the room is `--generation-seconds` minus
  600, so the default stays at 300 unless the generation budget is at least
  1200 s (900 s leaves 300). On Kata, set `--generation-tool-seconds`
  explicitly (the OpenShift beta uses 600 with `--generation-seconds 1800`).
  A timeout answer names the deadline the call actually had: the tool window
  less the controller's ten-second margin, or less when the generation had
  less time left. When the controller could not cancel the PipelineRun, the
  answer says the deadline was reached and the cancellation is not
  confirmed (`"cancellation":"unconfirmed"`); the status is still
  `timeout`. The two set the executor profile's
  `tools: {calls, seconds}`, which is part of the profile digest every signed
  command binds. Without the options the profile has no `tools` section, and
  the configuration, the chart render and every workload stay byte-identical.
- The option needs `--tekton-ci`, and a `--project-manifest` (so the
  verification profile) whose `tekton` section declares the modules and at
  least one tool on `maven-build-test`. npm tools are not offered yet. The
  repository must be among the `--tekton-ci-repository` caches (the default).
  Anything else is refused before any cluster change.
  One exception: a repository rotation's installer run (`repository rotate`,
  #1689) repeats the installed budget for a target whose manifest declares
  no tools. The budget stays installed, and that repository's generations are
  offered no tool.
- Which tools and targets exist comes from the manifest, never from the
  installation: each `tekton.tools` entry on `maven-build-test` becomes one
  tool whose targets are the declared `tekton.modules`.
- The installer also renders the execution controller's Role
  `ai-sdlc-generator-tools` in `ai-sdlc-ci` (create, get, patch and list
  PipelineRuns; create, patch, delete and list candidate ConfigMaps). List
  lets the repository readiness runner read the CI cache fill of the
  claimed revision (its runs, finished ones included) to wait for it instead
  of recording `cache-incomplete`, and to re-check once it completes
  (#1487, #1511). It
  covers every PipelineRun in `ai-sdlc-ci`, because a label selector cannot
  narrow a grant. It includes no watch and no Secret access. With
  generator tools it installs Tekton CI before the runtime chart, so the
  admission policies that bound that Role exist before the grant: runs are
  only the catalog pipelines with build-test under `ai-sdlc-offline`,
  ConfigMaps created or updated are only immutable candidates, and a delete
  removes only a candidate (`ai-sdlc-ci-candidate-configmap-deletes`; the
  Kubernetes controllers and cluster administrators are exempt; the root CA
  bundle can be written only by its publisher). List cannot
  be narrowed, because reads are not admitted; the namespace holds only
  candidates and the public root CA bundle. Without generator tools Tekton CI
  still follows the runtime, so a Tekton failure leaves the runtime intact.
- **The budget leaves room for the model.** The generator waits for each
  tool inside its own `maxSeconds`, so the tool window plus one model call
  window must fit the generation time: `S + callSeconds <= maxSeconds`
  (`callSeconds` is 60 without a model upstream). The installer refuses a
  budget that breaks it, and the model-upstream runtime transition refuses a
  new call window that would break a recorded one. With
  `--generation-seconds 900` and a 600-second model call window (what hosted
  and slower local models need) that allows at most 300 seconds per call.
- **Advisory second window.** A tool call also follows the model call that
  requested it. When `S + 2 x callSeconds` exceeds `maxSeconds` (for example
  300 + 2 x 600 > 900), the plan and installation reports carry a
  `generatorTools.warning`, also printed: if both the model and the tool run
  long, the generator may not get a turn to read a late tool result. It is a
  warning, not a refusal. The runtime itself only requires the tool window
  within `maxSeconds`, so an installed profile always loads in every
  component, whatever upgrade path follows.
- Steps and model calls need no separate check: each tool call is one SCC
  step and needs at least one more model call, and 8 calls stay within half of
  every reviewed step budget (24-32) and call ledger (16, or one call per
  step).
- Fill the repository's offline Maven cache first
  (`tools/tekton_ci_run.py maven-dependencies`, see
  [Tekton CI](tekton-ci.md#run-it-for-quarkus-super-heroes)); a build that
  needs a dependency the cache lacks reports `missingDependencies`.
- Builds use the CI namespace's candidate pod quota
  (`--tekton-ci-candidate-pods`, default 1). A call that waits for a slot
  spends its own seconds.

- **Minimal generator space.** A generation with tools also gets a bounded
  context pack in its assignment: the files, classes and functions the issue
  names, their nearby tests, the corresponding files of sibling modules the
  issue names, and a module map (build files, source roots and file listings
  with sizes of the modules involved, analog file pairs and the repository's
  other modules), selected
  deterministically from the verified workspace within the manifest's
  publication scope. A repair generation's pack starts from the files its
  review items or feedback name and the files its parent changed. Its model
  is offered only the file tools and the CI
  tools: the mailbox (`--tool-surface`) removes every other tool from each
  model request, including `run_shell` without a toolchain (SCC then also
  denies every command). With a toolchain `run_shell` stays for the local
  test command. See
  [minimal generator space](../architecture/tekton-task-integration.md#minimal-generator-space-issue-879).
- **The export is the tools' candidate.** `build_test` and the build check
  stage the candidate with Git's ignore rules, so before an exported exit the
  launcher removes the new files those rules ignore (build output such as
  `target/`, and also a new source file a `.gitignore` rule matches). Files of
  the imported source stay whatever the rules say. A candidate that must add
  an ignored file has to change the rule too. See
  [ignored files are not exported](verification-repair.md#ignored-files-are-not-exported).
- **Git is pinned in every generation.** SCC runs with its Git directory,
  work tree and safe configuration overrides fixed in its environment, and its
  file tools cannot touch `.git`, so a planted `.git` cannot make Git run a
  program. This changes the SCC configuration of every generation, with or
  without tools.

Manifest example for quarkus-super-heroes, added to its project manifest
(the plain Maven image variant, as in
[`examples/quarkus-super-heroes-rest-villains.project.json`](../../examples/quarkus-super-heroes-rest-villains.project.json)):

```json
"tekton": {
  "modules": {
    "rest-villains": {"services": ["postgres"],
                      "mavenArgs": ["-Dtest=!UIResourceTests,!*IT", "-Dsurefire.failIfNoSpecifiedTests=false", "-DskipITs=true"]}
  },
  "tools": [{"name": "build_test", "pipeline": "maven-build-test"}]
}
```

The generator then sees `mcp__ai-sdlc__build_test` with the target enum of
the declared modules. **A module's `mavenArgs` select the tests that
verification runs** (#1303), so a tool call fails on what verification
would refuse before the generation ends, instead of after it, when the
refusal spends the work item's single repair:

- The plain example's verification runs `mvn test` with
  `-Dtest=!UIResourceTests,!*IT` (its Maven image has no browser), so its
  module selects the same unit tests and skips Failsafe (`-DskipITs=true`):
  the catalog task runs `verify`, which would otherwise run the integration
  tests that verification does not.
- The UI-tests example
  ([`examples/quarkus-super-heroes-ui-tests.project.json`](../../examples/quarkus-super-heroes-ui-tests.project.json))
  verifies with `mvn verify`, integration tests included, as the fork's
  required check does. Its modules set `"browser": true` and pass the
  catalog's reviewed switches, `-Dtest=!*IT
  -Dsurefire.failIfNoSpecifiedTests=false
  -Dfailsafe.failIfNoSpecifiedTests=false`, with no `-DskipITs`: `-Dtest`
  selects Surefire's tests only, and Failsafe, which reads `it.test`, still
  runs every `*IT` class (rest-villains 140 Surefire and 25 Failsafe tests,
  rest-heroes 129 and 25), so the UI tests run in the `-browser` pipeline
  ([enable browser UI tests](tekton-ci.md#enable-browser-ui-tests)) and each
  result adds `"browser": true`.

The trade-off is time. Running the integration tests made the two-module
verification 34% longer on a local runc host (220 s against 164 s, about 28 s
more per module), and a tool call runs one module. A unit-only module took
4 to 5 minutes on Kata over network storage, so with integration tests a
call can approach the 600-second tool window that `./install.sh openshift
up` defaults to on Kata (`generationToolSeconds`, at most 900). A call that
outlives its window returns a timeout to the generator (`tool_deadline`) and
spends no repair; if that happens, raise `generationToolSeconds`, rather than
skip the integration tests again. Verification remains authoritative either
way: it runs the manifest's full `verification` command. Each tool run is one module in
its own pod, so the catalog's single `postgres` sidecar on port 5432 serves
every module: the task sets `QUARKUS_DATASOURCE_JDBC_URL` and
`QUARKUS_DATASOURCE_REACTIVE_URL` to it (database and user `ci`, no password).
The two-database layout of the `verification` section (rest-heroes on 5433)
is needed only because verification runs both modules in one pod. The catalog
cannot select another port, database name or credential, and does not need
to: on 2026-11-30 `tools/tekton_ci_run.py maven-build-test` passed rest-heroes
(85 tests, 0 failures) with that single sidecar on a gVisor worker, after
`maven-dependencies` filled the cache for rest-villains (96 tests) and
rest-heroes (85).

Reinstall rules follow the other budget fields: repeat the recorded
`--generation-tool-calls` and `--generation-tool-seconds` on every
reconciliation. Omitting them on an installation with tools, or adding them to
one without, is refused like a changed step or time budget; changing the tool
budget of an existing installation requires a reinstallation. The Kata
default applies only to a first installation: a reconciliation that omits
`--generation-tool-seconds` keeps the recorded window (for example 300 s from
before the default existed), and an explicit value is still checked against
it. To adopt a longer window, reinstall.

Tuning on sandboxed runtimes: when generator tool results end in `timeout`,
time one `tools/tekton_ci_run.py maven-build-test` run of the target module on
the same nodes and choose a window above it with margin (checkout and patch
apply add about a minute), keeping the tool window plus one model call window
within `--generation-seconds`.

### Existing installations

This default applies to newly configured installations. Existing installations
must use a reviewed configuration transition that preserves their history and
original authority. An image-only diagnostic upgrade does not authorize changing
the executor profile or replaying a failed execution. Ordinary candidate or
verification reconciliation reads the installed execution configuration first
and rejects a different tool budget or generation time before changing runtime
resources or credentials. It refuses a different answer-token bound in the same
way, and a different [generator tool budget](#generator-tools). Repeat the
recorded `--generation-seconds`, `--generation-steps`,
`--generation-answer-tokens`, `--generation-tool-calls` and
`--generation-tool-seconds` on every reconciliation; omitting them never resets an
installed budget to the default. No runtime transition changes a selected
generation budget yet: changing it on an existing installation requires a
reinstallation. The closed 16-to-24-step transition in
[image-lock upgrades](image-lock-upgrades.md) applies only to its original
source and carries the recorded generation time and answer-token bound unchanged. Missing configuration permits first-time setup; an API error,
malformed configuration or duplicate JSON field does not count as absence.
