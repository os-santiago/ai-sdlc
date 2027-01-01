# One bounded review repair

An independent `request_changes` result can derive one repair only when the
original generation profile included `maxRepairs: 1`. New installations opt in
with `reviewRepair: true` in `LocalInstallation`, or `--review-repair` alongside
`--independent-review`. The default is disabled. Changing configuration later
does not authorize repair of an old candidate. Schema 37 and matching component
images are required; an existing schema-36 installation needs a separately
reviewed upgrade procedure.

With [verification repair](verification-repair.md) and the per-kind
[repair budget](verification-repair.md#repair-budgets) (`maxRepairs: 2`, the
default of a new installation with verification repair), an issue gets one
review repair and one verification repair: a review refusal of a
verification repair's candidate derives the review repair (attempt 3, from
the remaining capacity after both earlier attempts), and a review refusal of
a review repair's candidate, or of any third candidate, is terminal
(`repair-budget-spent` on the flow console). Without it (`maxRepairs: 1`),
the one repair is shared by both kinds.

The verifier preserves the exact authenticated feedback privately, then sends
only signed references to the orchestrator. The orchestrator repeats the original
generation, behavior, review, current issue and policy checks. In one transaction
it derives a single child allowance and appends the signed worker request.
Calls and bytes come from the remaining capacity of the original work item
budget, which always includes the repair reserve described below. No refund is
possible, and the original budget, allocation and request deadlines never
change; they remain historical facts with the candidate and review. When the
repair is offered CI tools (the profile has a tool budget and the repository's
bound manifest declares an offered tool, so the child's assignment carries
it), fewer than three remaining calls (an edit, one tool run and the final
answer) is exhaustion, not a child. A repository without CI tools on a
tool-enabled installation keeps the one-call floor.

### Repair reserve

When the generation profile allows a repair (`maxRepairs: 1`, or 2 for the
per-kind repair budget; review repair and verification repair both require
it), the first attempt never gets
the whole work item budget
([#955](https://github.com/os-santiago/ai-sdlc/issues/955)). Its model
allocation is the budget minus a repair reserve (`store.RepairReserve`): a
quarter of the calls, at least six, never more than half of them, and the same
share of the input and output bytes. The output share is raised to one response
limit per reserved call where the budget allows, but it is capped so the first
attempt keeps at least one response limit of output: with a tight output budget
the reserve can hold fewer responses than reserved calls, and a repair whose
remaining output is below one response limit is still `exhausted`. A repair,
review or verification, gets the budget's remaining capacity: the reserve plus
whatever the first attempt left unused. Neither attempt can exceed the budget,
and both together stay within it. Under the per-kind budget the second repair
shares the same reserve: it gets the remaining capacity minus the first
repair's allowance use, so all three attempts stay within the budget. An installation without review or
verification repair keeps the whole budget for the first attempt, and an
external review repair round has its own allowance and never uses the reserve.

| Budget | First attempt (SCC steps) | Reserve (repair minimum) |
|---|---|---|
| 64 calls, 8 MiB in, 16 MiB out (`--generation-steps 64` with an upstream, the cap) | 48 calls, 6 MiB, 12 MiB (64 steps) | 16 calls, 2 MiB, 4 MiB |
| 48 calls, 6 MiB in, 12 MiB out (`--generation-steps 48` with an upstream) | 36 calls, 4.5 MiB, 9 MiB (48 steps) | 12 calls, 1.5 MiB, 3 MiB |
| 32 calls, 4 MiB in, 8 MiB out (`--generation-steps 32` with an upstream) | 24 calls, 3 MiB, 6 MiB (32 steps) | 8 calls, 1 MiB, 2 MiB |
| 24 calls, 4 MiB in, 6 MiB out (upstream default) | 18 calls, 3 MiB, 4.5 MiB (24 steps) | 6 calls, 1 MiB, 1.5 MiB |
| 16 calls, 2 MiB in, 4 MiB out (bundled Codex adapter, 24 steps) | 10 calls, 1.25 MiB, 2.5 MiB (24 steps) | 6 calls, 0.75 MiB, 1.5 MiB |

The first attempt's signed assignment carries its call allocation
(`modelCalls`), and the executor Pod's model mailbox enforces it as a call
limit (`executor.CallLimit`, `model-mailbox serve --model-calls`,
[#957](https://github.com/os-santiago/ai-sdlc/issues/957)). A review or
verification repair child gets the same limit from its signed
`remainingCalls`. SCC keeps the profile's step budget. The mailbox serves at
most that many calls; when the generation asks for one more, the mailbox
does not publish the request, so it never reaches the controller's call
ledger. It publishes a call budget marker instead (`call-budget.json` in the
workspace volume, bound to the Pod and the limit), and the launcher ends SCC
and exits on the step budget (25), classified like SCC's own budget exit 22:
on the time budget (26) when the run ends at or after its deadline. A failed
marker publication is retried inside the refused request, so an agent that
ends on the first refusal still gets the marker. SCC was waiting between
steps, so the workspace holds what its completed steps wrote, and that
candidate is exported, captured
(`generationEnded=step-budget`; a generation that runs out of time instead is
captured the same way with `generationEnded=time-budget`, see
[time-budget exit 26](executor-failure-diagnostics.md#time-budget-exit-26),
and one that SCC stops on repeated identical actions with
`generationEnded=livelock`, see
[livelock exit 23](executor-failure-diagnostics.md#livelock-exit-23), and one
whose model call fails at the provider or its deadline with
`generationEnded=model-failure`, see
[model-failure exit 27](executor-failure-diagnostics.md#model-failure-exit-27))
and goes through the same verification and
review, instead of having a model call refused, which ends the generation
without a candidate. A generation whose steps run out first ends on SCC's own
step budget as before. `ActivateModel` derives the first attempt's allocation
from the same reviewed model policy and refuses an assignment that disagrees.
An external review repair round keeps the profile's step budget.

Before #957 the launcher clamped SCC's step budget to the call allocation
minus one (`executor.StepsForCalls`) instead. SCC counts every tool as a
step and makes at most one model call per step plus the final answer, so
that clamp was safe, but it assumed one tool per model turn. The hosted
upstreams and the bundled Codex adapter request 2-3 tools per turn on
average, so the clamp ended first attempts with most of their calls unused.
On the OpenShift beta (`--generation-steps 64` with an upstream, so 64 calls,
a 16-call reserve and a 48-call first attempt), quarkus-super-heroes issue
75 ended its first attempt on the clamped 47-step budget after 16 of its 48
calls, with one `build_test` run and failing tests. The single repair then
went to finishing the work, and both authorizations were refused
(`delta-too-large`, then a terminal review `request-changes`). The bundled
Codex adapter's first attempt had 9 steps for its 10 calls. Now each first
attempt keeps the profile's steps (64 and 24 above), and only the call
allocation ends it. A model that requests one tool per turn still ends at
its allocation, as it did under the clamp. The reserve, the allocation, the
budget, and `ActivateLifecycleModel`'s check are unchanged, so both attempts
together still stay within the budget.

When the call allocation is at most the step budget, a generation offered CI
tools without a toolchain also gets a fixed turn notice after its step
notice. The notice gives its turn limit, says that independent reads and
edits can share one turn, and names the turn from which it adds no new scope
(`LowSteps` of the turns).
A generation whose steps end first keeps its prompt unchanged.

The trade-off is that the first attempt has fewer calls and steps. Before the
reserve, a repair got only the first allocation's leftover: on quarkus issue 21
the first attempt used 29 of 32 calls, its repair got 3, spent them and stopped
`uncertain`, so the review cycle was wasted. Now that first attempt would end
at its 24-call allocation with its candidate captured, and a review or
verification refusal would leave its repair at least 8 calls. A first attempt
that fits keeps the same outcome. The bundled Codex adapter's first attempt
gets 10 of its 16 calls, because the rest are shared with the reserve (it had
9 steps under the step clamp before #957, and keeps its 24 steps since).
On quarkus issue 23 the 32-call split was still too tight: the first attempt
spent its 23 steps, saw its build fail and had no step left to fix it, and its
8-call repair also ended on its step budget. The cap was therefore raised to
48 calls ([#968](https://github.com/os-santiago/ai-sdlc/issues/968)): with
`--generation-steps 48` the first attempt gets 36 calls and the reserve 12. On
quarkus-super-heroes issue 27 that split was still too tight: the first
attempt ended on its step budget (35 of 35 steps, 18 of them reads) and so did
its review repair (12 of 12). The cap is now 64 calls
([#1003](https://github.com/os-santiago/ai-sdlc/issues/1003)): with
`--generation-steps 64` the first attempt gets 48 calls and the reserve 16,
with the same reserve rule. A hard issue can use up to 4/3 the calls of a
48-step installation (twice those of a 32-step one); an easy one is unaffected
(see
[model call cap and cost](candidate-runtime.md#model-call-cap-and-cost)).
The reserve is fixed in code, derived only from the reviewed budget, response
limit and profile, so every component and every replay computes the same
allocation; it adds no configuration, schema or upgrade step.
`ActivateLifecycleModel`, the path that creates a first attempt's budget and
allocation, refuses any other split (the lower-level `CreateModelAllocation`
ledger primitive still accepts any allocation within the budget). A candidate
whose first allocation was the whole budget (activated before this change)
keeps its old allowance, which is the same leftover as before.

Upgrade note for the call limit (#957): nothing about the configuration
changes. There is no schema, profile, profile digest, model policy or
installer change, and no migration. The worker and model mailbox images
must come from the same release as the execution controller, as they do
from one image lock. The controller adds `--model-calls` to the mailbox
command when it compiles an executor Pod. An older mailbox image refuses
that flag, so the Pod fails to start and no work runs. A newer worker under
an older controller runs without a call limit and without the old step
clamp, so a generation that spent its whole allocation would have its next
call refused and end without a candidate. That is fail-closed: the ledger
still bounds every call. A Pod already running when the images change stops
as on every release: its compiled workload no longer matches its lifecycle
binding, and the controller ends it.

The derivation itself must happen before the original request expires, while
the original generation, its verification and the signed handoff are valid.
The child then runs in its own window: a full generation lifetime from the
derivation (`execution.RepairExpiry`, 27 minutes 20 seconds for a 900 s generation and
42 minutes 20 seconds for a 1,800 s one, at most 55 minutes, which even a
1,800 s generation with a toolchain start does not reach), like an external review repair child. Earlier the child inherited
what was left of the first attempt's pod claim, which a 900 s generation,
its verification and its review had mostly spent: on 2026-11-30 a child was
derived with 3 minutes 20 seconds left, waited behind another generation and
expired unclaimed. A child that never reaches the worker before its own window
ends, or no child before the original request expires, produces the expired
rejection fact.

### Repair time budget

A review repair keeps the generation time budget of a fresh generation:
the profile's `maxSeconds`, with SCC's `--max-seconds` derived from it by
`executor.SCCSeconds` exactly as for the first attempt (1,575 s of SCC time
at `maxSeconds` 1,800 and `callSeconds` 600). The launcher would only cut
it, to the child's expiry minus the capture margin
(`executor.RepairGenerationSeconds`), and the child's own window
(`execution.RepairExpiry`, above) always leaves the whole budget. This is
deliberate (issue #1865):

- A repair is not smaller work. It reads the review's findings and the
  rejected candidate before it edits, so its prompt is larger (run 10 of
  the v0.2.0-beta.2 validation: 605k prompt tokens for the repair against
  341k for the first attempt), and it must still reach a candidate that
  passes verification and a fresh review. A smaller budget would end it
  earlier on the same work.
- It cannot be larger. `MaxGenerationSeconds` (1,800 s) is the reviewed
  ceiling from which the Pod deadline, the launcher's process bound, the
  lifecycle claim and the command lifetime are all derived, below the
  one-hour bound every command verifier enforces. A repair-only extension
  would need all of them raised for one attempt.
- Model calls stay bounded separately: the repair gets the work item's
  remaining calls (the reserve above), never more.

A repair that runs out of time is therefore an operator signal to raise
`generationSeconds` or to split the issue, not a model fault. When a
launcher budget ends a generation whose final candidate does not parse,
the stop names the budget: `engine-budget-seconds` or `engine-budget-steps`
([exits 30 and 31](executor-failure-diagnostics.md#engine-budget-exits-30-and-31)),
never `generation-syntax`.

The worker starts from the rejected candidate and treats the feedback as
untrusted data. With generator tools, its context pack starts from the files the
feedback names and the files the rejected candidate changed. Issue acceptance criteria, reviewed policy and model settings
remain unchanged. It exports a cumulative delta against the original repository
tree, so deterministic verification and a fresh independent review can evaluate
the entire change. Exporting the rejected tree unchanged is refused before another
review, and stops as `repair-no-change` ([capture stops](executor-failure-diagnostics.md#candidate-capture-stops)). A second rejection cannot create another repair. The single repair is
shared with [verification repair](verification-repair.md): a candidate
repaired after a verification refusal cannot get a review repair, and the
reverse.

Ineligible, expired or exhausted repair decisions produce a separate signed
rejection fact. Only the orchestrator can close the matching running work as
failed, after checking retired resources, current issue ownership, absence of
downstream publication and the exact child lineage. Existing blocked/completed
states remain intact. The durable rejection fact does not renew any execution;
its transport still requires fresh authentication. An expired reservation that
never reached the worker is eligible for the same bounded closure.

Duplicate delivery and lost commit acknowledgements use the existing inbox and
outbox. They cannot create a second child or replenish capacity. Missing evidence,
uncertain cleanup and unavailable database observations stop progress; they are
not fabricated exhaustion or permission to retry an external effect.

Validation must distinguish actual PostgreSQL transactions and signed component
delivery from synthetic model/Kubernetes effects in journal fixtures. An accepted
repair reservation or unit test does not establish an issue-to-production E2E.

## Validate the repair boundary

`python3 tools/validate_runtime.py --provider podman` checks the signed handoffs,
remaining capacity, cumulative capture, second rejection, delayed terminal facts,
lost commit replies and concurrent planner withdrawal against disposable
PostgreSQL. Expired queued attempts retire even when the model gateway is down.

For a disposable kind cluster with the offline gVisor runtime and immutable
worker/mailbox images already imported, compile the execution test binary and
run:

```bash
python3 tools/verify_review_repair.py \
  --kubectl /path/to/kubectl --kubeconfig /private/disposable-kubeconfig \
  --worker-image REGISTRY/IMAGE@sha256:DIGEST \
  --mailbox-image REGISTRY/IMAGE@sha256:DIGEST \
  --test-binary /path/to/execution.test --report /private/repair-report.json
```

`AI_SDLC_TEST_DATABASE_URL` must name a disposable loopback `ai_sdlc_test`
database; the fixture resets it. The `ai-sdlc-executors` namespace must not exist.
This fixture uses synthetic predecessor history, source and model responses, then
executes the child with actual SCC, Kubernetes and PostgreSQL. It checks imported
parent content, private feedback, remaining calls, cumulative capture, unchanged
parent budget and resource removal. It is not a demonstration of a fresh live
issue reaching production.

The broader composition fixture runs the predecessor's behavior verification and
SCC `request_changes`, derives the child through signed inboxes, runs actual SCC
repair, verifies the cumulative candidate, obtains a new independent SCC approval
and emits exactly one normal publication handoff. It retains synthetic initial
generation history and deterministic model replies; it makes no forge writes.
The `review-kind` quality check runs this fixture and retains its report.

```bash
python3 tools/verify_review_repair_composition.py \
  --kubectl /path/to/kubectl --kubeconfig /private/disposable-kubeconfig \
  --worker-image REGISTRY/IMAGE@sha256:DIGEST \
  --mailbox-image REGISTRY/IMAGE@sha256:DIGEST \
  --verifier-image REGISTRY/IMAGE@sha256:DIGEST \
  --test-binary /path/to/execution.test --repository /path/to/homedir \
  --source-sha 0622cdaeb59a11a27bd5f3d7e18183c401a5e412 \
  --candidate-directory /private/prepared-locale-candidate \
  --report /private/repair-composition-report.json
```

The disposable database requirement is the same. All three namespaces
`ai-sdlc-executors`, `ai-sdlc-verifiers` and `ai-sdlc-reviewers` must be absent.
Prepare candidate files with `tools/prepare_verification_fixture.py` as the CI
workflow does. The report binds the binary hash, source commit, runtime revision,
image digests and whether the runtime checkout was dirty. Prefer a clean frozen
checkout when collecting release evidence.
