# Model gateway adapters and startup benchmark

The worker (which runs SCC) and the verifier never talk to a model provider
directly. Each pod runs a `model-gateway` sidecar on `127.0.0.1:8787` that
serves one authenticated, bounded, OpenAI-style chat-completions contract
(`runtime/k8s/tools/codexcli_openai_wrapper.py`: request validation, tool-name
allowlist, bounded assistant message). The backend behind it is one
installation-selected **adapter**, so AI-SDLC stays decoupled from any single
AI service.

| `modelGateway.adapter` | Backend | Typical services |
|---|---|---|
| `agent-cli` (default) | A local agent CLI acting only as a completion model | Codex CLI (`codex_gateway.py`) |
| `openai` | `POST .../chat/completions` (`/v1/chat/completions`, or under a prefix such as `/oai/v1/chat/completions`) | llama.cpp, vLLM, Ollama, LM Studio, LiteLLM, hosted OpenAI-compatible APIs |
| `anthropic` | `POST .../messages` (Messages API, `/v1/messages` or under a prefix) | Anthropic API or a compatible proxy |

Adapters never execute tools. They receive only validated messages and tool
schemas, and their answers are normalized by the shared contract: unknown
tools, non-object arguments, oversized replies, redirects and unknown content
blocks fail closed, and so do truncated answers (`finish_reason: length`,
`stop_reason: max_tokens`). Inline `<think>` blocks are removed. One total
deadline covers each upstream call, including a slowly dripped body. Sampling controls
(`temperature`, `tool_choice`) are typed and bounded before any backend sees
them. An installation whose model refuses `temperature` sets
`omitSamplingParameters` (`AI_SDLC_MODEL_UPSTREAM_OMIT_SAMPLING=true`): the
adapters then never send it, for real calls and the startup benchmark alike,
and the installer's probe omits it too (`upstream_policy.SAMPLING_PARAMETERS`).

Proposed `edit_file` patches also get their hunk counts recomputed from the
hunk bodies (see [Edit-patch hunk counts](#edit-patch-hunk-counts)).

The `openai` adapter streams from its upstream and stops a degenerate answer
(one character or a short unit repeated) as soon as it starts, with one bounded
retry (see [Streaming and the degenerate-output guard](#streaming-and-the-degenerate-output-guard)).
The gateway also attempts a completion again, with a bounded backoff, after a
transient upstream failure, inside the same call (see
[Transient upstream failures](#transient-upstream-failures)), and never sends
an upstream body larger than the upstream accepts (see
[Upstream request limits](#upstream-request-limits)).

Adding another provider means adding one `Adapter` subclass to
`runtime/k8s/tools/model_adapters.py` (`ADAPTERS`) and the enum value to the
chart schema. The worker, the verifier and the contract do not change.

## Local development without a model service

AI-SDLC only consumes a model-as-a-service. To simulate one on a developer host
with a local agent CLI, see `tools/local_model_service/README.md`. The
installation keeps using the `openai` adapter against that endpoint, and no CLI
enters the cluster.

## Choosing the model service at installation

For a team connecting its own endpoint, start with
[Bring your own model endpoint](bring-your-own-model.md): requirements,
providers, credentials, egress and troubleshooting in one place. This section
holds the details.

A local candidate or verification installation can select an OpenAI-compatible
model service directly:

```bash
./install.sh local ... --model-upstream path/to/upstream.json
```

The document is the same reviewed upstream document as the
[model-upstream runtime upgrade](model-upstream-upgrade.md) and is validated
the same way: one completions endpoint (plain HTTP to a private address, or
HTTPS to a DNS name; see below), bounded `seconds`, and the per-call windows
`callSeconds` (executor) and `reviewCallSeconds` (reviewer). With an upstream, the generation
budget allows one model call per SCC step (24 calls and 6 MiB of reserved output
by default, 32 calls and 8 MiB with `--generation-steps 32`, both with 4 MiB of
input; 48 calls, 12 MiB and 6 MiB of input with `--generation-steps 48`; up to 64 calls, 16 MiB
and 8 MiB of input with `--generation-steps 64`). The flag is
chosen once: reconciling the installation with a different (or no) upstream is
refused, and a change goes through a reviewed runtime transition.
`./install.sh local` does not require `--codex-auth-file` with `--model-upstream`.
The prepared (Konflux) configuration path (`--configure-prepared`) still requires
the Codex authentication document. An existing Codex
Secret from an earlier installation is kept, and a given file is still imported,
but the `openai` adapter never mounts it.

### Model upstream availability

A configured upstream that does not answer (a retired backing model, a
stopped relay, a wrong port) makes every gateway fail its startup benchmark
(below). Before issue #1103 that surfaced only when `helm upgrade --wait`
timed out, 25 minutes later. Three read-only checks now name it as
`model-upstream-unavailable`:

1. **Preflight.** `./install.sh local` with `--model-upstream` sends two
   bounded completion requests from the host to the upstream before it creates or
   changes the cluster, any Secret or the chart. The first uses the shape
   of the benchmark's minimal call: one user message, `max_tokens` 1,
   temperature 0, the document's `model`, no streaming. The second is the
   benchmark's first tool call as the gateway sends it: streamed with
   `stream_options.include_usage`, the `read_file` tool, `max_tokens` 128.
   Both share one window of 30
   seconds (or the document's `seconds`, if shorter), a total deadline that
   also cuts a body dripped slowly; a slow model that answers the streamed
   call only near the deadline is refused where the first request alone
   passed.

   *Bounded retry (#1696).* A probe that times out or loses its connection
   (`timeout`, `connection-failed`) is attempted again inside the same
   window, up to 3 attempts. Every attempt except the last stops waiting for an
   upstream that has sent nothing 10 seconds before the window ends, so the
   next one has room; when that would leave an attempt less than 5 seconds
   (a document `seconds` under 15), there is one attempt with the whole
   window. As soon as any response arrives (the status line of either
   request, a 200 or an error), the attempt keeps the whole window, so a
   slow but answering model passes as it did before this retry. A
   retry waits 1 second, then 2, and starts only while at least 5 seconds of
   the window remain after the wait. The last attempt ends at the window, so
   the probe never runs longer than 30 seconds (or the document's
   `seconds`). The trade-off: with the default window, an upstream that
   sends no response at all for 20 seconds is attempted once more in the
   remaining window instead of being waited for, and is refused if that
   attempt also gets no answer; only a lost connection,
   which fails fast, can use all 3 attempts. Every other class (an
   HTTP answer, whose 429 and 5xx keep their own transient retry described
   below, a refused connection, a name that does not resolve, TLS, an
   invalid answer) is refused at once. When more than one attempt ran, the
   refusal and `modelUpstreamProbe` list each attempt's outcome and seconds
   in order, for example `timeout (2 attempts: timeout 20.0 s, timeout
   8.9 s)`, and `seconds` is the last attempt's. `./install.sh plan` reports
   the attempt bound as `attempts`.

   Like the gateway, the probe
   uses no proxy and follows no redirect. HTTPS is verified against the host's
   system trust store. Only an HTTP 200 or 202 answer with a `choices` list passes
   (202: some OpenAI-compatible providers answer a complete completion with it,
   [#1829](https://github.com/os-santiago/ai-sdlc/issues/1829)); any other
   status, 204 and 206 included, is `http-status`, decided from the status
   line before any body is read. A buffered 202 answer must also be an
   assistant message with a final `finish_reason`: `stop` or `tool_calls`,
   and `length` on the first request only (the benchmark's one-token latency
   call; its tool call is not truncated). A streamed 202 must name a final
   `finish_reason` other than `length`, and each of its events must hold at
   most one choice, index 0, with an assistant delta, as the gateway reads
   every chunk. Anything else is
   `invalid-response`. A reachable result reports the second request's
   status as `httpStatus`.
   Anything else refuses the installation, for example:

   ```text
   Installation failed: Model upstream unavailable (model-upstream-unavailable): http-status: HTTP 502: model ... retired ...;
   the model gateways would fail their startup benchmark and the rollout would time out. ...
   ```

   The error class is one of `http-status` (with the status and the upstream's
   own error message, at most 160 characters, token-like words redacted),
   `streaming-unsupported`, `tool-calls-unsupported`, `parameter-unsupported`
   (a refusal of either request is classified the same way: a 400 naming
   `stream`, `max_tokens` or tool choice),
   `timeout`, `connection-refused`, `name-resolution`, `tls`,
   `connection-failed` or `invalid-response`. Redaction covers bearer and
   basic tokens, JWTs, URL userinfo, `key`/`token`/`secret`/`password`/`authorization`
   values (also in query strings) and common provider key shapes. The request and response
   bodies, headers and the credential are never printed. A reachable upstream
   is recorded as `modelUpstreamProbe` in the installation report and on
   standard error.

   *Credentials.* The probe sends a bearer token only when you pass
   `--model-credential-file` to this run. When the document names the
   installed `ai-sdlc-model-upstream-credential` Secret and no file is
   given, the token exists only in the cluster. The installer never reads it,
   so the probe is skipped with the warning reason
   `model-upstream-credential-unavailable`.

   *Air-gapped or segmented hosts.* The probe runs on the host, which may not
   reach an upstream that the cluster can, or the reverse. When the host
   cannot reach it, pass `--skip-model-probe`; the installation then
   continues as before (the report records `probe-skipped-by-operator`).
   `./install.sh plan` sends no request. With `--model-upstream` it reports
   what `local` will do as `modelUpstream`: `probe: before-chart` (with its
   window and attempt bound, and `credential: model-credential-file` when the document names the
   credential Secret) or `probe: skipped`.

2. **Gateway exit reason.** When its five benchmark attempts fail, the gateway
   writes one line to its termination message before it exits. The line is
   `model-upstream-unavailable: model unavailable (upstream HTTP 502) after 5
   startup benchmark attempts` when the model could not be called, and
   `model-benchmark-failed: <reason> ...` otherwise (too slow, or no valid tool
   call). The upstream class is `upstream HTTP <status>`, `upstream timeout`,
   `upstream connection failed` or `invalid upstream answer`. It never contains
   request or response content. Each `model-benchmark-failed` log event
   carries the same class as `upstream`. The chart sets
   `terminationMessagePolicy: FallbackToLogsOnError` on both gateway
   containers, so a gateway image without this line still shows its last
   benchmark events. `kubectl describe pod` shows the line under the
   `model-gateway` container's last state.

3. **Rollout failure report.** When `helm upgrade --wait` or a `kubectl rollout
   status` fails, the installer reads `kubectl get pods -n ai-sdlc-runtime`
   (read-only) and prints each container that is not ready, with its waiting
   reason, restarts, and last termination reason and exit code. For a
   gateway it also prints the termination line. When a gateway names a
   benchmark reason and is not ready now (a gateway that recovered is shown
   but never named as the cause), the installation fails with `Rollout failed
   (model-upstream-unavailable)` (or `model-benchmark-failed`) instead of only
   Helm's `context deadline exceeded`. Other containers' termination messages
   are never printed.

   *Fail fast (#1125).* While `helm upgrade --wait` runs, the installer reads
   the same pod list every 10 seconds (read-only). When a gateway that is not
   ready has terminated with `model-upstream-unavailable` after the wait
   started, it interrupts Helm like Ctrl-C (Helm records the release as
   failed, so the rerun upgrades it normally) and prints the same report at
   once, with `Rollout failed (model-upstream-unavailable)`, instead of
   waiting for the rollout deadline. Only a gateway container instance that
   both started and terminated after the wait started counts: on a rerun
   after the fix, a pod of the earlier rollout that started its benchmark
   against the old upstream and fails during the wait never stops it.
   `model-benchmark-failed` still waits: a slow model can pass a later
   attempt.

   If Helm does not exit within 60 seconds of the interrupt, it is killed,
   and the installer says so. A killed Helm can leave the release
   `pending-upgrade` (or `pending-install` on a first install), and the
   rerun then fails with `another operation (install/upgrade/rollback) is in
   progress`. Recover with the installation's own kubeconfig, then rerun the
   same command:

   ```bash
   KUBE="--kubeconfig ~/.local/state/ai-sdlc/CLUSTER/kubeconfig --kube-context kind-CLUSTER -n ai-sdlc-runtime"
   helm $KUBE history ai-sdlc                 # find the last "deployed" revision
   helm $KUBE rollback ai-sdlc REVISION       # pending-upgrade: back to that revision
   helm $KUBE uninstall ai-sdlc               # pending-install only (no deployed revision yet)
   ```

For a model service on this host's kind bridge (the `local-bridge` preset),
the installer also checks that the bridge interface is up before the probe
(`model-bridge-network-down`) and that the service admits the new kind node
addresses before the chart (`model-bridge-client-denied`); see
[local model bridge](../quickstart.md#local-model-bridge).

The doctor's `model-upstream` check reads the same pod state, and it can probe
from the host on request. See [Installation doctor](doctor.md#model-upstream).

### Two endpoint forms

| Form | `url` | `cidr` | `port` | Egress opened |
|---|---|---|---|---|
| Private HTTP | `http://<literal RFC 1918/ULA address>:<port>/PATH/chat/completions` | that address as `/32` (or `/128`) | the URL's port | that address and port only |
| HTTPS (#918) | `https://<fully qualified DNS name>/PATH/chat/completions` (`:443` optional) | `""`, one RFC 1918/ULA address as `/32` (or `/128`), or a list of up to 8 distinct private addresses or networks (IPv4 `/24` or narrower, IPv6 `/120` or narrower, canonical form; #1603) | `443` | `""`: none added, the chart's existing public TCP 443 rule applies; addresses: each on 443 (`modelGateway.upstream.cidrs` for a list) |

`PATH` is empty or up to 8 segments of letters, digits and `. _ ~ -` (no
empty, `.` or `..` segment, no percent-encoding), so `/v1/chat/completions`
and a provider's `/oai/v1/chat/completions` are both accepted
(`upstream_policy.endpoint_path`, the one rule of the installer, its probe
and the gateways). Both forms refuse credentials in the URL, a query string,
a fragment and any path that does not end in `/chat/completions`. Plain HTTP to a DNS name is refused, because nothing would
authenticate the host that DNS returns. The HTTPS host must be a lowercase
fully qualified name (at least two labels and an alphabetic top-level label; not
an IP literal), and only port 443 is accepted, so the public egress rule
needs no change.

### HTTPS model services

Example document for a hosted or self-hosted OpenAI-compatible service:

```json
{"adapter": "openai", "url": "https://models.example.com/v1/chat/completions", "model": "your-model",
 "cidr": "", "port": 443, "seconds": 300, "directAnswers": false,
 "callSeconds": 330, "reviewCallSeconds": 170, "credentialSecret": ""}
```

Pass the bearer token in a file:

```bash
./install.sh local ... --model-upstream upstream.json --model-credential-file ~/.config/model-token
```

The installer reads one printable ASCII token (no spaces, at most 4096 bytes;
one trailing line break is ignored) and stores it in the installer-owned Opaque
Secret `ai-sdlc-model-upstream-credential` (key `credential`, annotated with the
cluster UID). It then sets `modelGateway.upstream.credentialSecret` to that name.
The token is never printed or logged, and never passed on a command line: it
reaches the API server only on standard input. Later runs with the same file
change nothing. A different file is refused unless you add
`--refresh-model-credential`, which replaces the value and rolls the gateways.
A later run without the file keeps the installed Secret only if the document
names it (`"credentialSecret": "ai-sdlc-model-upstream-credential"`). Any other
Secret name is refused at installation. A run whose document leaves
`credentialSecret` empty, without the file, while the Secret exists, prints a
warning: the gateways then stop sending the token (the Secret is kept). The flag is accepted only with
`--model-upstream` by `./install.sh local` with the candidate or verification
profile, and not with `--configure-prepared`.

**Security posture (maintainer decision, #918).** The gateway resolves the name
through cluster DNS and verifies the server certificate against its image's
system trust store, with redirects refused. DNS is trusted to return the
service. TLS still authenticates the host, so a wrong answer fails closed
instead of receiving the token. With `cidr` empty, the upstream must resolve to a
public address: the public 443 rule excludes private, loopback, link-local and
CGNAT ranges. A name that resolves to a private address (for example an internal
gateway with a certificate from a public CA) needs that address in `cidr`, and
a name behind load-balanced DNS needs every address it resolves to, as a list:
an address the egress policy drops makes each connection wait out its connect
timeout before the next address. The installer's preflight resolves the name
from its host and warns about answers outside the list
(`model-upstream-egress-mismatch`), or stops when none is inside. A private
CA is declared with `--model-upstream-ca-file`
([Private CA](bring-your-own-model.md#private-ca-internal-endpoints)).

To publish the local agent-CLI model service this way for a remote cluster
(the `remote-bridge` preset, Caddy with ACME or a tunnel), see
[Expose the local model service to a remote cluster](remote-model-bridge.md).

### Host relay alternative

If the service cannot be reached over HTTPS from the cluster (a private CA, a
non-443 port, an IP-only service, or a site that allowlists one host), run a
relay on the host and use the private HTTP form. The relay listens on the kind
bridge address (for example `10.89.0.1`), and the document names that address
and port. The relay keeps the upstream TLS and the credential on the host. For
example, the [local model service](../../tools/local_model_service/README.md)
accepts gateways by client address and calls the hosted model itself. A plain
TCP forwarder works only when the service itself speaks plain HTTP; the token
then travels as `credentialSecret`. For an HTTPS service (a private CA or a
port such as 8443), the relay must open the TLS connection to the service
itself, because the gateway sends plain HTTP to the relay.
Plain HTTP encrypts neither the token nor the requests, so keep the relay on an
isolated link such as the kind bridge.

## Configuration

```yaml
modelGateway:
  adapter: openai
  upstream:
    url: http://10.89.0.1:18080/v1/chat/completions  # fixed; https to a DNS name on 443, or http to a literal RFC 1918/ULA address
    model: gemma-4-26b-a4b                           # fixed alias sent upstream
    cidr: 10.89.0.1/32                               # the only added egress (worker and verifier); "" for public HTTPS
    port: 18080
    seconds: 300                                     # ceiling for one upstream call (30-570)
    credentialSecret: ""                             # optional Secret with key "credential"
    directAnswers: true                              # llama.cpp/vLLM: chat_template_kwargs.enable_thinking=false
    # maxRequestBytes: 131072                        # optional: the upstream's largest request body (32768-16777216)
  benchmark:
    promptTokens: 16384      # worker planning envelope: the largest prompt one SCC step may need
    completionTokens: 4096   # and the largest answer: the generator profile's maxTokens
  reviewBenchmark:           # verifier envelope: large candidates, short verdicts
    promptTokens: 16384
    completionTokens: 1024
```

`anthropic` requires `credentialSecret`. The credential is mounted read-only
into the gateway only, and is sent only as the provider's authentication header
(`Authorization: Bearer` for `openai`, `x-api-key` for `anthropic`). The
default (`agent-cli`) renders byte-identically to earlier charts.

## Review tool allowlist

SCC offers the model every tool it registers (`read_file`, `write_file`,
`edit_file`, `list_dir`, `search_text`, `run_shell`, `web_fetch`, `memory_read`,
`memory_write`, `git`, `code_query`, `mcp_validate`, `repo_probe`) and has no
setting to limit that list. The reviewer's SCC configuration only auto-approves
the four read-only tools and denies commands, but a model that is offered
`run_shell` may still call it, and the broker's strict
[review response policy](review-model-guard.md) then rejects the whole review
(`response-policy`). This was observed with a local Qwen3-Coder upstream.

The verifier's review gateway therefore narrows the tools before the model sees
them. With independent review enabled and `review.narrowModelTools: true`, the
chart sets one environment variable on the verifier's `model-gateway` container
only:

```yaml
- {name: AI_SDLC_MODEL_GATEWAY_TOOLS, value: "read_file,list_dir,search_text,code_query"}
```

The list is fixed in the chart, not a free value: it is exactly the set the
review response policy (`modelbroker.reviewArguments`) and the reviewer's SCC
`autoApprove` accept, and a Go test fails if the three diverge. The worker
(generation) gateway never receives it. For each completion request the gateway
(`narrow_tools` in `codexcli_openai_wrapper.py`, used by both `model_gateway.py`
and `codex_gateway.py`):

- validates the request with the shared contract first, so a malformed `tools`
  array is refused (400) exactly as before;
- removes every tool definition whose name is not in the allowlist, keeping the
  remaining definitions byte for byte and in their original order, and never
  adds one;
- refuses (400, before any upstream call) a `tool_choice` that names a removed
  tool, or `required` when no tool remains; `auto` and `none` pass unchanged;
- then hands the narrowed request to the adapter, whose answer contract treats a
  proposal for a removed tool as an unknown tool (fail closed).

Without the variable the gateway is unchanged. A present but empty, malformed or
repeated list refuses to start. With an upstream adapter (`openai`,
`anthropic`), the gateway logs `{"event": "model-gateway-tools", "allowed":
[...]}` at startup, and each `model-call` event carries `"toolsWithheld": N`
(the number of definitions the model did not see; tool names are never
logged). The bundled agent-cli gateway narrows the same way but emits neither
event. Narrowing needs a gateway image that contains this change; the chart and
the image lock come from the same revision.

The broker's evidence still binds the request it sent to the gateway (the SCC
request, with every tool), not the narrowed upstream payload: the journal's
`request_digest` is computed over the mailbox payload before the provider call,
and nothing in the broker digests or compares what the gateway forwards. The
narrowing happens at the model boundary and only removes offered tools, so the
model saw a subset of the recorded tool list. The response policy is unchanged:
a call to any other tool is still rejected (defence in depth).

**Installation and upgrades.** `./install.sh local` sets
`review.narrowModelTools: true` for every installation with independent review.
Installations recorded before this setting omit it and render byte-identically
with the new chart, so the closed-delta upgrade tools (model-upstream switch,
release refresh, reviewer image and the others that re-render recorded values
and require identical documents) keep accepting them and keep the recorded value
unchanged; none of them enables the setting, because each is defined as a
closed configuration transition. An ordinary `./install.sh local`
reconciliation with independent review applies the installer's current desired
values and so enables it (the verifier rolls out once); until then an older
installation offers the reviewer every SCC tool, and the response policy still
rejects any call outside the four.

## Startup benchmark

Upstream adapters benchmark the model before the gateway reports ready:

1. **Tool call**: the model must propose a valid `read_file` call through the
   contract (functional readiness, not only reachability).
2. **Prefill**: a ~1,800-token prompt with a 1-token answer gives prompt
   tokens/second. Each run starts with a fresh nonce so prompt caches cannot
   inflate it, and the slower of two runs is used.
3. **Generation**: a bounded answer gives completion tokens/second, net of its
   own prompt time.

The per-call timeout is derived for the planning envelope:

```text
timeout = ceil(1.5 * (promptTokens/prefillRate + completionTokens/generationRate)) + 5   (minimum 30 s)
```

With `--model-upstream`, the installer sets the worker envelope's
`completionTokens` to the generator's answer-token bound
(`--generation-answer-tokens`, 4096 by default and at most 8192), so the derived
timeout covers the longest answer the profile admits. Runtime transitions carry
the recorded bound and its envelope unchanged. The verifier envelope stays at
1,024.

If the derived timeout exceeds `upstream.seconds`, or no valid tool call is
proposed, the benchmark fails. Attempts are retried with randomized backoff,
so gateways sharing one upstream stop measuring each other's load. After
five attempts the gateway exits, and the
restarting container is the signal. Its termination message names the reason
(`model-upstream-unavailable` or `model-benchmark-failed`; see
[Model upstream availability](#model-upstream-availability)). Until it passes, `/readyz` returns 503 and
completions return 503. The worker checks `/readyz` before every claim, so no
work is claimed against an unmeasured model. Adapters that do not report token
usage are bounded by their measured tool-call latency instead.

The derived timeout admits the model: the gateway serves it at the
authenticated `GET /v1/gateway/profile` (`{"timeoutSeconds": N}`). Each real
call runs up to the ceiling (`upstream.seconds`), never longer than the
broker that sent it will wait (its `X-AI-SDLC-Call-Seconds`); the call's
`model-call` event records that budget as `budgetSeconds`. With
`AI_SDLC_MODEL_GATEWAY_PROFILE=benchmark` (rendered for the worker in upstream
mode), the worker bounds each model call by `N + 30` seconds. It refuses to
claim work if the profile is missing or above its own ceiling
(`upstream.seconds + 30`, at most 600). The verifier keeps that ceiling, which
is never below its gateway's derived timeout.

The full measured profile is logged once as a `model-benchmark` JSON event.
Beside the profile, the event names the per-call timeout calls actually get
(`enforcedSeconds`, issue #1650): the ceiling, cut to the calling profile's
per-call window when the chart names it (`AI_SDLC_MODEL_CALL_WINDOW_SECONDS`,
`callWindowSeconds` in the event: the executor profile's `callSeconds` for the
worker's gateway, the reviewer profile's for the review gateway). Before it,
the review gateway logged only the derived admission timeout (31 s in one
installation) while its calls ran on about 157 s. The broker's own margins
cut each call a little below `enforcedSeconds`; `budgetSeconds` in each
`model-call` event is the exact value. The profile:

```json
{"adapter": "openai", "model": "gemma-4-26b-a4b", "toolCall": true, "toolCallSeconds": 0.961,
 "promptTokensPerSecond": 454.9, "completionTokensPerSecond": 37.1,
 "derivedSeconds": 225, "timeoutSeconds": 225, "ceilingSeconds": 300}
```

The example above is the measurement against a local llama.cpp server running
Gemma 4 26B-A4B (64k context) on 2026-11-19.

## Edit-patch hunk counts

SCC's `edit_file` takes a unified diff and parses it strictly (jsdiff
`parsePatch` plus an exact `@@ -start,count +start,count @@` check). The two
counts in each hunk header are redundant: they are fully determined by the hunk
body, yet local models often get them wrong. In evaluation batteries 20 and 21
a local Qwen3-Coder declared `@@ -390,3 +390,8 @@` for a hunk of 9 context and
9 added lines; SCC refused the call, and the model's fallback (rewriting the
whole file) exceeded the 4,096-token answer bound and stopped the attempt.

The gateway therefore applies one deterministic normalization to every
adapter's answer (`recount_edit_patches` in `model_adapters.py`), before it
returns the answer and so before the broker digests, stores or hands it off:
for each tool call named exactly `edit_file` whose JSON arguments hold a string
`patch`, each hunk header's two counts are recomputed from its body. Context
lines (a space prefix, or a bare empty line, a common omission) count on both
sides, `-` lines on the old side, `+` lines on the new side, and
`\ No newline at end of file` on neither. Blank lines that end a hunk are
counted only when the declared counts already include them, because the
parser otherwise skips them. Only the counts change: start values, the
optional section text after `@@`, every body and file-header line, and every
other argument key and value stay the same. A repaired call's arguments are
re-serialized as JSON with the same keys in the same order.

It does nothing, leaving the arguments byte for byte unchanged, when the
declared counts are already consistent, or when anything is ambiguous: no
hunk, a line starting with `@@` that is not a well-formed header (SCC's own
header form, starts and counts of at most nine digits), a body line with an
unknown prefix or an unknown backslash line, a hunk with no counted line, more
than one file, a carriage return, more than 512 hunks, a patch or argument over
32 KiB, a recount that would turn a side empty or non-empty (which would change
the meaning of its start), or a non-zero count at start 0. SCC then refuses or
applies the patch exactly as before. The work is one linear pass per call.

The normalization never alters what the edit does: SCC still matches every
context and removed line against the file and refuses a patch that does not
match. It only lets a correct edit with wrong bookkeeping reach that check.
Each repair is visible in the `model-call` event as `editPatchesRecounted`;
patch content is never logged.

## Streaming and the degenerate-output guard

On an integrated GPU, a local llama.cpp server intermittently turned an
answer into one repeated character (`?`) until `max_tokens`: 8,192 tokens in
524 s in evaluation battery 22. The same request was correct on the CPU and
usually correct when sent again
([evidence](../evidence/2026-11-24-local-model-gpu-instability.md)). Without
streaming, the gateway waited for the whole answer before refusing it as
`truncated`, and the attempt stopped. Other models can loop the same way.

The `openai` adapter therefore requests `stream: true` with
`stream_options: {"include_usage": true}` and reads the server-sent events
(`data:` lines ending with `data: [DONE]`; comments such as keep-alive pings
are skipped). It assembles exactly what the non-streaming answer held: the
content, each tool call by `index` (id, name and arguments; string fields
concatenate, as the OpenAI SDKs accumulate them), the last `finish_reason` and
the last `usage` object. Without usage (a server that ignores
`include_usage`), token counts are estimated, as before. The assembled answer
then goes through the same checks as a non-streaming one: truncation refusal,
`assistant_message` bounds and the hunk-count repair. A server that ignores
`stream` and answers `application/json` is read as before, without the guard.
The local model-service simulator (`tools/local_model_service`) answers a
streamed request with the same answer framed as events.
The gateway's own answer to its caller is unchanged and never streamed.

Streaming adds bounds of its own: 8 MiB of raw events (an 8,192-token answer
streams about 2.1 MB from llama.cpp), 256 KiB per event line, 256 KiB of
assembled text and at most 8 tool-call indices. A mid-stream error event is a
`backend` failure, and so is a stream without a finish reason, even one that
ends with `[DONE]`: like a non-streaming answer, only a reported finish
completes it. Events follow the SSE format: the `data:` lines
of an event (LF or CRLF line ends) join with a line feed up to the blank line
that ends it, or up to the end of the stream, and the whole event is then
parsed as one JSON chunk. Comments, other fields and events without data are
skipped. Each line and each event are bounded by 256 KiB (`oversized`). Lines
ended by a bare CR alone are not split, so such a stream fails closed
(`invalid`, or `oversized`). Reasoning deltas (`reasoning_content` from
llama.cpp, `reasoning` from vLLM) are watched by the guard and never returned.
A lone surrogate in a delta is judged by the same message check as in a JSON
answer, with the same outcome.

While the answer streams, a guard watches the end of each generated text
separately: the content, any reasoning text, and each tool call's arguments.
A text is **degenerate** when it ends with:

| Pattern | Bound |
|---|---|
| One non-whitespace character repeated: an ASCII letter or digit | 512 characters |
| One separator character repeated (`-=#*/_~.+\|` and box drawing such as `─═│║┄┈`) | 1,024 characters |
| Any other non-whitespace character repeated (for example `?`) | 256 characters |
| A unit of 2–4 characters (not only whitespace) repeated, with no line break | the last 1,024 characters |

Code and data repeat, so the bounds sit above what one line of source
plausibly holds:

- **A line break clears both checks.** A raw newline counts, and so does the
  `\n` escape inside JSON tool arguments. A separator line of any length that
  ends with a newline never accumulates, and a run of repeated lines is never
  flagged.
- **Letters and digits get 512.** One-line data literals repeat them: base64
  of zero bytes (`AAAA…`; 192 zero bytes are 256 characters), hex of zeros or
  `ff`, or a written-out `"a" * 256`. Below 512 these pass: base64 of up to 383
  zero bytes, hex of up to 255 bytes. The cost is detection time for a letter
  loop. The `G` loop observed on the GPU (one character per token) is stopped
  after 512 tokens instead of 256, about 8 s more at 30 tokens/s, against 8,192
  tokens and minutes uncaught. The observed `?` loop keeps the 256 bound.
- **Separators get 1,024.** These are runs of `-`, `=`, `#`, `*`, `/`, `_`,
  `~`, `.`, `+` or `|`, and the Unicode box-drawing block. Comment rules,
  banners and box-drawn tables are usually 80–120 characters, and a
  1,024-character rule with no line break is not plausible source.
- **Units get 1,024.** Minified literals repeat 2–4 character units: `0,` in
  a list of up to 512 zeros, or `|---` in a markdown table rule of up to 256
  columns. A 2–4 character loop is stopped a few seconds later than with a
  512-character window.
- **Whitespace is never flagged.** Runs of spaces, tabs or newlines, and units
  made only of whitespace, repeat legitimately in indentation and alignment.
- **Units are 2–4 characters.** A longer period (`abcde`) or repeated words
  are not checked. The guard targets token-level corruption, not a model that
  repeats sentences.

Still flagged, by design: a single line holding at least 512 of the same letter
or digit, 256 of another symbol, or 1,024 characters of one 2–4 character
unit. Base64 of 384 or more zero bytes on one line is the most plausible
legitimate case. Such an answer fails as `degenerate` after its one retry.

The check is a constant amount of work per streamed delta (a bounded
1,024-character tail per text).

On detection the gateway shuts the upstream connection down. llama.cpp's
server cancels the generation when its client disconnects: the streaming
response polls the connection between results and cancels the task when it
is closed (`server_response_reader::stop`), unless the request opted into a
resumable stream session (`X-Conversation-Id`), which the gateway never sends.
Other servers may keep generating until their own bound.

The gateway then sends the same request once more, if at least 10 s of the
call's budget remain. The budget is the per-call `seconds`, already bounded by
the broker's `X-AI-SDLC-Call-Seconds`, and one deadline covers both attempts.
A second degenerate answer, or a first one with no budget left for a retry,
fails the call with reason `degenerate`. The guard retries only this detected
corruption. Apart from one retry of a
[transient upstream failure](#transient-upstream-failures), every other
failure, including `truncated`, is returned at once: retrying it is the
broker's decision.

## Transient upstream failures

A model provider sometimes fails one request and serves the next: a reset
connection, a gateway error, a restarting server, or, in the local evaluation
simulator, an invalid turn answered with `502` and excess concurrency refused
at once with `429` ("local model service busy"), or a model bridge that is
unreachable for a few tens of seconds while its host reloads a firewall. One
such failure used to end the work item, although most of the call's budget
remained; a single immediate retry did not help either, because a refused
connection fails each attempt in milliseconds (issue #1550: a 40 s bridge
outage spent both attempts in 2.6 s with about 250 s of budget left), and a
fixed count of retries did not either: a token-paced provider answers a burst
with `429` and a `Retry-After` of 1-3 s while it really needs about 10-15 s,
so five retries were spent in about 5 s and ended the generation attempt with
most of its time left (issue #1634). The gateway now attempts the completion
again, inside the same call, when all of these hold:

- **The failure is transient.** It is a `backend` failure with no HTTP status
  (connection refused or reset, a DNS failure, a socket timeout before the
  deadline, a stream that reports an error or ends without a finish reason),
  or an upstream HTTP `429` (busy or rate-limited), `502`, `503`, `504` or
  `529` (the Anthropic API's "overloaded").
- **The retry window lasts.** One call waits at most the installation's
  retry window between its attempts (`AI_SDLC_MODEL_RETRY_WINDOW_SECONDS`,
  the chart's `modelGateway.retryWindowSeconds`, default 60 s, 0 to 600; 0
  turns transient retries off). The window counts the time really waited,
  not the attempts: the last wait is cut to what is left of it, and the call
  fails once less than 1 s is left. `TRANSIENT_RETRIES` (32) only bounds the
  count as a safety net; the window ends a call first (about 6 retries at
  the default). **A paced call is not bounded by the window** (issue #1816):
  see [paced calls](#paced-calls-retry-by-budget).
- **Enough of the budget remains.** At least 30 s
  (`TRANSIENT_RETRY_MIN_SECONDS`) of the call's `budgetSeconds` must remain
  after the wait. The budget is the per-call `seconds` (the broker's
  `X-AI-SDLC-Call-Seconds`, capped by `upstream.seconds`). A shorter retry
  rarely finishes a real turn, and failing at once names the first cause
  instead of a later `deadline`. One exception, every real gateway call
  (generation and review alike) only: **one last-chance retry** may run with less than 30 s but at least 10 s
  (`TRANSIENT_RETRY_LAST_CHANCE_SECONDS`) left after the wait (issue #1650).
  A paced provider was seen to stall about 135 s and then answer `502`;
  that left an independent review call (about 157 s, from the default
  `reviewCallSeconds` of 170) about 20 s, and the review stopped with time
  left while a generation call (300 s) survived the same stall. The
  last-chance retry runs to the call's original deadline, so it costs at
  most that rest. No retry follows it. When it fails on its own deadline
  the call fails with the provider's failure before it (a `502`, or a `429`
  that stays `upstream-rate-limited`), so the stop still names the
  provider, not a deadline. Any other failure of the last-chance retry is a
  real answer and is reported as itself, with its own class and guard
  counters: a request the upstream cannot take is
  `upstream-request-too-large` (HTTP 413), another upstream status keeps
  its `upstreamStatus`, and a truncated, degenerate or oversized answer
  keeps its reason.
  The startup benchmark and the installer's probe keep the 30 s minimum.
- **The wait fits.** Each wait follows the backoff ladder
  `TRANSIENT_BACKOFF_SECONDS`: 2, 5, 10, 20 and 30 s for the first to fifth
  retry and 30 s after that, each scaled by a random factor between 0.75 and
  1.25 (`TRANSIENT_BACKOFF_JITTER`) so gateways sharing one upstream do not
  return together, and never less than 1 s (`TRANSIENT_RETRY_PAUSE_SECONDS`).
  A `429` without a `Retry-After` first waits a random 2-5 s
  (`BUSY_WAIT_SECONDS`). An upstream `Retry-After` in whole seconds is a
  lower bound, never the whole wait: a provider that paces by token volume
  understates the wait it needs. A `Retry-After` longer than what is left of
  the window or the budget is not waited, and the call fails at once (one
  past the 600 s parsing bound is still read, as `RETRY_AFTER_TOO_LONG`, so
  it is refused rather than retried after a backoff). An unpaced failure at
  the default window is retried after about 2, 5, 10, 20 and 23 s. An
  `x-ratelimit-reset`, `x-ratelimit-reset-tokens` or
  `x-ratelimit-reset-requests` hint (plain seconds or a duration such as
  `1.5s`, `6m0s` or `250ms`; the largest well-formed one) only lengthens
  the planned wait, up to the ladder's 30 s top step
  (`RESET_HINT_MAX_SECONDS`), and only as far as the window and the budget
  still allow. It never decides whether to retry: a retry that fits without
  the hint is made, with the wait lengthened to the room left less 1 s of
  slack (`HINT_SLACK_SECONDS`, so a slightly overslept wait keeps its
  retry). When the plain wait would leave a full retry (at least 30 s), the
  hint never cuts that to a last-chance retry. The reason is
  that a reset hint says when a limit is full again, often long after the
  next request would be admitted. Only the gateway's real calls read it; the
  startup benchmark and the installer probe ignore it. A hint that is
  malformed, sent twice, or longer than 600 s (an epoch timestamp, for
  example) is ignored. Leading zeros are allowed in both forms (`0030`,
  `0030s`).
- **The adapter keeps to its deadline.** The `agent-cli` adapter runs on its
  own fixed timeout, so it is never retried.

### Paced calls: retry by budget

A token-volume-paced provider (issue #1816) can hold one call for longer than
the retry window. With the window as the bound, a 300 s call ran 5×`429`,
then got a `502` at about 198 s and stopped with about 100 s of its budget
unused. That happened twice in one generation. The gateway's real calls,
generation and review alike, therefore treat a call as **paced** once the
upstream answers it with `429`. From then on, every failure the upstream
answers with a transient HTTP status (`429`, and a `502`, `503`, `504` or
`529` that follows the pacing) is retried while the **call's budget** lasts,
instead of the window:

- The waits follow the same jittered ladder (2, 5, 10, 20, then 30 s),
  and a `Retry-After` is still a lower bound. A 300 s call makes at most
  about a dozen attempts, and `TRANSIENT_RETRIES` still caps the count.
- **Hard ceiling.** Each wait is clamped so that at least 10 s of the
  budget (`TRANSIENT_RETRY_LAST_CHANCE_SECONDS`) remain after it. A wait
  that leaves less than 30 s makes the next attempt the one last-chance
  retry (#1650), and no retry follows it, so a call that stays paced ends
  with 10 to 30 s for its last answer, not 30 s. A wait that cannot be at
  least its `Retry-After` within that ceiling is never slept: the call
  stops at once. A paced call never waits past its deadline,
  and the deadline comes from the broker's call budget, so neither the
  broker's call nor the run's generation budget is ever exceeded.
- A `502` (or other transient status) with **no** `429` before it in the
  same call is not pacing, and it keeps the window. So does a
  connection-level failure, even inside a paced call: an outage keeps
  today's bound and is never named a rate limit (#1495 tells an unreachable
  provider apart).
- A paced call that runs out of budget is answered like a final `429`: HTTP
  502 with `X-AI-SDLC-Model-Failure: upstream-rate-limited`, so the stop
  reads `model-provider-rate-limited`. Its event names the stop as
  `"retryStop": "budget-exhausted-while-paced"`. This also covers an
  attempt after a `429` that runs into the call's deadline, when the pacing
  left that attempt at most half the call's budget
  (`PACED_DEADLINE_SHARE`). The call then fails with the provider failure
  before it, as the last-chance retry already does. An attempt that still
  had more than half of the budget timed out on its own, because the model
  was slow or hung, so it stays a `deadline` (`model-provider`). The same
  holds after a connection failure, or with no `429` before it.
- **Paced waits share the deadline with the answer (issue #1849).** An
  attempt after a `429` that runs into the deadline with more than half the
  budget left is still answered like a final `429` (`upstream-rate-limited`,
  so the stop reads `model-provider-rate-limited`) only when the paced waits
  caused it. Paced waits are those taken from the call's first `429` on. A
  wait after an earlier unpaced `502` does not count. Two conditions must
  both hold:
  - the waits are material: at least 10 % of the budget
    (`PACED_WAIT_MATERIAL_SHARE`) and never under 30 s;
  - the gateway's slowest recent answer (the answering attempt of its last
    16 successful calls, once it has at least 5) did not fit the attempt's
    budget, but would have fit it with the waits given back.

  The failure before the deadline must also be an HTTP failure, not a
  connection failure. The event keeps `reason: deadline` and the answer's own
  `upstreamStatus` (200 or 202), and names the stop
  `"retryStop": "deadline-after-pacing"`. A deadline on a budget longer than
  every recent answer is a hung or unusually slow model, so it stays
  `model-provider` / `deadline`. The same holds before the gateway has any
  history, and for a short wait such as one 2 s wait after an early `429`.
  This rule only names a failure: no retry is ever refused for it, because
  `model-provider-rate-limited` stops the generation.
- **Cancellation.** When the broker disconnects (its own deadline or a
  cancellation), the wait in progress ends at once and no further attempt is
  sent upstream. The call's one event is `abandoned`, as before.

`modelGateway.retryWindowSeconds: 0` still turns every transient retry off,
paced or not. The startup benchmark and the installer's probe do not use paced mode. They
keep the window exactly as before.

The policy lives in one module, `runtime/k8s/tools/upstream_policy.py`
(`call_with_retries`), shared by three callers (#1604):

- **Real calls**, as described here.
- **The startup benchmark.** Each of its probe calls is retried the same way,
  so one paced `429` no longer fails a whole benchmark attempt (and five such
  attempts no longer crash-loop the gateway). Only the attempt that answered
  is timed: failed attempts and waits never enter a rate or the latency, so
  they cannot inflate the derived timeout. The profile records them as
  `transientRetries` and `retryWaitSeconds`; a failed attempt's
  `model-benchmark-failed` event records `transientRetries`.
- **The installer's preflight probe**, which loads the module from the
  checkout. It retries an HTTP 429, 502, 503, 504 or 529 answer with the same
  `Retry-After` lower bound, backoff and retry window, while at least 5 s of
  its 30-second window remain after the wait. A connection failure is reported at
  once, so a wrong address is named without waiting. Its `seconds` excludes
  the waits, and its result records `retries` and `retryWaitSeconds`, also
  for a wait whose retry the window then refused, and on a watchdog
  `timeout`.

Every retry runs only to the call's original deadline: earlier attempts' time
and the waits are spent, never added. A call whose upstream stays unreachable
therefore fails within its budget, as soon as the next wait would leave less
than 30 s, or, for its one last-chance retry, less than 10 s: with a 60 s
budget, for example, the 2, 5 and 10 s waits fit, the 20 s one is the
last-chance retry, and nothing follows it. The retry window is thus capped
by the call's budget.

A call that still fails with an upstream `429` once its window or budget is
spent (or whose `Retry-After` asks for more than is left) is answered to the
broker with HTTP 502 and the header `X-AI-SDLC-Model-Failure:
upstream-rate-limited`. The broker names the generator's stop
`model-provider-rate-limited` instead of `model-provider` (the worker's
`candidate reconciliation stopped safely: model-provider-rate-limited` line);
the call is abandoned and the generation's change salvaged like any other
[model-failure exit](executor-failure-diagnostics.md#model-failure-exit-27),
which records the stop so that the flow console and `/api/factory` show
`model-provider-rate-limited` and the
[stop comment](admission-feedback.md#stop-feedback) names the model provider
as the cause. Any other final failure keeps the generic `model-provider`.
An independent review call that fails the same way stops the review with
that model stop as its reason (`model-provider-rate-limited`,
`model-provider`, ...; issue #1650, see
[model provider stops](review-model-guard.md#model-provider-stops)) instead
of `uncertain`.

Never retried: `deadline`, `truncated`, `degenerate`, `oversized`, `invalid`,
`upstream-status`, `unavailable`, `other`, a request the gateway refuses, and
any other upstream status, including `400`, `401`, `403`, `404` and `500`.

A `truncated` answer, one cut at its token limit (issue #1846), is answered
to the broker with HTTP 502 and `X-AI-SDLC-Model-Failure: answer-truncated`,
never with upstream text. The broker then hands the engine a bounded,
content-free truncated turn (at most two per generation), and stops the
generation as `model-answer-truncated` only after that. See
[truncated model answers](executor-failure-diagnostics.md#truncated-model-answers).
Review calls keep the generic `model-provider`.
These are deterministic, or a policy decision a retry would not change.

The retry is the same logical call. The broker sends one request, receives one
response and records one call: the call sequence, the `model_calls`
allocation, the ledger and the SCC step count are unchanged. The gateway holds
its single model slot across every attempt. A failed attempt's partial answer
is discarded and never forwarded; each attempt keeps the adapter's own
response bounds, and only the answer returned is counted. Guards run on each
attempt as on any call, so the degenerate and rewrite guards may each still
retry once within an attempt.

The call's one `model-call` event records the retries spent as
`"retried": N`, the seconds measured waiting between attempts as `"retryWaitSeconds"`,
and the first failed attempt's class in `"retriedReason"` (always `backend`
today); its `reason`, on a failure, is the last attempt's. A failed call whose
last failure was transient but was not retried also names why, as
`"retryStop"` (issue #1816), with one of these values:

| `retryStop` | Meaning |
|---|---|
| `budget-exhausted-while-paced` | The upstream was pacing the call (it answered `429`), and the budget left cannot hold the next wait plus the response margin. This includes a `Retry-After` that does not fit. |
| `budget-exhausted` | An unpaced call: the next wait would leave less than the minimum. |
| `window-exhausted` | An unpaced call, or a connection failure in a paced call: the retry window is spent. |
| `retry-cap` | `TRANSIENT_RETRIES` attempts were spent. |
| `deadline-after-pacing` | A paced call's last attempt ran into the deadline, with more than half the budget left when it started, because of its paced waits. The waits were at least 10 % of the budget and at least 30 s, and the slowest recent answer did not fit the attempt's budget but would have fit it with the waits given back (issue #1849). The event's `reason` stays `deadline`. |
| `cancelled` | The caller disconnected during the call. The gateway logs that call as `outcome: abandoned` before it ends the wait, so this value does not appear on a gateway `model-call` event. It is recorded on the call's attempts and is accepted by the event for any other caller of the policy. |

The examples:

```json
{"event": "model-call", "outcome": "ok", "seconds": 78.1, "budgetSeconds": 250, "promptTokens": 9180, "completionTokens": 104, "estimated": false, "retried": 1, "retriedReason": "backend", "retryWaitSeconds": 2.1}
{"event": "model-call", "outcome": "ok", "seconds": 49.6, "budgetSeconds": 250, "promptTokens": 9180, "completionTokens": 104, "estimated": false, "retried": 4, "retriedReason": "backend", "retryWaitSeconds": 37.9}
{"event": "model-call", "outcome": "failed", "seconds": 68.0, "budgetSeconds": 250, "reason": "backend", "retried": 5, "retriedReason": "backend", "retryWaitSeconds": 67.4, "retryStop": "window-exhausted"}
{"event": "model-call", "outcome": "failed", "seconds": 281.6, "budgetSeconds": 300, "reason": "backend", "retried": 11, "retriedReason": "backend", "retriedStatus": 429, "retryWaitSeconds": 247.5, "upstreamStatus": 429, "retryStop": "budget-exhausted-while-paced"}
{"event": "model-call", "outcome": "failed", "seconds": 300.0, "budgetSeconds": 300, "reason": "deadline", "retried": 5, "retriedReason": "backend", "retriedStatus": 429, "retryWaitSeconds": 67.0, "upstreamStatus": 200, "retryStop": "deadline-after-pacing"}
```

### Stalled review attempts (stall cap)

In run 8 of the daily-release validation (issue #1857), each independent
review lost about 136 s of its roughly 160 s budget to one upstream attempt
that sent nothing until the provider's own gateway answered `502`. The retry
then answered in a few seconds. The review gateway therefore caps how long
one attempt may wait for the upstream's **response headers**:

- **Only the review gateway.** The chart renders
  `AI_SDLC_MODEL_STALL_CAP=derived` on the verifier's gateway only. It is a
  fixed constant, not a values setting. Unset or empty turns the cap off and
  the gateway starts as before (the generation gateway, or an older chart).
  Any other value, whitespace included, stops the gateway at startup with
  `model stall cap invalid`. The generation gateway had no
  stalls in the same run, and its 300 s budget already absorbs one.
- **Only the time to the headers of a streamed request.** The `openai`
  adapter asks for `stream: true`, so an upstream that streams sends its
  headers before the answer. The cap covers connecting, the TLS handshake
  and the wait for the headers. Once the headers arrive (an error status
  included, so a size refusal's body is never cut), the cap is disarmed,
  so a slow or long answer that is streaming is never cut. The cap applies
  only after at least three answers from this upstream, all of them SSE
  streams. One buffered answer (a server that ignored `stream`, or a
  buffered `202`) turns it off until the gateway restarts. The `anthropic`
  adapter (buffered) and the agent CLI never use it.
- **Derived, never configured.** From the startup benchmark's profile (basis
  `throughput`) and the request's size in bytes:
  `cap = max(45, ceil(3 × (latencySeconds + max(planning promptTokens, requestBytes / 2) / promptTokensPerSecond)))`.
  Two bytes per token is deliberately low, so the prompt, and with it the
  cap, is overestimated. A hosted reviewer gets the 45 s floor. A slow local
  model with a large prompt gets a cap too long to fit (see the next point),
  so in practice it gets no cap.
- **Inside the budget and the existing retry rules.** An attempt is capped
  only if, when it starts, the retry that would follow is certain to be
  admitted with a full budget. After the cap and the longest wait that
  retry could plan (its backoff step × 1.25, cut to the retry window left),
  at least 31 s must remain: the 30 s minimum plus 1 s of slack. On the first
  attempt of a call that means at least 45 + 2.5 + 31 = 78.5 s. The retry
  window must still hold the 1 s minimum pause, the last-chance retry
  (#1650) must not have been used, and `TRANSIENT_RETRIES` must not be
  reached. The retry itself goes through the unchanged window rules. A
  stall has no HTTP status, so it never marks a call paced and never names
  a rate limit.
- **Once per call.** The attempt after a stall is never capped. It keeps the
  whole rest of the budget. A model that hangs on every attempt therefore
  costs one cap and one wait (45 s plus about 2 s on a hosted reviewer)
  before its second attempt is waited for to the deadline, as every
  attempt was before.
- **A received status always wins.** When the headers arrive in the same
  instant as the cap fires, an HTTP error status (for example a `502`) is
  reported as that status, and a `202` is refused as an incomplete `202`
  answer (never retried, like any accepted `202` without events, #1830).
  Only a `200` whose body the cap already cut is retried as a stall.
- **Same request.** An attempt with no headers has produced no answer.
  Chat Completions are stateless on the provider side, and the adapters
  never run tools, so posting the same body again is the same as the
  existing retry after a dropped connection.

An abandoned attempt whose retry was admitted counts in `"retried"`, and
when it was the first such failure, `"retriedReason"` is `stall`. A stall
whose retry was refused (for example because the retry window was already
spent) is not a retry: `"retried"` and `"retriedReason"` then describe only
the earlier retries, if any. The event also carries `"stalled": 1`
and the cap that applied (`"stallCapSeconds"`) on every outcome: `ok`,
`failed` and `abandoned`, also when the stalled attempt is the call's
last failure (its retry was refused). One narrow exception: a caller that
leaves in the instant between the stall and the admission of its retry wait
is logged `abandoned` without the stall fields, because the stall is not
yet held for a retry (`Attempts.snapshot`).
The startup benchmark event carries
`"stallCap": "derived"` on a gateway with the cap.

```json
{"event": "model-call", "outcome": "ok", "seconds": 51.3, "budgetSeconds": 160, "promptTokens": 21400, "completionTokens": 310, "estimated": false, "retried": 1, "retriedReason": "stall", "stalled": 1, "stallCapSeconds": 45, "retryWaitSeconds": 2.1}
```

## Upstream request limits

Issue #1015. The mailbox bounds every model request at 128 KiB
(`modelmailbox.MaxRequestBytes`, compacting older tool results to fit), and the
gateway accepts exactly that bound. Before #1015 the upstream body could be
larger than the request it carried: the adapters encoded it with Python's
defaults, which escape every non-ASCII character (2-4 UTF-8 bytes) as a 6- or
12-byte `\uXXXX` escape and add a space after every separator. On the
OpenShift beta (quarkus-super-heroes issue 75, first attempt, call 23) a
123,943-byte request reached the remote model bridge as a body over
131,072 bytes, at least 7,130 bytes (5.8%) more, mostly from non-ASCII build
output. The bridge's Caddy (`request_body max_size 128KiB`) refused it at once
with a `400`, the gateway logged `backend`, and the generation stopped on a
failed call.

Now the gateway keeps the upstream body within a declared bound:

- **Compact UTF-8.** Every adapter sends compact UTF-8 JSON, and the shared
  request contract measures a request the same way (`encoded_size`). The
  `openai` body is then the validated request plus its fixed fields (model
  alias, `max_tokens`, stream options, about 320 bytes). The `anthropic`
  translation adds about 40 bytes of block framing per message and
  re-encodes tool-call arguments as objects: that drops their escaped quotes,
  but a number in exponent notation can grow (`1e15` becomes
  `1000000000000000.0`). `UPSTREAM_OVERHEAD_BYTES` (16 KiB) is the planning
  allowance for both, giving `MAX_UPSTREAM_REQUEST_BYTES` = 144 KiB
  (147,456 bytes). It is enforced on every body, not assumed: a body over it
  is fitted or refused as below.
- **A declared limit.** The installation may declare the upstream's largest
  request body: `maxRequestBytes` in the model upstream document (32,768 to
  16,777,216; chart value `modelGateway.upstream.maxRequestBytes`, gateway
  variable `AI_SDLC_MODEL_UPSTREAM_MAX_REQUEST_BYTES`). Unset, the limit is
  144 KiB; a larger value is bounded by it, so the gateway never sends more
  than 144 KiB to any upstream. A malformed value stops the gateway at start.
- **Fit before sending.** A body over the limit has its earlier tool results
  replaced by a fixed marker (sizes only, never content), oldest first, until
  it fits, with the mailbox's marker and order. Unlike the mailbox, which may
  compact every result to keep its own bound, the gateway always keeps the
  newest tool result verbatim: it is the one the model is about to act on.
  The system and user prompts, assistant turns, tool calls and their ids also
  keep their bytes, so the conversation stays well formed, and the same
  request always yields the same body. The broker's request and its ledger record are unchanged; the model
  sees less of the old results and can read them again.
- **Refuse what cannot fit.** A body that is still over the limit (a prompt
  or a newest tool result too large for it, with no earlier result left to
  compact) is refused before anything is sent, as
  `upstream-request-too-large`.
- **Upstream size refusals.** An upstream `413`, or a `400` recognizable as a
  size refusal (its first 512 bytes name a size bound, such as `too large` or
  `max_size`, or the body was over 128 KiB, which the pre-#1015 bridge kit
  refuses with a bare `400`), is attempted once more inside the same
  attempt with the body compacted to three quarters of the refused size,
  when at least 30 s of the call's budget remain (`SIZE_RETRIES`,
  `SIZE_RETRY_FRACTION`, `SIZE_RETRY_MIN_SECONDS`). A second size refusal
  in that attempt fails as `upstream-request-too-large`. It is never
  retried as a [transient failure](#transient-upstream-failures); each
  attempt has its own size retry, so a call whose transient retries run
  more attempts can spend it once in each.

The gateway answers `upstream-request-too-large` to the broker with HTTP 413
(`upstream request too large`). The broker counts it as the model call outcome
`request-too-large` and names the generator's stop
`model-provider-request-too-large` instead of `model-provider`. The call is
abandoned like any failed provider call, and the generation's change is
salvaged like any other
[model-failure exit](executor-failure-diagnostics.md#model-failure-exit-27):
exported, captured with `generationEnded=model-failure`, verified, reviewed
and, after a refusal, repaired.

Each call's event records the last upstream body's size (`requestBytes`), so
growth toward the limit is visible per call. Two further fields are
independent: `toolResultsCompacted` (N > 0) whenever that body had earlier
tool results compacted, including a body that fitted the limit at once after
its first compaction, with no upstream refusal; and `sizeRetried: 1` only
when the upstream refused a body on its size and the call was attempted
again compacted, also when a later transient retry of the same call
succeeded. On a refusal before sending, `requestBytes` is the smallest body
it could have sent:

```json
{"event": "model-call", "outcome": "ok", "seconds": 41.0, "budgetSeconds": 250, "promptTokens": 33012, "completionTokens": 211, "estimated": false, "requestBytes": 129870}
{"event": "model-call", "outcome": "ok", "seconds": 38.2, "budgetSeconds": 250, "promptTokens": 24410, "completionTokens": 190, "estimated": false, "requestBytes": 98301, "toolResultsCompacted": 6, "sizeRetried": 1}
{"event": "model-call", "outcome": "failed", "seconds": 0.0, "budgetSeconds": 250, "reason": "upstream-request-too-large", "requestBytes": 151230}
```

High step budgets (`--generation-steps 64`) make long conversations common:
a first attempt that reads and builds many times reaches the mailbox bound
late in its calls, and the mailbox compacts it. Declare `maxRequestBytes`
only for an upstream that accepts less than 144 KiB; the shipped remote model
bridge kit accepts 256 KiB (see
[its request size limit](remote-model-bridge.md#request-size-limit), which
also has the upgrade note for existing bridges).

## Rewrite guard

The executor prompt tells the model to change existing files with `edit_file`
and to put new tests in a new file. A local Qwen3-Coder-30B-A3B ignored this.
In evaluation battery 27, every candidate for two issues failed verification.
In one of them the model had called `write_file` on an existing 834-line test
file. It wrote about 100 lines, dropping about 750 lines of tests and a
helper, and the package no longer compiled. A whole rewrite is also the most
expensive answer a slow model gives: minutes of generation, often up to the
call's ceiling. In battery 26, the issues where the model created new files
were delivered.

The gateway therefore refuses such a rewrite once per call. It reads no
workspace, so it decides only from the request's own messages. A path counts
as **pre-existing** when an earlier assistant `read_file` or `edit_file` on it
succeeded before any `write_file` of the model created it. A failed read or
edit counts only when SCC had already opened the file (`File too large`,
`exceeds file length`, `Patch does not match file content`,
`Patch produces no changes`); a missing file does not. Paths are compared
after removing `.` segments (a leading `./`) and repeated `/`. Nothing else
is resolved.

A `write_file` to a new path, or to a path the model created earlier in the
conversation with `write_file`, is never refused. Neither is `edit_file`. A
file the model created with `edit_file` (a patch from `/dev/null`) looks like
an edited, pre-existing file: a later `write_file` to it is refused once and
recovers on the retry.

The guard never fails a call itself. A history it cannot judge (for example a
tool call id that is not a string) is ignored, and any error inside the guard
turns it off for that call.

- **Detection.** The `openai` adapter checks each streamed tool call. As soon
  as a `write_file` call's `path` value is complete and names a pre-existing
  file, the gateway shuts the upstream connection down. It does not wait for
  the content. A `path` that is not among the first 4,096 characters of the
  arguments (after a long `content`) is judged on the final message. The
  `anthropic` and `agent-cli` adapters, and an upstream that answers JSON,
  check the final message the same way.
- **Retry.** The gateway sends the same request once more with one user
  message appended:
  `write_file on the existing file "<path>" was refused: it would replace the
  whole file and drop what you do not repeat. Change it with edit_file (a
  unified diff), or put new code and new tests in a new file.` The path is
  cut at 200 characters and quoted as a JSON string, so it reads as data. The
  retry shares the call's deadline and its one degenerate retry, and needs at
  least 10 s of the budget left. The `agent-cli` adapter runs on its own fixed
  backend timeout (24 s), not the call's deadline, so it never retries: its
  refused rewrite is passed through.
- **Fail open.** If the retry proposes a rewrite again, its answer is returned
  unchanged. So is a refused answer when no retry fits: too little budget, an
  adapter that cannot keep the deadline, or a corrected request that would
  exceed the request contract (256 messages). When the refusal came from a
  complete final message and the retry then fails (deadline, `degenerate`,
  `truncated`, upstream error), that first answer is returned unchanged. In
  these cases the result is never worse than without the guard, and the event
  records `rewritePassed`.
- **Early stop.** A stream stopped at its path has no complete first answer.
  If its retry fails, the call fails with the retry's reason. The first answer
  would have been the refused rewrite, which is the answer the guard exists to
  prevent.

`AI_SDLC_MODEL_GATEWAY_REWRITE_GUARD` (`true` or `false`, default `true`)
turns the guard on or off. Any other value refuses to start. The chart sets
`true` on the worker gateway and `false` on the verifier's review gateway: the
reviewer never writes files. Benchmark probes are never guarded, and the guard
is inert when the request does not offer `write_file`.

## Copy guard

Told to put new tests in a new file, the model may copy the existing ones into
it. In evaluation battery 29, with the rewrite guard installed, one call ran to
the 570 s ceiling. It was a `write_file` to a new `textutil_test_new.go` whose
content repeated the existing tests of `textutil_test.go`: about 6,000 tokens.
Duplicate test functions do not even compile in one package.

The rewrite guard therefore also checks a `write_file` to a path that is not
pre-existing. Its sources are the request's own successful `read_file`
results, all reads of one path together, partial reads (`offset`, `limit`)
included. SCC returns the raw lines with no line numbers, then a
`[N lines ...]` note after a blank line; the note is not content. SCC shortens
old tool outputs to their first and last 300 characters around a marker. The
marker is dropped, and what remains is usually too little to judge a copy by.
Two kinds of file are never sources: one with the same path as the new file,
and one the model created itself (a `write_file` before any read or edit
proved it existed). The model may rewrite or reuse what it wrote.

Lines are compared after collapsing runs of whitespace. Only non-trivial lines
count: at least 4 letters or digits, so braces, blank lines and short imports
such as `"os"` never do. Each distinct line counts once. The content is a copy
of one source when, after at least 40 distinct non-trivial lines, that source
holds at least 30 of them and at least 60% of all of them.

The bounds keep legitimate files out. A new Go test file shares its package
clause, imports and the lines of the table-test shape (`tests := []struct {`,
`name string`, `for _, tt := range tests {`, `t.Run(tt.name, ...`) with its
neighbours: 10 distinct lines in the test fixture, 19% of a 52-line file. A
file under 40 distinct non-trivial lines is never judged. A copy matches
nearly every line. The check is linear in the streamed content and stops
after 4,096 distinct lines.

The bounds are judged on the content seen so far, line by line, and the first
point where they hold refuses the file. This is a prefix rule. A file that
starts with 40 copied lines is refused at line 40, even if 60 new lines would
follow. A file that copies a little after much new content (under 60% at
every point) passes. The final-message check applies the same rule to the
whole content in order, so a streamed answer and a non-streamed one get the
same verdict. The rule fits the observed fault: the copy came first, and
stopping it there saves the generation.

A move or a split repeats content legitimately. The copy is not refused when
the same answer also proposes an `edit_file` on the source that removes the
copied lines (the removal half of the move). Its removed lines (the `-`
lines inside hunks, see [the destructive-edit guard](#destructive-edit-guard))
must cover at least 30 of the copied lines, or half of them, after the same
line normalization. An additive edit, or one that removes a few lines, does
not exempt a copy. While streaming, the gateway sees only the calls that came
before, so a streamed move costs one retry in either order. If the copy comes
first, the copy guard stops it. If the removal comes first, the
destructive-edit guard stops it. The correction asks for both halves in the
same answer, and the retry, judged whole on its final message, passes.

- **Detection.** The `openai` adapter decodes the streamed `content` string as
  it arrives and stops the stream as soon as the content qualifies. Each
  upstream attempt is judged on its own stream: a degenerate retry starts
  again from nothing. A
  `content` key that does not start within the first 4,096 characters of the
  arguments, and every non-streaming answer, is judged on the final message.
- **Retry.** The same machinery as the rewrite guard, with this correction:
  `write_file to "<path>" was refused: it repeats content of "<source>" that
  already exists. Write only the new code and tests the issue asks for; never
  copy existing tests or code into a new file, unless the issue asks you to
  move it: then also remove it from "<source>" with edit_file in the same
  answer.` Both paths are cut at 200
  characters and quoted as JSON strings. One call spends at most one guard
  retry for rewrites and copies together, and shares the degenerate retry and
  the deadline.
- **Fail open.** The same rules apply. A second refusal of either kind is
  passed through, and so is a refusal with no retry that fits. A complete
  refused answer is returned when its retry fails. Any error in the guard
  turns it off for the call.

The copy guard has no switch of its own: `AI_SDLC_MODEL_GATEWAY_REWRITE_GUARD`
turns both checks on or off.

## Destructive-edit guard

In evaluation battery 30, with the rewrite and copy guards installed, a
candidate for "Add kv.HasAll" failed verification. Its `kv/kv.go` went from
6,424 to 1,663 bytes. It had lost `Equal`, `ParseInts`, `Format` and other
functions, so the package did not compile. The model never called
`write_file` on it. It read the file and then sent `edit_file` patches that
deleted most of it.

The guard therefore also judges each `edit_file` on a file the model read in
the conversation. The file's size comes from its latest successful read
with SCC's note (`[N lines total]`, or `[R lines shown, N total. ...]` for a
partial read, which still gives the whole file's line total). A file whose
latest read has no note, a file not read, and a file the model created are
never judged.

A patch's lines are classified once, by one parser shared with the copy
guard's move check. Before the first hunk header (`@@`) every line is
preamble, so the `---`/`+++` file headers never count. Inside hunks every
line starting with `-` is a removed line, including a removed `-- comment`
(written `--- comment`). Every line starting with `+` is an added one. A
multi-file patch, which SCC refuses anyway, is counted as one: its later
headers cannot be told apart from such lines.

The guard judges the model's edits of one file together. It adds up every
`edit_file` on the file in the answer, and the successful `edit_file` calls
on it since its latest read. Those come from the request's history, matched
to their results by call id. A call with an error result, or with no result,
changed nothing. Only a read that gives the total starts the count again. The battery 30 candidate deleted the file in several
patches, and each one alone could pass.

All counts are lines of code: lines with at least 4 letters or digits, as
the copy guard compares them. Braces, blank lines and short lines such as
`)` count on no side. Counting both sides the same way keeps a same-size
rewrite of a brace-heavy block in balance, and blank-line padding cannot
offset removed code. The file's lines of code come from its latest read with
SCC's note. A whole read counts them exactly. For a partial read, the note's
line total is scaled by the share of code among the lines shown, an estimate
of the same quantity.

The edits are destructive when they remove:

- at least 30 lines of code,
- at least 40% of the file's lines of code, and
- at least 30 more lines of code than they add.

A removed line that the same edits add back is not counted on either side,
so moving a block within the file (removed in one hunk, added in another, or
in two `edit_file` calls) passes. Only non-trivial lines are matched this way,
as the copy guard compares them; braces and blank lines never are. The net
bound lets a block be replaced by a block of similar size, such as a
rewritten function. The fraction keeps a 30-line removal in a large file out.
A targeted fix removes a few lines.

An answer is refused only when it makes the file's edits destructive. Once
they already are, for example after an earlier refusal was passed through,
later answers are not refused again until the file is read once more. A read
starts the count again against its own total. Deleting a large part of a
file on purpose, because the issue asks for it, costs one retry, then passes.

The removal half of a move to another file is not destructive. That holds
when the same answer also writes another file holding at least half of the
removed lines that leave the file, after discounting those the same edits add
back within it. In the history, an earlier move out counts only when its
`write_file` also succeeded. Such a move then adds nothing to the file's
earlier edits, so it never makes a later real deletion look already
destructive.

- **Detection.** The `openai` adapter decodes the streamed `patch`. It
  counts on top of earlier edits of the file and the edits of it completed
  earlier in the stream, read each time a hunk or the patch end is judged.
  A pure deletion cannot be a move. So the stream is stopped at the first
  completed hunk that makes the edits destructive, but
  only while the patch has added no non-trivial line and the next hunk's
  header declares fewer new lines than old ones. Otherwise the judgment
  waits for the end of the patch, where a block that comes back is
  discounted as on the final message. The early stop can still misfire: a
  small hunk that removes more than it adds may come before the hunk that
  adds the block back, and a model's hunk headers may be wrong. That costs
  one retry, and the retry is judged whole on its final message. A typical
  streamed reorder, where the block is removed and then added back in the
  next hunk, passes without a retry. Hunks are judged whole because a hunk's
  added lines follow its removed ones. A destructive patch after a
  `write_file` in the same answer is left to the final message, which judges
  a possible move. Every final message is judged on its whole patches.
- **Retry.** The same single shared guard retry, with this correction:
  `edit_file on "<path>" was refused: your edits delete N of its M lines of code.
  Keep existing code and tests; change only the lines the issue needs, and
  add new code without removing what is there, unless the issue asks you to
  move or remove it. To move code to another file, write it there in the same
  answer.`
- **Fail open.** The same rules as the other guards.

`AI_SDLC_MODEL_GATEWAY_REWRITE_GUARD` turns this check on or off with the
others.

## Per-call events

After the benchmark, the gateway logs one bounded `model-call` event per
completion:

```json
{"event": "model-call", "outcome": "ok", "seconds": 4.2, "budgetSeconds": 176, "promptTokens": 9180, "completionTokens": 104, "estimated": false}
{"event": "model-call", "outcome": "failed", "seconds": 176.0, "budgetSeconds": 176, "reason": "deadline"}
```

Every completion request gets exactly one event, also when it is never
forwarded or its caller leaves (issue #1747):

- **`refused`**: the gateway answered without forwarding the request, with
  a `reason` from a closed set: `unauthorized`, `benchmarking` (before the
  startup benchmark finished), `busy` (the single model slot was taken),
  `unknown-endpoint`, `invalid-request` (malformed framing or JSON, or a body
  that did not arrive within its 3-second read window), `tool-allowlist` (a
  `tool_choice` for a tool the [review tool allowlist](#review-tool-allowlist)
  withholds) or `gateway-error`. `budgetSeconds` is the broker's
  call-seconds header when it is well formed, and is absent otherwise. The
  answer carries `X-AI-SDLC-Model-Failure: gateway-refused` with its usual
  status (401, 503, 429, 404 or 400; 502 for `gateway-error`), so the broker
  names the generation's stop `model-gateway`, never `model-provider`.
- **`abandoned`**: the caller (the broker) closed its connection while the
  call was forwarded, at its own deadline or on a cancellation. The event is
  logged when the gateway sees the caller leave, within about 0.25 s, with
  `"reason": "caller-disconnected"` and the seconds until then. A wait
  between transient retries then ends at once and no further attempt is sent
  (issue #1816); an attempt already in flight still runs to its budget
  (which the broker's call-seconds header already bounds) and holds the
  model slot until it ends. Its answer
  is discarded and logs no second event, so its token counts are not
  reported. The gateway sees the caller leave as end-of-file on its socket,
  which a caller that only half-closes its side also produces: such a caller
  still gets its answer, but the call is logged `abandoned`, without its
  token counts. The broker's HTTP client never half-closes; it closes the
  connection when it gives up on a call.

Events are written one whole line at a time, so lines from concurrent calls
never interleave. Evaluation batteries count `refused` events as no model
call at all, and an `abandoned` call as a failed call without usage
(`tools/evaluation/run_battery.py`).

```json
{"event": "model-call", "outcome": "refused", "seconds": 0.0, "reason": "busy"}
{"event": "model-call", "outcome": "abandoned", "seconds": 61.3, "budgetSeconds": 200, "reason": "caller-disconnected"}
```

Before issue #1747 neither had an event: a refusal and a call whose caller
left were invisible in the gateway log, and the worker named such a stop
`model-provider`. A stop the worker names `model-provider` is now backed by a
`failed` or `abandoned` event; one it names `model-gateway` by a `refused`
event, or by no event when the request never reached the gateway.

A successful call that repaired the hunk counts of proposed `edit_file`
patches also carries `"editPatchesRecounted": N` (1 to 8, the number of repaired
calls); the field is absent otherwise.

When the degenerate-output guard fired, the event carries
`"degenerateRetries": N`, the number of retries it spent (0 or 1). The field is
present on a success after a retry, on a `degenerate` failure (0 when no
budget was left for a retry), and on any other failure of the retry; it is
absent otherwise:

```json
{"event": "model-call", "outcome": "ok", "seconds": 31.5, "budgetSeconds": 300, "promptTokens": 9632, "completionTokens": 88, "estimated": false, "degenerateRetries": 1}
{"event": "model-call", "outcome": "failed", "seconds": 24.9, "budgetSeconds": 300, "reason": "degenerate", "degenerateRetries": 1}
```

The [copy guard](#copy-guard) adds `"copyRetries": 1` and `"copyPassed": 1`,
and the [destructive-edit guard](#destructive-edit-guard) adds
`"deleteRetries": 1` and `"deletePassed": 1`, by the same rules. One upstream
attempt spends at most one guard retry, so at most one of `rewriteRetries`,
`copyRetries` and `deleteRetries` is present, unless the call was attempted
again after a [transient failure](#transient-upstream-failures): its event
then merges every attempt's guard retries.

When the [rewrite guard](#rewrite-guard) refused an answer and retried, the
event carries `"rewriteRetries": 1`, also on a failure of the retry. When a
refused rewrite was returned unchanged, it carries `"rewritePassed": 1`: the
retry rewrote again, the retry failed after a complete first answer, or no
retry fitted. Both are absent otherwise. They are counts only, never paths or
content.

On the review gateway with a [tool allowlist](#review-tool-allowlist), every
event also carries `"toolsWithheld": N` when the request offered tools outside
the allowlist (absent otherwise).

A call attempted again after a transient upstream failure carries
`"retried": N` (the retries spent, at most `TRANSIENT_RETRIES`), `"retriedReason"` and
`"retryWaitSeconds"`, on every outcome of a forwarded call: `ok`, `failed`,
and `abandoned` (issue #1849: there they count the retries made, including
the one the call was waiting for, and the
waits so far, including a wait in progress). See
[Transient upstream failures](#transient-upstream-failures). All are absent
otherwise, so a failed call without them made one attempt and never waited. A wait that overran and left too little budget for its retry is
still spent, so it is counted in `"retryWaitSeconds"`, which can then appear
without `"retried"`. When the first attempt was answered with an HTTP error, the event
also carries its status as `"retriedStatus"` (for example 429 or 503).

A failed call whose last attempt the upstream answered with an HTTP error
carries that status as `"upstreamStatus"` (for example 401 for a refused
credential, 403 for a key without access to the model, 404 for an unknown
model, 429 for a rate limit). `reason` stays `backend`, so the status is what
separates a credential problem from a busy provider.

A call that succeeded carries the status that answered it as
`"upstreamStatus"` too: 200, or 202 from a provider that answers a complete
completion with it
([#1829](https://github.com/os-santiago/ai-sdlc/issues/1829)). Only those two
statuses are read as a completion, and both pass the same validation of the
body (a JSON answer with exactly one assistant choice, or a stream that ends
with a finish reason; on a 202 stream that reason must be a string). A buffered (non-streamed) 202 answer must also name a
final reason, because a 202 from an asynchronous provider can carry a job
that is still running: for OpenAI-compatible answers `finish_reason` `stop`
or `tool_calls`; for the Messages API `stop_reason` `end_turn`, `tool_use` or
`stop_sequence`. A null reason, `content_filter`, `function_call`,
`pause_turn` or `refusal` fails as `invalid`, and a truncation (`length`,
`max_tokens`) as `truncated`, except in the startup benchmark, which
truncates on purpose. A buffered 200 answer keeps the earlier rule: only a
truncation is refused. An empty or malformed buffered 202 body (no JSON,
JSON cut off mid-document, or no `choices`) fails as `invalid`, like the
same 200 body. A 202 whose transfer fails before it delivered any stream
event (an empty stream, a stream of keep-alive comments only, a stream
whose first event is an error chunk, a stream that sends only `[DONE]`, or a
buffered body interrupted by the connection) fails as `upstream-status`: an
error chunk or `[DONE]` is not a completion event, and the count restarts
with each post, so a retry inside one call (after a degenerate answer, for
example) is judged by its own events only. Neither is
retried, because posting again could start an asynchronous generation
again. A 202 stream that had delivered at least
one event and then dropped, with no final reason, is retried exactly like
the same 200 stream (a transient `backend` failure); its event still names
`upstreamStatus: 202`. Any other status, for example 201, 204, 205 or 206, is
refused from its status line, before its body is read, as
`reason: upstream-status`, with its `upstreamStatus`, and is never retried.
A call whose answer was accepted and then failed names that answer's status
(200 or 202) as `upstreamStatus` too. The broker always receives the
gateway's own 200 for a successful call.

```json
{"event": "model-call", "outcome": "failed", "seconds": 0.1, "budgetSeconds": 300, "reason": "backend", "requestBytes": 4543, "upstreamStatus": 401}
{"event": "model-call", "outcome": "ok", "seconds": 2.3, "budgetSeconds": 300, "promptTokens": 1135, "completionTokens": 8, "estimated": false, "retried": 1, "retriedReason": "backend", "retryWaitSeconds": 3.4, "retriedStatus": 429, "upstreamStatus": 202, "requestBytes": 4543}
```

Every call that sent an upstream body carries its size in `"requestBytes"`.
`"toolResultsCompacted": N` is present when that body had earlier tool
results compacted to fit the limit, whether or not the upstream refused
anything; `"sizeRetried": 1` is present only when the upstream refused a body
on its size and the call was attempted once more (see
[Upstream request limits](#upstream-request-limits)).

`reason` is a fixed class: `truncated` (the answer reached its token bound),
`degenerate` (the answer degenerated into repetition twice, see
[the guard](#streaming-and-the-degenerate-output-guard)), `deadline`, `upstream-status`, `oversized`, `backend`, `unavailable`, `invalid`,
`upstream-request-too-large` (see [Upstream request limits](#upstream-request-limits))
or `other`. `estimated` is true when the upstream reported no usage and the counts are estimates. Events never contain request or response content. They separate
a slow model from an answer cut off at its bound, which both surface as
`model-provider` stops.

## Capacity

A single local model serves the worker and the verifier. Concurrent calls
share its throughput: two simultaneous benchmarks measured about half the solo
rate (Gemma 4 26B-A4B: derived 357-498 s together against 215 s alone).
Generation and review of one work item run one after the other. Several items
in flight at once need a model server with more capacity, or a ceiling that
covers the contention.

The worker and verifier gateways start together, so their startup benchmarks
would otherwise overlap and the second would adopt an inflated profile, which
can make every review `gateway-profile-unfit`. Two bounded measures prevent
this:

- Before its first attempt, each gateway waits a random 0 to N seconds.
  `AI_SDLC_MODEL_BENCHMARK_STAGGER_SECONDS` sets N: default 30, range 0-120,
  and 0 disables the delay. An invalid value stops the gateway at startup.
  Readiness is delayed by at most N seconds.
- When the first profile's timeout exceeds 80% of the installation ceiling,
  the gateway waits a random 5-25 s, benchmarks once more and keeps the faster
  profile. A failed second measurement keeps the first profile. The recheck
  is logged as `model-benchmark-recheck`; `model-benchmark` logs the profile
  kept.

## Per-call window

Each model call crosses SCC, the executor's model mailbox, the call reservation
and the broker. By default each call has a fixed 60 s window, enough for the
Codex CLI adapter. Slower installed models select it in the reviewed executor
or reviewer profile:

```json
{"version": "ai-sdlc.executor-profile/v1", "maxSeconds": 900, "callSeconds": 300, ...}
```

`callSeconds` (60-600, at most `maxSeconds`; reviewers stay within their
180 s run cap) sets:
- SCC's provider wait (`model.timeout` and `SC_PROVIDER_CONNECT_TIMEOUT_MS`,
  window + 15 s, so SCC's own timer never fires before the mailbox answers);
- the mailbox request wait (`--wait-seconds`);
- the `model_calls` reservation expiry.

Node's `fetch` inside SCC also abandons a response after 300 s without headers
or body bytes. For windows above 240 s the mailbox therefore commits a `200` at
240 s and sends whitespace until the answer arrives; see
[calls longer than 300 seconds](../security/offline-model-mailbox.md#calls-longer-than-300-seconds).

The broker still stops the provider call 15 s before the window ends (10 s
for reviews), and never publishes a response after the mailbox window: once
the mailbox has answered SCC with a timeout, a late handoff would never be
received. That call is recorded as uncertain and the run stops. SCC may retry
a mailbox timeout as a new call, which the ledger budgets like any other. When
the profile omits `callSeconds`, workloads, SCC configuration and reservations
are identical to earlier releases.

The worker only admits the model when the benchmarked gateway timeout `T` also
fits the window (`T + 20 s <= callSeconds`). Otherwise it claims no work, because a
slower model would only produce uncertain calls. Choose `upstream.seconds` (the
benchmark ceiling) and `callSeconds` together, for example 216 s measured, a
300 s ceiling and `callSeconds: 330`. In upstream mode the verifier applies the same
gate against the reviewer profile's window: it queues and claims no review
(`gateway-profile-unfit`) while the measured timeout does not fit.

`T` admits the model; it does not shorten each call. Every upstream call may
take up to `upstream.seconds`, bounded by the broker's remaining wait for that
call, which the provider sends as `X-AI-SDLC-Call-Seconds`. The gateway
therefore never keeps working, or holding its single model slot, after the
broker gives up (window minus 15 s; minus 10 s for reviews). Without the
header, from an older broker, the gateway applies `T` as before. The startup
probes show the best case; real calls have a latency tail, from queueing,
provider retries or long answers. In the evaluation
batteries, calls of 92–123 s failed against a benchmarked `T` of about 93 s,
inside a 330 s window.
