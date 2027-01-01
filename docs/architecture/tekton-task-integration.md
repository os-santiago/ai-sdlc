# Tekton task integration

Status: stage 1 of 4 delivered (catalog, install, adapter skeleton). Date:
2026-11-27.

## Principle

Recurring CI/CD work needs no generative AI. Checking out a commit, resolving
dependencies, building, running tests, updating a lockfile and auditing
dependencies are deterministic, so they run as **Tekton Tasks** with pinned
images, before or after the generative stage. The generative stage either
consumes their results or requests them as tools. Generative AI is reserved
for work that needs correlating unstructured data: writing code and analysing
dependencies.

```text
            pre-generation                generation                 post-generation
 issue --> [catalog runs on base] --> [generator] <--tool--> [catalog run on candidate] --> PR --> [CI check run] --> merge gate
              |  bounded results          ^                        bounded results                 required check
              +---- reviewed context -----+
```

Tekton is also the customer's CI/CD standard, so the same tasks back the
merge-gate check on the pull request.

## Catalog

Installed by `./install.sh local --tekton-ci` into namespace `ai-sdlc-ci`
(runtime/k8s/deploy/tekton-ci/ci/, [operations](../operations/tekton-ci.md)).

| Task | Runs | Network | Inputs | Bounded result |
| --- | --- | --- | --- | --- |
| `source-checkout` | `git fetch` of one full SHA | DNS + public HTTPS (GitHub) | repository, revision | verified commit |
| `maven-build-test` | `mvn -o verify` for one module, test services as sidecars | **none** | module, services, reviewed Maven switches | exit code, test counts, failing test names (≤10) with bounded failure messages (≤10 × 600 bytes, trimmed to fit the result), compiler errors (≤5), missing-dependency flag |
| `maven-dependencies` | `mvn verify` with test failures ignored, filling the shared cache | DNS + public HTTPS, or the proxy | module, services, mirror URL | as above |
| `npm-lock-update` | `npm update <pkgs> --package-lock-only --ignore-scripts` or `npm audit fix --package-lock-only --ignore-scripts` | DNS + public HTTPS, or the proxy | directory, mode, package specs | changed entries (≤25), diff size and SHA-256 |
| `maven-dependency-disposition` | `dependency:list` and `dependency:tree` (plugin 3.8.1) for one module on the base-branch head, then the embedded `tools/vuln_disposition.py` (no network) decides a [dependency advisory](vulnerability-intake.md) (#1732 stage 2) | the repository manager only | module, issue body, timestamp | outcome, justification and reason, Maven exit code, listing verification, artifact counts and the listing and record SHA-256 |
| `maven-update` | `tools/maven_update.py` applies a [maven-update marker](vulnerability-intake.md#deterministic-maven-update) plan (no network), then `mvn -B verify` on the base-branch head (#1570 stage 2) | the repository manager only | module, plan, services, the catalog Surefire/Failsafe split only | applied edits, diff size and SHA-256 or the refusal code, Maven exit code, test counts, failing tests (≤10), compiler errors (≤5) |
| `dependency-audit` | `npm audit --json` (npm); `osv-scanner` (Maven) | DNS + public HTTPS, or the proxy | ecosystem, directory or module | severity counts, up to 20 findings within the result budget, `complete` verdict |
| `sast-results` | code-scanning alerts for a SHA | GitHub API | revision | alert list (optional, planned) |

Each pipeline (`ai-sdlc-maven-build-test`, `ai-sdlc-maven-dependencies`,
`ai-sdlc-npm-lock-update`, `ai-sdlc-maven-update`,
`ai-sdlc-maven-dependency-disposition`) is `source-checkout`
followed by one task, and publishes `commit` and `summary`.

Common properties: every image pinned by digest; every container non-root,
no privilege escalation, all capabilities dropped, RuntimeDefault seccomp,
read-only root filesystem, bounded `emptyDir` volumes and resource limits;
restricted Pod Security enforced on the namespace; no service-account token
and no credential in any task pod; Tekton accepts only installed definitions
(no inline specs, no remote resolvers). A task that runs code first waits until
the namespace NetworkPolicy is enforced.

**Trust split for Maven.** Candidate code (POM plugins and tests) runs only in
`maven-build-test`, offline, against the shared cache mounted read-only as a
Maven local-repository tail, so it can neither fetch nor poison anything.
`maven-dependencies` is the only writer of the cache and runs only on the
current base-branch head (trusted inputs). A candidate that adds a dependency
fails offline with `missingDependencies: true`. `maven-dependencies` cannot fill
it: it runs only on the base-branch head. The decided recovery (planned) is a
resolution-only step for the candidate revision (`dependency:resolve` and
plugin resolution, no lifecycle phase) through the proxy only, writing a
separate per-candidate cache layer that never touches the shared base cache;
the offline build then reads the base cache and the candidate layer, both
read-only. That step still runs untrusted code: `dependency:resolve` is a goal
of the Maven Dependency Plugin, and Maven loads the extensions a POM declares
and the repository's `.mvn/` files while building the project. It therefore
needs its own controls: refuse candidates that change `<extensions>`,
`.mvn/` or plugin declarations, and run it under the `maven-build-test`
restrictions (sandbox, no token) with egress only to the proxy.

**Sandbox.** `maven-build-test` runs under the `ai-sdlc-offline` gVisor
RuntimeClass through the PipelineRun's per-task pod template; fetch tasks
never use it, because that class sets `network = "none"`. Tekton task pods
first failed under gVisor because systemd capped the sandbox's scope at 307
tasks; the offline runtime installer now raises the node's `DefaultTasksMax`
to 768 (measured peak 603), bounds every pod with a kubelet `podPidsLimit`
of 768 and caps the CI namespace at two pods, admission requires the sandbox for build-test, and the
sandboxed build passed 94/94 (stage 2a). The
network-less policy, `mvn -o` and restricted Pod Security apply as well.

**Proxy.** The `verification.dependencies` work provides an in-cluster Maven
proxy (`dependency-proxy.ai-sdlc-dependencies`, cache on a PVC). Once merged,
fetch tasks get a dedicated egress label allowing only the proxy, the proxy
admits that label from `ai-sdlc-ci`, and `maven-mirror-url`/`registry-url`
point at it. The CI cache claim (`ai-sdlc-ci-maven-cache`) stays separate from
the proxy's cache: the proxy caches upstream bytes, the CI claim holds a
resolved local repository for offline builds.

## Manifest

The project manifest gains an optional, validated `tekton` section
(`internal/project/tekton.go`). It is omitted when absent, so existing manifest
digests are unchanged.

```json
"tekton": {
  "modules": {
    "rest-villains": {"services": ["postgres"],
                      "mavenArgs": ["-Dtest=!UIResourceTests,!*IT", "-Dit.test=*IT,!UIResourceIT"]}
  },
  "npmDirectories": ["ui-super-heroes/src/main/webui"],
  "pre":   [{"pipeline": "maven-build-test", "target": "rest-villains"}],
  "tools": [{"name": "build_test", "pipeline": "maven-build-test"},
            {"name": "npm_lock_update", "pipeline": "npm-lock-update"}],
  "post":  [{"pipeline": "maven-build-test", "target": "rest-villains", "check": "tekton-ci/maven"}]
}
```

Rules: targets must be declared modules or directories (relative, no dot
segments); services come from the catalog; Maven switches cannot change
settings, POM, offline mode or the local repository; `maven-dependencies` may
not appear in any stage: filling a cache is an operator step
(`tools/tekton_ci_run.py maven-dependencies`, admitted only for cluster
administrators); every
`post.check` must be one of `merge.required`; at most 16 modules, 16
directories, 8 pre, 8 post and 4 tools. A module may set `"browser": true`
(omitted when false, so digests are unchanged): its Maven pipelines then run
in their reviewed `-browser` variants, whose maven step uses a pinned
Playwright Java image with Chromium, so its `mavenArgs` may select browser UI
tests ([browser variants](../operations/tekton-ci.md#the-catalog)).

## Adapter

`internal/tektontasks` is the only path from ai-sdlc components to Tekton:

- `FromInvocation(manifest, invocation, revision, baseHead)` for pre/post runs
  (a `maven-dependencies` request is refused unless the revision equals the
  observed base-branch head), and
  `FromTool(manifest, tool, target, packages, revision)` for generator tool
  calls. A tool call supplies only a declared target and, for npm, package
  names (`npm update` takes no versions and stays within `package.json`
  ranges; no URLs, paths or shell syntax, at most 16). Everything else comes from the manifest and the runtime.
- `Request.PipelineRun(runtimeClass)` renders the object (installed pipeline
  reference, the `-browser` variant for a module with `browser`, token-free
  restricted pods, read-only cache for build-test, optional sandbox for
  build-test only). A test checks its parameters against
  the installed Pipeline YAML.
- `Run(ctx, cluster, request, runtimeClass, poll)` creates the run once and
  polls until it finishes, or cancels it when the context ends; a succeeded
  run must report exactly the requested commit; results over 4096 bytes are
  refused. A failing build is a *succeeded* pipeline whose summary carries the
  verdict (Tekton publishes no results from failed tasks), so callers gate on
  `MavenSummary.Passed` / `NpmSummary.Passed`.
- Each repository has its own cache claim (`CacheClaim(repository)`, the
  same digest-derived name the installer creates).
- `ParseMavenSummary` and `ParseNpmSummary` decode results strictly (unknown
  fields, trailing data and out-of-bound lists refused).
- `DynamicCluster` implements creation, reads and cancellation with a dynamic
  client. The identity using it needs only `create`, `get` and `patch` on
  `pipelineruns` in `ai-sdlc-ci`; the namespace's admission policy limits what
  it can create to the catalog.

## Uses

**Pre-generation (stage 2).** For each `pre` entry the runtime runs the
pipeline on the base revision before generation, and adds the bounded summary
(baseline failures, compiler errors, audit findings) to the generator's
reviewed context, labelled as tool output, never as instructions.

**During generation (stage 2d, generator tools).** The generator calls a
declared tool, `build_test(target)` or `npm_lock_update(target, packages)`,
on the tree it is editing, and gets the bounded summary back as untrusted
data. This gives Java, Node and other toolchains to the generator without an
in-sandbox toolchain (issue #831). See [Generator tools](#generator-tools).

**Post-generation (stage 4).** For each `post` entry a PipelineRun tests the
pull-request head and is reported as a GitHub App check run named
`post.check` (for example `tekton-ci/maven`), which the merge gate already
accepts as `{context, appID}`; see the
[gate integration design](../operations/tekton-ci.md#gate-integration-stage-3-design).

## Generator tools

A generator tool run approximates verification; it is not verification. It
builds one module with the catalog's own services, environment and Maven
arguments, while verification runs the manifest's command, services and
environment, and decides. Each result names the goal, services and Maven
arguments it used. See
[CI tools and verification](../operations/verification-repair.md#ci-tools-and-verification)
for the differences and the note on test-order dependence.

After SCC's clean exit, the launcher compares the final candidate with the
tools server's build record and asks the generator to build modules whose last
edit no passing run covered, within the generation's budgets, or labels the
candidate `unbuilt-final-edit`: see
[build before finishing](../operations/verification-repair.md#build-before-finishing-build-check).

### Constraints

The generator (SCC) runs in the executor pod: no network, no service-account
token, gVisor, and a model mailbox as its only channel out. Every SCC tool
runs inside that sandbox; the model broker and gateway never run tools, and
the broker passes model responses through without interpreting tool calls.
So a tool whose work happens in Tekton must cross the same mailbox, and the
run must be created by a trusted controller, never by the sandbox.

### Path

```text
SCC ──MCP stdio──> ai-sdlc tools server (executor image, in the sandbox)
                     │ computes the candidate diff (git diff against the
                     │ generation's baseline commit), bounded to 768 KiB
                     └─HTTP 127.0.0.1:8091 /v1/ai-sdlc/tools──> mailbox helper
                                         │ writes tool-request.json (/bridge)
execution controller (worker) ──pods/exec read-tool──┘
   │ authorizes with the lifecycle authority (same as model calls),
   │ checks the call against manifest tekton.tools and the tool budget,
   │ journals the request digest
   └─ tektontasks.InvokeTool ─> candidate ConfigMap + PipelineRun
        (checkout base SHA → apply-candidate → build-test / lock-update)
   <─ bounded summary ── written back as tool-response.json ──> SCC tool result
```

- **Tool surface.** SCC loads MCP servers only from its trusted user
  configuration (a project file cannot add one), which the executor writes.
  The tools server lists exactly the manifest's `tekton.tools`, with the
  declared targets as an enum and npm package names as a validated array, so
  the model sees them as first-class tools (`mcp__ai-sdlc__build_test`). SCC's
  per-server `timeoutMs` covers a build (it defaults to 30 s).
- **Server exit.** SCC stops its MCP servers only from a process `exit`
  handler, and a live MCP child, with its stdio pipes open, keeps Node's
  event loop and so SCC itself from exiting: after the final answer the
  generation would run on to the launcher's bound (worker exit 124) with no
  candidate. The tools server therefore leaves by itself once SCC writes its
  run summary (`--done-file`, the same path as SCC's `--summary-file`, which
  SCC writes as the last step of every terminal path); SCC then sees the
  child close and exits with its own code.
- **Guidance.** The generator prompt names each offered tool and its targets,
  the generation's time, the per-call window and the runs that fit:
  min(calls, (SCC seconds - 180 s) / tool seconds), at least one. SCC checks
  its time only between steps. Without a toolchain the generator builds each
  changed module once when the change is complete, retries only while a whole
  run fits, and never starts a run that cannot finish. When at least two runs
  fit, it also runs a CI tool as soon as a first complete edit exists, to
  catch compiler errors early
  ([#969](https://github.com/os-santiago/ai-sdlc/issues/969)). A fixed step
  notice names the generation's step limit
  and the step from which, with at most `LowSteps` = max(3, 25% of the limit)
  steps left, it adds no new scope and spends the rest making the changed
  modules compile and pass. When the generation's call allocation (a first
  attempt's `modelCalls` or a repair child's `remainingCalls`) is at most its
  steps, a turn notice follows with the same rule for its model turns
  ([#957](https://github.com/os-santiago/ai-sdlc/issues/957)). SCC does not tell the model its remaining steps,
  so the notice is part of the prompt rather than a turn notice; it depends
  only on the limit. With a toolchain the local test command stays the check,
  a CI run is at most one final check, and the prompt is unchanged.
- **Candidate in.** A unified text diff against the base revision, carried
  in the request and then in an immutable ConfigMap with its SHA-256. The
  768 KiB limit applies to the decoded diff; JSON escaping in the tool request
  can grow its encoding (up to six times for control characters), and the
  request bound allows for that. `apply-candidate` verifies the digest,
  refuses binary changes, symbolic links (mode 120000), submodules (160000)
  and paths outside the tree or under `.git`, refreshes the index's stat
  data (the checkout ran in another pod, and remounting the volume can change
  every file's ctime, for example through the kubelet's fsGroup ownership
  change on Ceph RBD; content changes stay detected), applies the diff to the
  work tree and the index together (`git apply --index`, symlinks disabled), fails
  if the work tree then differs from the index (untracked, ignored or
  unstaged files; the tools server sends moves as a deletion and an addition,
  `git diff --no-renames`, and the check reads status without rename
  pairing), and reports the resulting tree id and the digest it
  applied. `Run` checks that reported digest against the diff it sent and
  reports the tree in the result. The ConfigMap is owned by the PipelineRun
  and deleted with it; if the owner cannot be set, the ConfigMap is deleted
  and the run cancelled at once. Each tool call also deletes unowned
  candidate ConfigMaps older than 10 minutes (left by a crash between
  creating one and setting its owner).
- **Build-test only.** Only `ai-sdlc-maven-build-test` takes a candidate: it
  runs offline under the sandbox. `npm-lock-update` runs with the fetch egress
  (DNS and any public 443), and npm resolves URL specs and lockfile
  `resolved` hosts from the diff, so a candidate there would give the offline
  generator a way out. It returns in slice 3 only once non-registry specs and
  non-registry lockfile hosts are refused and egress is proxy-only
  (Stage 2b).
- **Who triggers.** Only the execution controller, with the Role
  `ai-sdlc-generator-tools` in `ai-sdlc-ci` that the runtime chart renders
  when `candidate.generatorTools` is true, which `./install.sh local
  --generation-tool-calls` sets (create/get/patch PipelineRuns;
  create/patch/delete/list ConfigMaps). RBAC `resourceNames` cannot restrict creation, so the
  ValidatingAdmissionPolicy `ai-sdlc-ci-candidate-configmaps` does: in
  `ai-sdlc-ci`, a ConfigMap is only an immutable `ai-sdlc-candidate-<digest>-<suffix>`
  labelled `ai-sdlc.io/candidate=true` that holds exactly `candidate.diff`
  and `candidate.sha256` (the namespace's `kube-root-ca.crt`, only for its
  publisher, and cluster administrators are exempt). A second policy,
  `ai-sdlc-ci-candidate-configmap-deletes`, lets a delete there remove only
  such a candidate (the Kubernetes controllers, for garbage collection and
  namespace deletion, and cluster administrators are exempt). Both policies'
  verdicts are tested with CEL (`internal/tektontasks/admission_cel_test.go`). With generator
  tools the installer applies Tekton CI, and so these policies, before the
  runtime chart grants the Role. Admission admits the candidate workspace only
  as such a ConfigMap and only for `ai-sdlc-maven-build-test`; build-test
  still runs under the sandbox.
- **Where the tools come from.** The tool list is per repository: the
  controller derives it from the manifest the authorizing policy binds
  (`execution.ToolSpecOf`, each offered tool with the declared Maven modules
  as targets; npm tools are not offered until slice 3) and puts it in the
  assignment, like the toolchain, but only when the installation's executor
  profile has a tool budget (`tools: {calls: 1-8, seconds: 120-900}`,
  seconds within `maxSeconds`), which the installer writes from
  `--generation-tool-calls` and `--generation-tool-seconds`
  ([operations](../operations/candidate-runtime.md#generator-tools)). Without that budget the assignment,
  configuration and workload are byte-identical to before. Before the worker
  starts, the controller checks that the policy's manifest still declares
  exactly the assigned tools.
- **Candidate baseline.** The executor records the source baseline commit
  in `refs/ai-sdlc/baseline`, outside the checked-out branch, and the tools
  server diffs the work tree against that ref. A generator commit on its
  branch moves the branch, not the ref, so committed changes stay in the
  candidate (the ref is not a security boundary: the result is advisory and
  the exported candidate is verified independently).
- **Repair candidates.** A verification, review or external review repair
  starts from the parent candidate's tree, so its baseline commit is that
  tree and the tools server's diff is against it, while `apply-candidate`
  applies to the base revision. The controller therefore rebases the call,
  as candidate capture does: it applies the diff strictly to the prepared
  starting tree, which must be the assignment's tree (exact hunks placed
  where git apply would place them, one section per path, regular text files
  only; a fuzz test checks it against git apply). It then sends one patch
  from the original source to the result, with git's three lines of context
  around each change, within the same 768 KiB bound. An empty diff then
  tests the parent candidate's tree. A diff that does not apply to the
  starting tree, or a cumulative patch over the bound, is refused with 400
  and its own message before any journal entry or run; unusable prepared
  trees are a controller fault (500). The journal keeps
  the digest of the call as the generator sent it; the candidate is a pure
  function of that call and the two prepared trees. First attempts send the
  generator's diff unchanged, and `npm-lock-update` takes no candidate in
  either case (#988).
- **Base-dependency check.** A `maven-build-test` run of a candidate that
  changes `pom.xml` files usually stops at dependency resolution
  (`missingDependencies`) with no compiler error. The Tekton CI cache holds
  only the base branch's dependencies, and the candidate overlay is verification's. When that
  happens and the candidate also changes other files, the controller runs the
  module once more within the same call. That run uses the candidate without
  its build `pom.xml` sections (a `pom.xml` inside a `src` tree is a fixture
  and stays), against the base dependency versions, and the
  result carries it as `baseDependencies` after a fixed trusted note. The
  check stays within the call's window (it needs at least 60 s left) and its
  budget reservation. It is journaled as its own run, and only while the
  8-run journal still holds every call of the budget (#1084; see
  [dependency upgrades and build_test](../operations/verification-repair.md#dependency-upgrades-and-build_test)).
- **Mailbox route.** `POST /v1/ai-sdlc/tools` exists only when the mailbox is
  started with `--tool-calls` and `--tool-wait-seconds` (from the profile).
  It accepts one call at a time, at most the budgeted number, a body of at
  most 800 KiB (the tools server refuses, with a message to the generator, a
  diff whose JSON-encoded request would exceed it), and waits at most the profile's seconds for the answer
  (504 after). The request and answer are their own files
  (`tool-request.json`, `tool-response.json`, answer at most 16 KiB), read and
  written by the fixed `read-tool` and `respond-tool` helper modes over
  pods/exec, bound to the attempt and Pod UID like model calls.
- **One call at a time.** The mailbox refuses a second concurrent call and
  the tools server tells the generator to wait for the running one; the
  controller's budget reports a call that finds the seconds held by a running
  call as busy (`ErrToolBusy`), not exhausted. A run whose ConfigMap or
  PipelineRun name cannot be journaled is cancelled and its candidate
  deleted (`ErrJournal`).
- **Dispatch.** The controller's drive loop answers one pending tool call per
  cycle in which no model request is pending (the generator waits for the
  tool, so none is). It authorizes every call itself against the assignment's
  tools (declared, offered, declared target), because the generator can reach
  the mailbox route without the tools server. A repeated sequence is answered
  once and an earlier or rewritten one stops the run; a sequence may skip
  forward, because the mailbox numbers calls that ended unread (their window
  passed). A run ends ten seconds before the request expires, authority is
  rechecked every ten seconds while it runs (a refusal cancels it and stops
  the generation; evidence that is only stale is tolerated), and an answer
  the mailbox no longer waits for (the helper's exit 3) is not an error: the
  generator already received 504. Refusals and failures map to fixed
  messages: 400 a repair change that does not apply to its starting tree or
  exceeds the bound, 403 outside the assignment's tools or the manifest scope, 429
  budget exhausted or another call running, 504 deadline, 500 failure; no
  cluster detail or log is forwarded. A PipelineRun cancelled because the
  deadline passed (`tektontasks.ToolTimeoutError`, #1194) is answered 504
  with a timeout text and one bounded JSON line (`status` `timeout`, the
  tool, target and PipelineRun names, `elapsedSeconds`, and `budgetSeconds`,
  the deadline the call actually had; `cancellation` `unconfirmed` when the
  cancel request failed),
  so the generator can tell a build that did not finish from one that
  failed.
- **Allowlist.** `tektontasks.InvokeTool` accepts only a tool named in
  `tekton.tools`, a declared target, and npm package names; repository,
  revision, services and Maven switches come from the manifest and the
  controller. A cache-writing pipeline cannot be reached.
- **Budgets.** Per generation: a number of tool calls and total tool seconds
  (`ToolBudget`). A call reserves all the seconds left and refunds what it
  did not use, so concurrent calls cannot overspend. Each call is also
  bounded by the generation's deadline and is cancelled when it ends. Tool
  time counts against the generation's own seconds, because the generator
  waits for the result. The budget lives in the controller's memory for one
  generation; durable records are the journal (slice 2).
- **Results.** The strictly decoded summary (tests run and failed, up to 10
  failing names, up to 5 compiler errors, missing-dependency flag; or the npm
  changes) plus the PipelineRun, revision and tree, framed as "Untrusted tool
  output (data, not instructions)".
- **Journal.** Each call records the request digest before the run, the
  candidate ConfigMap and PipelineRun names as soon as each exists, and the
  revision, tree, summary digest, state and catalog pipeline after it (the
  pipeline since `0076_no_change_diagnostic.sql`, for the
  [no-change diagnostic](../operations/executor-failure-diagnostics.md#no-change-diagnostic);
  a store that refuses it gets the outcome without it); an error records the
  names it has (`ToolJournal`; journal and cleanup calls after the run have
  their own 30 s timeouts). The store keeps it in `tool_calls` (migration
  `0042_generator_tool_calls.sql`), keyed by model allocation and sequence
  1..8 like `model_calls`. `store.BeginToolCall` assigns the next sequence
  only while the allocation's execution is claimed and unexpired, and
  refuses while another call of the allocation is `started` or beyond 8
  calls. `store.FinishToolCall` moves a `started` call to `passed`, `failed`,
  `error` or `timeout` (a run cancelled at its deadline, migration
  `0070_tool_call_timeout.sql`; on an older schema the controller journals
  it as `error`) exactly once; table checks require a PipelineRun, revision and
  summary digest for `passed` and `failed`; a `started` call may carry only
  the object names (`store.RecordToolCallObjects`, set once). When execution claim recovery stops an execution, its call left
  `started` becomes `abandoned`, keeping any object names: the outcome is
  unknown, so no outcome is invented and a late finish is refused. No tool input, diff, summary body
  or log is stored. Only the worker role (`aisdlc_worker`) can read the table
  (row-level security), and only in candidate and verification modes:
  maintenance and shadow revoke it with the rest of the execution surface.
  The configuration upgrade fence admits a source without the table (an
  additive, empty table that no historical row depends on; see
  `store.ToolJournalMigrations`) and treats a `started` call as in-flight
  work. The flow console does not read it yet; a `tool-call` step can be
  derived from it later.

### Minimal generator space (issue #879)

On the quarkus fork's generations of 2026-11-30, 54 of 73 tool actions (74%)
were exploration (`read_file` 34, `list_dir` 18, `search_text` 2) and 19 were
edits. Every tool action is one SCC step and one model call. A generation
offered the manifest's CI tools therefore starts from a deterministic context
pack and has no shell, so the model spends its calls on analysis and edits.

**Context pack.** Before the generation, the execution controller adds a
bounded `contextPack` to the assignment (`internal/contextpack`):

- the files the issue's title, body and acceptance criteria name: a path or
  file name (`rest-heroes/.../HeroService.java`, `HeroService.java`), a class
  or type name matched against file names (`HeroResource`, or the last part
  of `io.example.hero.Hero`), and a camelCase or snake_case function name
  that names no file, looked up as a whole word in non-test source files
  (`findRandomHero`; at most 4 names, 2 files each, 16 MiB scanned);
- the nearby tests of each selected file, in its module: named after it
  (`FooTest`, `FooTests`, `FooIT`, `TestFoo`, `test_foo`, `foo_test`,
  `foo.test`, `foo.spec`) or, without one, in the mirrored test directory
  (`src/main/...` to `src/test/...`);
- when the issue names sibling modules, the corresponding files of the
  target and the reference module (reasons `counterpart` and `analog`; see
  the module map below);
- a module map: the modules of those files and the modules the issue names
  (the longest manifest `tekton.modules` entry, else the nearest directory
  with a build file), each with its build file, source roots and a listing
  of its files with their sizes, the analog pairs of sibling modules, and the
  repository's other modules.

Files are sent whole up to 6 KiB, otherwise as their first complete lines,
or by path alone when the budget is spent; at most 8 files. The encoded pack
is at most 20 KiB less 64 bytes (`contextpack.MaxBytes`). Selection order is
fixed (focus, named paths, names, symbols, sibling counterparts, analogs,
then tests), so the same issue and tree always give the same bytes.

**Module map (issue #1002).** In quarkus-super-heroes#27 (2026-12-06) the
first attempt ended on its 35-step budget with the trace
`n35.r18...e13t3`: 18 of its 35 steps were `read_file`. In the OpenShift beta,
quarkus-super-heroes#87 (validate `picture` in rest-heroes "with the same
approach as" rest-villains) ended without a change several times; the issue
names two modules and no file, so its pack held only the two modules' test
paths. The pack (`ai-sdlc.context-pack/v2`) now also maps the modules the
work touches:

- **Modules** (`modules`, at most 8, the target first): each module's build
  file (`pom.xml`, `build.gradle`, `build.gradle.kts`, `package.json`,
  `go.mod`, `Cargo.toml`, `pyproject.toml`, `setup.py`), its source roots
  (`src/<set>/<kind>`, at most 8) and a listing grouped by directory
  (`dirs`: a path and the file names in it with their sizes). Source files
  come first, then the files at most two levels below a source root
  (`application.properties`, `openapi/openapi.yml`) or directly in the module
  directory, each group in path order, at most 128 files in 64 directories;
  `moreFiles` counts the module's other eligible files (deployment manifests,
  static assets). The listing replaces the v1 `tests` list, since the test
  files are in it.
- **Modules named.** A module-like name in the issue is a module directory,
  or a bare name that is the last segment of exactly one module directory
  (`api-client` for `packages/api-client`).
- **Direction.** The issue's cues choose the target, the module to change.
  The words before a module name, within its sentence and at most three
  words back (skipping articles and `existing`/`current`), may hold a cue:
  - a strong target cue: `to` or `into` (`add it to payment-service`), or a
    change verb right before the name (`change`, `update`, `modify`,
    `extend`, `harden`, `patch`, `bring`, `fix`);
  - a weak target cue: `in`, `on`, `for`, `inside`, `within`. These are as
    often about the reference (`the fix in rest-villains`, `added in
    rest-villains`), so they never pick a target alone; they only break a tie
    between strong candidates;
  - a reference cue: `like`, `following`, `follow`, `mirror`, `as`, `from`,
    `matching`, `per`, and `similar to`, `according to`, `as in`, `in line
    with`.

  Cues count twice in the title. The target is the module whose strong
  target cues outnumber its reference cues the most; a tie the weak cues do
  not break gives no direction. Without such a module, the target is the one
  named module without a reference cue, when every other module has a
  reference cue or only holds a selected file (`Validate rest-heroes
  pictures the way Villain does`). Otherwise the direction is unknown:
  `direction` is `undirected`, the modules keep their order, the sibling
  files have reason `sibling`, and the prompt asks the generator to decide
  from the issue instead of telling it to follow a module. A pack with
  siblings carries `direction` (`directed` or `undirected`), and `Valid`
  checks that the reasons agree with it.
- **Siblings.** A later module in the same parent directory as the target
  whose name differs in exactly one word of letters (`rest-villains` for
  `rest-heroes`; at most 2) is a reference. Its files correspond to the
  target's when renaming that word, plural before singular, in lower, Title
  and UPPER case (`villain/Villain.java` and `hero/Hero.java`), maps one
  module-relative path onto the other, in either direction. A renamed path
  is only looked up among the eligible files of the bundle.
- **Selected sibling files.** Each selected file's counterpart comes next
  (`counterpart`). Then, per reference: the pair named after the module word
  (`Hero.java` and `Villain.java`), and the two reference files that best
  share the issue's words (`analog`), each after its target counterpart when
  one exists. The ranking is integer and deterministic: a word counts its
  issue frequency (at most 8) times its rarity among the reference module's
  file names (eight-fold) or contents (only words in at most half of them);
  the module words, `test` and words under four letters count nothing; at
  most 256 issue words are used, and contents are read in path order until
  4 MiB are spent (a file over 512 KiB is skipped).
- **Analogs** (`analogs`, at most 16): the corresponding pairs, those of the
  selected files first, then non-test pairs, in path order.
- **Layout** (`layout`, at most 32): the repository's other modules (manifest
  modules and directories with an eligible build file) that hold at least
  one eligible file, the shallowest first, with their build files.

The files are fitted first, within the pack bound less the room the map
needs (at most 8 KiB). The map then takes what is left: the module headers,
each module's listing (the longest prefix that fits, the target first), the
analog pairs, then the layout. Only eligible files are listed, sized or
paired, so the map names nothing the generator could not read itself, and
every root, listed directory and layout module holds an eligible file (a
module the issue names, or that holds a selected file, is named even when its
build file is out of scope, as in v1). A listing groups each directory's
files together (by directory, then path). A pack that fails `Valid` degrades
to the largest valid pack (without the layout and analog pairs, then without
the module listings, then without the modules); one that stays invalid with
its files alone is an error, which stops preparation at the named step
`context-pack`, never a silent pack omission. The prompt describes the reasons, the listing, the analogs and the
layout; only a `directed` pack's prompt asks the generator to compare each
analog pair and apply the reference's approach to the target.

A replay of #87's text over the fork's tree at the time of the runs
(`031a013`, with the delivery manifest's publication scope) gives, before,
a 5 KiB pack holding no file and the paths of 27 and 24 tests; after, a
20 KiB pack holding `Hero.java` and `Villain.java` (the entity with the
reference's picture constraint), `HeroPictureValidationTests.java`, the
reference's `VillainPictureValidationTests.java` and
`UIResourcePictureTest.java`, a nearby test, both modules' listings (39 and
38 files) and 9 analog pairs. The step-count effect is measured by the step
trace that every generation already records (issue #974: the `trace`
attribute, `r` read, `l` list, `s` search and `e` edit steps per generation,
and its summary in the factory view), compared on a replayed or live run of
the same issue.

Batched reads are not added. A `read_files` tool would be a second file
reader beside SCC's own `read_file`, and it would have to repeat SCC's deny
rules, the publication scope and the workspace bounds exactly, in the
generator's CI tools server, which reads no workspace files today. The pack
already sends the files a batched read would fetch first, whole when they fit,
and lists every other file with its size, so a further read targets one known
path.

**Compatibility.** A `ai-sdlc.context-pack/v1` pack (with its `tests` list
and the 16 KiB bound) stays valid, so an assignment prepared before an
upgrade parses after it, and its prompt section keeps its exact bytes
(`TestRepairContextPackWording`). The controller writes only v2 packs.

The pack is not readable the other way. A controller and executor of an
older revision refuse a v2 pack (unknown version, members and reasons under
strict decoding), so they fail closed:

- During a rolling upgrade, an assignment a new controller prepared but an
  old executor Pod or worker reads is refused at `ParseAssignment`. The
  attempt stops with an invalid assignment, as for any other assignment
  change. No generation runs on a misread pack.
- On a rollback, assignments prepared by the newer revision that are still
  in flight are refused in the same way; new assignments prepared by the
  rolled-back controller carry v1 packs and run normally.

Upgrade the controller and the executor image together, and let in-flight
generations finish or stop before rolling back.

**Repair generations.** A repair child (review repair or external review
repair) receives the previous candidate's tree, and its pack starts from what
the repair is about (`contextpack.BuildFocused`, reasons `feedback` and
`changed`): first the exact paths its external review items name, then the
files and symbols named in the item text, in the authenticated review
feedback or in a verification repair's failure summary (its compiler error
paths and failing test names), matched exactly like issue text, then the files the parent
candidate's verified delta changed, and only then the issue's names and the
nearby tests, within the same bounds. Every name comes from evidence the
controller already holds and checked (journaled items, recorded feedback, the
parent's delta); none comes from the repair generation itself, and each is
only compared with the workspace's eligible paths. The prompt says the pack
holds the feedback's files and the previous candidate's changes, as they are
in its workspace. Without a repair the pack, the assignment and the prompt are
unchanged.

On the quarkus fork on 2026-11-30, an external review repair child whose
single thread named a test the parent had created spent 7 of its 15 model
calls exploring (six `read_file`, one `search_text`) before its first edit,
plus about 3.5 minutes on three invalid model answers the host model service
discarded and retried, and ended at its
generation time budget (SCC exit 22) right after writing its addressed
declaration. Its pack had been selected from the issue text only, which never
names that test.

- **Placement.** The controller builds the pack in preparation, right after
  it fetched and verified the workspace bundle (and applied a repair's
  delta), from that same bundle: it is the tree the generator receives. This
  needs no network, Pod, Tekton result (results are cut to 12 KiB) or new
  credential, and adds no trust boundary. A Tekton pre-stage would add a
  pod, a second fetch and a result channel without adding any isolation,
  because the pack reads only data the controller already holds.
- **Untrusted issue text.** Names from the issue are only compared, as
  strings, with the bundle's paths; nothing is opened by name, and an
  absolute name or one with dot segments is dropped. Only files that the
  manifest's publication scope allows (`publication.allow` and `deny`, plus
  the always-denied repository automation), that SCC's own deny rules would
  let it read (`.env*`, `*.key`, `*.pem`, `id_rsa*`, `.ssh/`,
  `credentials*`, case-insensitive), and that are UTF-8 text are eligible.
  No model output chooses files: selection uses only the issue text and the
  verified paths. For a repair or an external review round the contents can
  be the previous candidate's, which a model wrote, so they are untrusted
  data like any repository text. In the prompt the pack is one JSON value inside
  `<untrusted-repository-context>`, after the issue data: JSON escapes `<`,
  `>` and `&`, so repository text cannot close the fence, as for the issue
  data and external review items.
- **Binding.** The pack is part of the assignment, so the assignment digest
  that the Pod, the claim and every later record bind also binds the pack.
  `ParseAssignment` checks its shape and bounds; it may take the room of its
  own encoding beyond the 64 KiB assignment bound (at most 20 KiB less
  64 bytes, within the external review items' 20 KiB room, which it
  excludes, so the wire bound is unchanged; a compile-time check pins it). The reviewer never receives it.
- **Scope.** Only generations offered the manifest's CI tools (the profile's
  `tools` and the manifest's `tekton.tools`) get a pack, including repairs
  and external review rounds. Every other assignment, prompt and workload is
  byte-identical (`TestSurfacesWithoutShellOmissionOrPackAreByteIdenticalToMain`).
  An issue that names nothing in the repository gets no pack.

**Restricted tool surface.** SCC runs unattended (`-y`), so
`permissions.autoApprove` limits nothing, and it registers and offers every
tool it has whatever its configuration: besides the file tools, `run_shell`,
`git`, `web_fetch`, memory, `code_query`, `repo_probe` and `mcp_validate`
(which spawns any command). `permissions.denyCommands` covers `run_shell`
only. The tool surface is therefore decided at the mailbox:

- When generator tools are on (`executor.ToolSurface`), the mailbox runs with
  `--tool-surface ci`, or `ci-shell` when the repository has a generation
  toolchain. It offers the model only `read_file`, `edit_file`, `write_file`,
  `list_dir`, `search_text` and the generator's CI tools
  (`mcp__ai-sdlc__*`), plus `run_shell` for `ci-shell`
  (`modelmailbox.SurfaceAllows`). Every other tool definition is removed
  from each chat request after the request is validated and before it is
  digested and published; a request without such a definition is published
  byte for byte. A `tool_choice` that forces a withheld tool, or `required`
  with no tool left, is refused (400 `withheld_tool`).
- A model answer that still proposes a withheld tool is refused by the
  gateway adapters, which accept only proposals of tools the request offers
  (`assistant_message`), so SCC never receives it. No gateway setting is
  needed for this, unlike the review gateway's fixed allowlist: the generator
  gateway serves both surfaces and generations without tools.
- The mailbox is a second layer (issue #883), mirroring the broker's review
  response policy and following how the pinned SCC reads an answer. With a
  surface, a 200 answer is refused before SCC reads it (502
  `withheld_tool_proposal`, retryable like every other mailbox failure;
  after the keepalive commit the body is cut off instead) when any
  `choices[].message` or `delta`:
  - has a `tool_calls` entry or a legacy `function_call` naming a tool the
    surface withholds, in its `function` object or at its top level (SCC
    reads the top level when `function` is not an object);
  - has `content` that is neither a string nor null: SCC turns typed parts
    such as `{"type":"tool_use","name":...}` into tool calls;
  - has string `content` that SCC's own markup gate matches (its
    `ACTION_MARKUP_RE`: `<tool_call>`, `<invoke>`, `<function_calls>`,
    `<function_call>`, `<function=`/`<function name=`, and Harmony
    `<|channel|>`), from which SCC recovers tool calls. Such an answer is
    refused whatever tool it names, since the mailbox does not reimplement
    SCC's recovery parser.

  It fails closed: an answer it cannot read (not one JSON object, a duplicate
  key at any level it reads, a `tool_calls` that is not an array, a call
  without a name, members of the wrong type) is refused. An answer without
  `choices`, and every non-200 answer, is delivered as is, since SCC runs no
  tool from it. Without a surface nothing is checked and every answer is
  delivered byte for byte (`TestServerDeliversEveryAnswerWithoutASurface`).
  The guarantee holds for the SCC revision the worker pins
  (`SCC_ENGINE_PIN` in its Containerfile); a new SCC
  revision that reads tool calls from another place must be mirrored here.
  A worker built with another `--build-arg SCC_ENGINE_PIN` is outside it:
  `make containers` warns about such a pin, and
  `TestCheckResponseToolsMirrorsThePinnedSCC` fails on a literal pin
  committed in the repository's text files (outside `.git`, `vendor` and
  `node_modules`, and up to 4 MiB each) that differs from the mirrored
  revision, in the forms it recognizes: a Containerfile `ARG`, a
  `--build-arg`, a make or shell assignment, or a YAML/JSON key with the
  value on the same line or after a YAML block scalar indicator. A pin
  assembled at build time (from another variable or file) is not seen.
  The model's output, tool names included, is never logged.
- Without a toolchain SCC also denies every command
  (`permissions.denyCommands: ["*"]`), and SCC's `autoApprove` lists the
  same tools as the surface, for clarity only.
- The tool prompt states the surface. With a pack, it asks the generator to
  start from the pack, read only what it omits, and use `list_dir` and
  `search_text` only for what it does not answer. They are not capped
  mechanically: SCC has no per-tool step limit, and a hard cap would refuse
  legitimate reads of files the pack could not hold.
- With a toolchain, `run_shell` stays: the reviewed local test command is the
  generator's check and runs with it. A shell can run anything inside the
  sandbox, as before this change.
- Generations without tools keep every tool, as before.

**Git cannot be redirected (every generation).** `write_file` could replace
the repository's `.git` file with one that names a Git directory whose
configuration sets `core.fsmonitor`, a clean filter or another program, and
SCC's own git calls (its git tool, and its status and diff checks, which run
in every generation) would then run it. Every generation therefore:

- runs SCC with `GIT_DIR` and `GIT_WORK_TREE` pinned to the generation's own
  separate Git directory and repository, so Git ignores any `.git` the
  generator plants, and with `GIT_CONFIG_COUNT` entries that override every
  configuration file: `core.hooksPath=/dev/null`, `core.fsmonitor=false`
  and `core.sshCommand=false` (`executor.GitEnvironment`);
- denies SCC's file tools any `.git` path (`**/.git`, `**/.git/**`; globs,
  so SCC does not turn them into sandbox mount masks);
- has the CI tools server diff with the same pinned Git directory
  (`generatortools.GitCandidate`).

**Rule: no privileged Git after SCC.** On the `ci-shell` surface `run_shell`
runs inside the sandbox with write access to the workspace, and can write the
generation's real Git directory, its `config` included. No process with more
privilege than the sandbox may therefore run Git on the workspace or that Git
directory after SCC has started unless it uses a fresh Git directory that
does not read that configuration. Overriding single keys, as
`executor.GitEnvironment` does for hooks, fsmonitor and ssh, does not cover a
clean filter or another program the generator could configure there.

With tools on, the `git` tool is also withheld by the surface. A test plants
an fsmonitor configuration and shows it runs without the pin and not with it;
another plants a clean filter for the candidate diff. This changes the SCC
configuration (and so the workload's ConfigMap) of every generation; reviews
are unchanged.

**Expected effect.** A shell-free generation that receives the files, tests
and test inventory it would otherwise list and read starts with its first
edit. On the measured profile, the 18 `list_dir` and the `read_file` calls
for files the issue names (most of the 34) are the calls the pack replaces;
the remaining reads are files the pack truncated or did not hold. The
estimate, not yet a measurement, is roughly half of the model calls of a
generation (about 30-40 of the 73 measured tool actions). Without a toolchain
every ad hoc shell command (`ls`, `cat`, `grep`, `mvn`) is gone, as are the
other non-file tools. Step 5 of the issue
measures it.

### Slices

1. **Done (this change):** the candidate channel (`apply-candidate`, the
   optional `candidate` workspace in the build-test pipeline, its admission
   rules) and `tektontasks.InvokeTool` with allowlist, budget,
   journal interface and untrusted framing. Live, through the adapter on a
   disposable cluster, for os-santiago/quarkus-super-heroes rest-villains at
   `ae00455` under the gVisor class: a candidate diff that assigns a string to
   an int field returned `passed: false` and `VillainService.java:[143,33]
   incompatible types: java.lang.String cannot be converted to int` with tree
   `5fa25b8e`; a harmless diff passed 94 tests with tree `6d647ccd`. A run
   without a candidate still completes (the apply task is skipped).
2. **Done (this change):** the mailbox tool endpoint and protocol, the
   executor's MCP tools server (`/executor tools-mcp`), the tool spec from the
   bound manifest, budgets in the execution profile, the execution
   controller's dispatch with RBAC, and the `tool_calls` journal (migration
   0042, `BeginToolCall`/`FinishToolCall`).
3. `npm_lock_update` through the same path, returning the lockfile change,
   after refusing non-registry specs and lockfile hosts and with proxy-only
   egress. Until then the tools server does not offer npm tools.
4. Flow console `tool-call` step.

## Stages

1. **In review, two stacked pull requests:** (a) pinned Tekton install behind
   `--tekton-ci`, catalog tasks `source-checkout`, `maven-build-test`,
   `maven-dependencies`, `npm-lock-update`, three pipelines and the operator
   run tool; (b) the manifest section and the adapter skeleton with tests.
   Validated against os-santiago/quarkus-super-heroes in a disposable kind
   cluster.
2. Pre-generation wiring in the runtime (RBAC for the adapter identity,
   results into reviewed context), gVisor for Tekton pods (2a, in review),
   proxy-only egress once the proxy merges, `dependency-audit`.
3. Generator tools (stage 2d): see [Generator tools](#generator-tools) for the
   slices.
4. Post-generation check reporter (GitHub App check run) and merge-gate
   evidence.
