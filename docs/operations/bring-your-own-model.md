# Bring your own model endpoint

Every candidate or verification installation calls a model to generate and
review code. Your team provides that model as an HTTPS endpoint that it
operates and pays for. This guide covers what the endpoint must offer, how to
connect it, how to check it, and what each failure means. On OpenShift it is a
required step: `./install.sh openshift up` refuses a candidate or verification
configuration without `install.modelUpstream`, before it changes anything in
the cluster.

An existing installation is affected too. Re-running `up` with neither
`install.modelUpstream` nor `install.codexAuthFile` is refused, even when an
earlier `up` left an installer-owned model Secret in the cluster: that Secret
alone is no longer enough. Add `install.modelUpstream` (and
`install.modelCredentialFile`). An existing development installation that uses
a personal Codex CLI login can keep `install.codexAuthFile`.

> **The maintainer's remote model bridge is not the enterprise path.** The
> [remote model bridge kit](remote-model-bridge.md) (DuckDNS, Caddy on the
> maintainer's workstation, an agent CLI behind an OpenAI-compatible service)
> and the `modelBridge` block of the OpenShift configuration exist for
> development and demos. Do not depend on them. Point the installation at a
> model endpoint that your organization runs or buys.

## What you provide

| Item | Requirement |
|---|---|
| API | OpenAI **Chat Completions** (`POST .../chat/completions`) with streaming (`stream: true`, server-sent events) and `stream_options.include_usage`, OpenAI **tool calling** (`tools` in, `tool_calls` out), `max_tokens`, `temperature` and `tool_choice`. A model that refuses `temperature` is supported with `"omitSamplingParameters": true` (see [Sampling parameters](#sampling-parameters)). Token `usage` in the answer is recommended; without it, the counts are estimated. |
| Endpoint URL | `https://HOST/PATH/chat/completions`, for example `https://HOST/v1/chat/completions` or, for a provider that serves under a prefix, `https://HOST/oai/v1/chat/completions`. `HOST` is one lowercase, fully qualified DNS name; the port is 443 only (`:443` may be written). The path ends in `/chat/completions` after at most 8 prefix segments of letters, digits and `. _ ~ -` (no empty, `.` or `..` segment, no percent-encoding). There is no query, fragment or user info. The other accepted form is `http://PRIVATE-ADDRESS:PORT/PATH/chat/completions`, with a literal RFC 1918 or ULA address (see [Private HTTP](#private-http-endpoints)). |
| Certificate | Valid for `HOST` and issued by a public CA in the gateway image's system trust store. A certificate from a private (internal) CA needs its CA certificates declared explicitly: see [Private CA](#private-ca-internal-endpoints). Redirects are refused, and proxy variables are ignored. |
| Authentication | `Authorization: Bearer <token>`, or none. The token is one line of printable ASCII, without spaces, up to 4096 bytes. Other header styles (`api-key`, `x-api-key`) need a proxy. |
| Model name | The `model` value your endpoint expects: 1 to 128 characters from letters, digits and `. _ : / -`. |
| Speed | The startup benchmark must derive a per-call timeout within `seconds` (default 300) for 16,384 prompt tokens plus 4,096 answer tokens (8,192 with `--generation-answer-tokens 8192`). With the defaults, that takes roughly 25 output tokens per second or more ([Startup benchmark](model-gateway-adapters.md#startup-benchmark)). |
| Request size | Bodies of up to 144 KiB (147,456 bytes). If a proxy in front accepts less, declare its limit as `maxRequestBytes` (at least 32 KiB). See [Size and time limits](#size-and-time-limits). |
| Concurrency | Each model gateway sends one call at a time. The installation has a generator gateway in each worker pod and a review gateway in the verifier. Size the provider's rate limits and concurrency for that many parallel calls. |
| Reachability | The endpoint is reachable from the cluster's pods on TCP 443. To pass the preflight probe, it is also reachable from the host that runs the installer (see [Network](#network-egress-and-allowlists)). |

## Supported providers

The installer configures the gateway's `openai` adapter, so it accepts any
service that meets the table above. The gateway also has a native
`anthropic` (Messages API) adapter, but the installer does not select it. The
`anthropic` preset uses Anthropic's OpenAI-compatible endpoint instead.

| Provider | How |
|---|---|
| Any OpenAI-compatible service on HTTPS (LiteLLM, a vendor API, your own gateway) | Direct. Use the service's full Chat Completions URL, with or without a path prefix (`/v1/chat/completions`, `/oai/v1/chat/completions`). |
| A hosted OpenAI-compatible provider behind a private CA, on load-balanced DNS | Direct: the prefixed URL, its CA with [Private CA](#private-ca-internal-endpoints), every private address its name resolves to in `cidr` (a list), and `"omitSamplingParameters": true` for a model that refuses `temperature`. Paced `429` answers with a short `Retry-After` are retried by the probe, the benchmark and every call. See [example (c)](#c-a-hosted-provider-behind-a-private-ca). |
| vLLM | Direct, behind HTTPS with a public certificate. Start it with tool calling on (`--enable-auto-tool-choice --tool-call-parser <parser for your model>`) and `--api-key` for bearer authentication. For models that emit a reasoning trace, set `directAnswers: true`. |
| OpenShift AI / KServe (vLLM runtime) | Through a Route whose certificate is publicly trusted. With token authentication, the bearer is a token the InferenceService accepts, for example a ServiceAccount token. An in-cluster Service is **not supported yet** ([#1305](https://github.com/os-santiago/ai-sdlc/issues/1305)); see [example (b)](#b-openshift-ai-or-vllm-in-the-cluster). |
| OpenAI | Direct: `https://api.openai.com/v1/chat/completions`. Use a model that accepts `max_tokens`. Models that require `max_completion_tokens` instead fail with HTTP 400 ([#1306](https://github.com/os-santiago/ai-sdlc/issues/1306)). |
| Anthropic | Direct, with the preset: `./install.sh model-upstream anthropic` (`https://api.anthropic.com/v1/chat/completions`). |
| Azure OpenAI | Through an OpenAI-compatible proxy such as LiteLLM. Azure's deployment URLs need an `api-version` query, which the endpoint form refuses, and its `api-key` header is not a bearer token. |
| Google Gemini or Vertex AI | Through an OpenAI-compatible proxy. Their OpenAI-compatible paths differ (`/v1beta/openai/...`, `.../endpoints/openapi/...`), and Vertex AI uses short-lived OAuth tokens, which the proxy holds and refreshes. |
| Ollama, llama.cpp, LM Studio | Direct, behind HTTPS with a public certificate, or as a [private HTTP endpoint](#private-http-endpoints). |

## (a) Any OpenAI-compatible endpoint

1. Generate the endpoint document and the token file. The key comes from an
   environment variable, a file (`--key-file`) or a prompt that does not
   echo. It is never printed or placed on a command line:

   ```bash
   read -rs OPENAI_API_KEY && export OPENAI_API_KEY   # or --key-file /secure/path
   ./install.sh model-upstream openai-compatible \
     --url https://models.example.com/v1/chat/completions --model team-model \
     --output-dir ~/ai-sdlc-model            # add --max-request-bytes N for a proxy below 144 KiB
   unset OPENAI_API_KEY
   ```

   This writes `model-upstream.json` (mode 0644) and `model-credential` (mode
   0600). You can also write the document yourself:

   ```json
   {"adapter": "openai", "url": "https://models.example.com/v1/chat/completions", "model": "team-model",
    "cidr": "", "port": 443, "seconds": 300, "directAnswers": false,
    "callSeconds": 330, "reviewCallSeconds": 170, "credentialSecret": ""}
   ```

   `adapter` is always `openai`. `cidr` stays empty for a name that
   resolves to a public address. `credentialSecret` stays empty: the
   credential file sets it.

2. Name both files in the OpenShift configuration. Paths are relative to the
   configuration file:

   ```json
   "install": {"profile": "verification", "modelUpstream": "model/model-upstream.json",
               "modelCredentialFile": "model/model-credential", "...": "..."}
   ```

   On kind or with `./install.sh local`, pass `--model-upstream FILE
   --model-credential-file FILE` instead.

3. Check, then install:

   ```bash
   ./install.sh plan --platform openshift --kubeconfig KUBECONFIG --context CONTEXT --repository OWNER/REPO \
     --profile verification --model-upstream model/model-upstream.json   # validates the document, sends nothing
   ./install.sh openshift up --config ocp.json
   ```

   `openshift up` runs the same validation before it changes anything in the
   cluster. `openshift up --plan` only lists the steps and does not read the
   document.

## (b) OpenShift AI or vLLM in the cluster

**Limitation.** The installer cannot target a cluster-internal Service
directly today:

- A Service DNS name over plain HTTP is refused, because nothing would
  authenticate the host that DNS returns.
- HTTPS to a Service fails TLS, because the OpenShift service CA is a
  private CA.
- A literal ClusterIP passes validation, but the egress NetworkPolicy would
  name the ClusterIP. Kubernetes leaves policy matching of Service addresses
  undefined, so expect the call to be dropped. This form is untested, and the
  address changes whenever the Service is recreated.

[#1305](https://github.com/os-santiago/ai-sdlc/issues/1305) tracks an
in-cluster form (a Service reference, a selector-based egress rule and service
CA trust).

What works today is exposing the model through a Route with a publicly
trusted certificate, for example when the cluster's ingress certificate comes
from a public CA:

```json
{"adapter": "openai", "url": "https://team-model-models.apps.cluster.example.com/v1/chat/completions",
 "model": "team-model", "cidr": "", "port": 443, "seconds": 300, "directAnswers": true,
 "callSeconds": 330, "reviewCallSeconds": 170, "credentialSecret": ""}
```

- If the Route's name resolves to a **private** address from the pods (an
  internal ingress load balancer), put that address in `cidr`, for
  example `"cidr": "10.0.12.34/32"`. A name with several addresses lists them
  all (see [Network](#network-egress-and-allowlists)).
- With token authentication on the InferenceService, put the accepted token in
  the credential file. A token with an expiry must be
  [rotated](#rotate-the-token) before it expires.
- If the installer host cannot resolve or reach the Route, skip the probe:
  set `"skipModelProbe": true` in the `install` block of the OpenShift
  configuration (not in the endpoint document, which refuses unknown fields),
  or pass `--skip-model-probe` to `./install.sh local`. The gateways' startup
  benchmark still checks the endpoint from inside the cluster.

## (c) A hosted provider behind a private CA

A hosted OpenAI-compatible provider reached over a VPN often combines four
things: a path prefix, a certificate from the organization's CA,
load-balanced DNS with several private addresses, and newer models that
refuse `temperature`. One document covers them:

```json
{"adapter": "openai", "url": "https://models.internal.example/oai/v1/chat/completions",
 "model": "team-model", "cidr": ["10.0.12.34/32", "10.0.12.35/32", "10.0.13.7/32"], "port": 443,
 "seconds": 300, "directAnswers": false, "omitSamplingParameters": true,
 "callSeconds": 330, "reviewCallSeconds": 170, "credentialSecret": ""}
```

With the preset: `./install.sh model-upstream openai-compatible --url
https://models.internal.example/oai/v1/chat/completions --model team-model
--cidr 10.0.12.34/32 --cidr 10.0.12.35/32 --cidr 10.0.13.7/32
--omit-sampling-parameters`. Add its CA with `--model-upstream-ca-file`
(`install.modelUpstreamCaFile`), see [Private CA](#private-ca-internal-endpoints).
To list the addresses, resolve the name from a host on the same network as
the cluster, for example `getent ahostsv4 models.internal.example`.

### Sampling parameters

`"omitSamplingParameters": true` (optional, default `false`) removes
`temperature` from every request sent upstream: the installer's preflight
probe, the gateways' startup benchmark and every generator and reviewer
call apply the same rule (`runtime/k8s/tools/upstream_policy.py`). Use it
for a model that answers `400 temperature is deprecated for this model` or
similar. The chart sets `AI_SDLC_MODEL_UPSTREAM_OMIT_SAMPLING=true` on both
gateways only when it is on.

## Credentials

- The token lives only in a file you own: `--model-credential-file` or
  `install.modelCredentialFile`. Never put it on a command line, in the
  endpoint document, or in the OpenShift configuration. The document refuses
  unknown fields such as `apiKey`, and says so.
- The installer reads the file and stores the token in the installer-owned
  Opaque Secret `ai-sdlc-model-upstream-credential` (key `credential`) in
  `ai-sdlc-runtime`. It sends the value to the API server on standard input,
  and the Secret is mounted only into the gateway containers. The token is
  never printed or logged. Error messages redact token-like words and a
  provider's echo of the rejected key: the whole key, or any word that holds
  its first or last 4 or more characters (a masked `sk-ab12...` or
  `...wxyz`).
- `./install.sh plan` takes no credential and refuses
  `--model-credential-file`.
- A later run with a **different** file is refused until you ask for a
  rotation.

### Rotate the token

1. Issue a new key at the provider. Keep the old one valid if the provider
   allows two at once.
2. Write the new key to the file the configuration names, with mode 0600.
3. Replace the Secret and roll the gateways:

   ```bash
   ./install.sh openshift up --config ocp.json --refresh-model-credential
   # without openshift up: ./install.sh local ... --model-credential-file NEW --refresh-model-credential
   ```

4. Revoke the old key. Calls that still use it fail with 401 until the
   gateways have rolled.

## Private CA (internal endpoints)

Some organizations serve their model endpoint inside the corporate network,
for example an internal Models-as-a-Service reached over a VPN, with a
certificate issued by the organization's own CA. The gateways reject such a
certificate by default. Declare the CA explicitly:

1. Get the CA certificates in PEM form from your PKI team or your
   organization's published trust bundle. You need the CA that issued the
   endpoint's certificate: its root, or the issuing intermediate. To see the
   chain the endpoint presents (the issuer names, not a trust decision):

   ```bash
   openssl s_client -connect models.internal.example:443 -servername models.internal.example -showcerts </dev/null
   ```

   Do not take the trust anchor from that output on trust. Get it from a
   source you already trust and compare its fingerprint
   (`openssl x509 -in internal-ca.pem -noout -fingerprint -sha256`).

2. Name the file next to the endpoint document:

   ```json
   "install": {"profile": "verification", "modelUpstream": "model/model-upstream.json",
               "modelCredentialFile": "model/model-credential",
               "modelUpstreamCaFile": "model/internal-ca.pem", "...": "..."}
   ```

   With `./install.sh plan` or `./install.sh local`, pass
   `--model-upstream-ca-file model/internal-ca.pem`. The endpoint document
   itself does not change, for example
   `"url": "https://models.internal.example/v1/chat/completions"`. When the
   name resolves to private addresses from the pods (typical behind a VPN),
   put every one of them in `cidr`, as in
   [example (c)](#c-a-hosted-provider-behind-a-private-ca).

What the option does:

- **Exclusive trust for this connection only.** The bundle replaces the
  system trust store for the gateways' upstream connection and for the
  installer's preflight probe. It is not added to the system store: the
  endpoint is trusted only through the CA you declared, so a certificate from
  any public CA is refused for it. No other connection, in the gateways or
  anywhere else, changes its trust. Each certificate in the bundle is a trust
  anchor, so declaring the issuing intermediate alone narrows trust further.
- **Unchanged checks.** The certificate must still be valid for the URL's
  host name. TLS 1.2 or later, no redirects, and no proxies still apply.
- **Validated before any effect.** The file must be PEM text holding only
  `CERTIFICATE` blocks, at most 16 certificates and 64 KiB, each an X.509
  certificate with `basicConstraints CA:TRUE`, without duplicates. A private
  key, any other PEM block, a server (non-CA) certificate, DER or other
  content is refused with a message that names the problem and the
  certificate's position, never the content. The model upstream must be
  `https://`. `./install.sh plan` runs the same validation and reports the
  bundle in `modelUpstream.caBundle`.
- **Delivery.** The chart renders the bundle into the ConfigMap
  `ai-sdlc-model-upstream-ca` in `ai-sdlc-runtime` (CA certificates are
  public, so it is not a Secret). The ConfigMap is mounted read-only only into
  the `model-gateway` containers of the worker and the verifier. Its SHA-256
  is a pod-template annotation, so replacing the file and rerunning `up` (or
  `local`) rolls the gateways. It is also recorded in `installation.json`:

  ```json
  "modelUpstreamCA": {"configMap": "ai-sdlc-model-upstream-ca", "sha256": "3f1c...", "certificates": 1}
  ```

- **Rotation.** Before the endpoint switches to a certificate from a new CA,
  put both CAs in the file, rerun `up`, switch the endpoint, then remove the
  old CA and rerun `up`. Removing `install.modelUpstreamCaFile` returns the
  gateways to the system trust store.

A gateway whose bundle is unreadable or invalid does not start. Its
termination message is `model upstream CA bundle unavailable`.
`./install.sh doctor --probe-model-upstream` does not read the bundle, so it
skips its host probe with `model-upstream-private-ca`, and the gateways'
startup benchmark checks the endpoint from the cluster.

Not covered:

- The model-upstream runtime switch and the release refresh upgrades
  (`tools/*runtime_upgrade.py`) do not carry a bundle. Both refuse an
  installation that recorded one, naming the bundle, instead of dropping
  it; rerun `up` (or `local`) instead.
- The vulnerability intake's optional model triage
  ([vulnerability intake](../architecture/vulnerability-intake.md),
  `triage-method=model`) trusts only the system store. Its renderer refuses
  `--model-upstream-ca-file` and an upstream document that names a bundle.
  `./install.sh` installs the intake with deterministic triage, which calls
  no model, so the bundle does not apply there.
- `./install.sh doctor` inspects kind installations only. On OpenShift it
  reports `platform-not-supported`, so its model-upstream check, including
  the `model-upstream-private-ca` skip, does not run there. In-cluster Services signed by the OpenShift
service CA are tracked in
[#1305](https://github.com/os-santiago/ai-sdlc/issues/1305).

## Network: egress and allowlists

- **From the cluster.** Only the worker and verifier pods, which run the
  gateways, reach the model. For an HTTPS endpoint with `cidr` empty, they use
  the chart's existing rule: TCP 443 to any **public** address. Private,
  loopback, link-local and CGNAT ranges are excluded. A name that resolves to
  a private address needs that address in `cidr` (on 443). A name behind
  load-balanced DNS (several A records) needs **every** address: `cidr` then
  takes a list of up to 8 distinct private addresses or small networks in
  canonical form (IPv4 `/24` or narrower, IPv6 `/120` or narrower), for
  example `"cidr": ["10.0.12.34/32", "10.0.12.35/32", "10.0.13.7/32"]`. The
  chart renders every entry into the worker and verifier egress
  NetworkPolicy (`modelGateway.upstream.cidrs`). An address left out is
  dropped by the policy, and each connection then waits out its connect
  timeout on it before trying the next address, so calls stall for tens of
  seconds or fail. Before any request the installer resolves the name from
  its host (within 5 s) and compares the answers with what the policy
  admits: the listed networks, and public IPv4 addresses through the public
  rule. When some answers fall outside, it warns
  (`model-upstream-egress-mismatch`) and names them; when the document lists
  addresses and none of the answers is admitted, it stops. An IPv6 answer
  is admitted only by a listed IPv6 network. With `cidr` empty, private
  answers (IPv4 or IPv6) only warn, since the host may resolve the name
  differently from the cluster, and public IPv6 answers are not reported. `--skip-model-probe`
  (`install.skipModelProbe`) also skips this check, for a host whose DNS
  differs from the cluster's. Names are resolved through cluster DNS. The chart does not filter by name: to limit
  egress to your endpoint's name, use your cluster's own controls, such as an
  OpenShift `EgressFirewall` on `ai-sdlc-runtime`.
- **At your endpoint.** If it admits callers by source address, allow the
  cluster's egress addresses: the nodes' public egress, or your EgressIP or
  NAT gateway. While `./install.sh local` or `openshift up` runs, also allow
  the installer host, which sends the probe, or skip the probe
  (`install.skipModelProbe` on OpenShift, `--skip-model-probe` with `local`). The
  `modelBridge` block automates such an allowlist only for the maintainer's
  local Caddy kit. It does not apply to your endpoint.

### Private HTTP endpoints

A model on a private network outside the cluster, such as a GPU host in the
same VPC, can use
`http://10.0.5.20:8000/v1/chat/completions` with `"cidr": "10.0.5.20/32",
"port": 8000`. The chart then opens exactly that address and port. Plain HTTP
names one literal address, so its `cidr` is that one address (a one-entry
list is accepted too). Plain HTTP
encrypts neither the token nor the prompts, so use it only on an isolated
network.

## Size and time limits

| Limit | Value | Behaviour |
|---|---|---|
| Request from the generator or reviewer | 128 KiB | Larger requests are refused with 400 before any upstream call. The mailbox compacts older tool results to stay under it. |
| Body sent upstream | 144 KiB, or `maxRequestBytes` when lower (32 KiB to 16 MiB; values above 144 KiB have no effect) | Older tool results are compacted to fit, and the newest stays verbatim. An upstream 413, or a 400 that names a size bound, is retried once per attempt at three quarters of the size, so once in each attempt the call's transient retries run. If it still does not fit, the gateway answers `upstream-request-too-large`. |
| Answer | 256 KiB per completion | Larger answers fail as `oversized`. |
| `seconds` | 30 to 570 (default 300) | The ceiling of one upstream call. The benchmark derives the timeout actually used. |
| `callSeconds` | max(60, `seconds` + 20) to 600 (default 330) | The generator's window per call. |
| `reviewCallSeconds` | 60 to 180 (default 170) | The reviewer's window per call. |
| Transient failures | Retried inside the same call while its retry window lasts (`modelGateway.retryWindowSeconds`, default 60 s of waiting, 0 to 600, 0 turns it off) and at least 30 s of its budget remain after the wait | Applies to 429, 502, 503, 504, 529 and connection failures (refused or reset, DNS, timeout). The waits are about 2, 5, 10, 20 and then 30 s with jitter (a 429's first wait is 2-5 s), the last one cut to the window's end, so a bridge outage of about a minute and a token-paced provider's 10-15 s pause are waited out. A `Retry-After` is a lower bound for the wait; one longer than what is left of the window or the budget is not waited. A call the upstream is pacing (it answered 429) is retried while its own budget lasts rather than the window (issue #1816). This also covers a 502 that follows the pacing. Each wait is clamped to leave the response margin, and an `x-ratelimit-reset` hint lengthens a wait up to 30 s ([paced calls](model-gateway-adapters.md#paced-calls-retry-by-budget)). A 502 with no 429 before it, and any connection failure, keep the window. A call that still fails with 429, or a paced call that runs out of budget (`"retryStop": "budget-exhausted-while-paced"`), stops as `model-provider-rate-limited`, which the flow console and the stop comment name. So does a paced call whose last answer runs into the deadline because of its paced waits (`deadline-after-pacing`, issue #1849). The waits must be at least 10 % of the budget and at least 30 s, and the slowest recent answer must not have fit the attempt's budget while it would have fit with the waits given back. A deadline on a budget longer than every recent answer stays `model-provider`. Every `model-call` event, also a failed or abandoned one, carries the retry fields when the call retried or waited. A caller that disconnects ends the waits. 401, 403 and 404 are never retried, and neither is a 400, except the size-bound 400 in the row above. The gateways' startup benchmark retries each of its calls the same way, and times only the attempt that answered: the waits never inflate the derived timeout. Its profile records them (`transientRetries`, `retryWaitSeconds`). |
| Transient failures at install | The same statuses, `Retry-After` lower bound, backoff and retry window, while at least 5 s of the probe's 30-second window remain after the wait | The preflight probe retries a 429, 502, 503, 504 or 529 answer like the gateways do. A refused connection, a name that does not resolve and a TLS failure are reported at once, so a wrong address is named without waiting; a timeout or a lost connection is attempted again inside the window, up to 3 attempts ([bounded retry](model-gateway-adapters.md#model-upstream-availability), #1696). The reported `seconds` excludes the waits; `retries` and `retryWaitSeconds` record them. |

## Verify

1. **Offline.** `./install.sh plan --model-upstream model-upstream.json ...`
   validates the document and reports what `local` will probe:

   ```json
   "modelUpstream": {"url": "https://models.example.com/v1/chat/completions", "model": "team-model",
                     "probe": "before-chart", "seconds": 30, "attempts": 3,
                     "credential": "model-credential-file"}
   ```

2. **Preflight probe.** Before it changes the installation, `./install.sh
   local` sends two completion requests from the installer host, with your
   token: a minimal reachability call, then the gateway benchmark's streamed
   tool call. It prints the result on standard error. `openshift up` runs
   it at its installer step, after the operators and the sandbox:

   ```json
   {"modelUpstreamProbe": {"url": "https://models.example.com/v1/chat/completions", "model": "team-model",
                           "result": "reachable", "httpStatus": 200, "seconds": 0.4}}
   ```

   A failure stops the installation with the class, the status, the
   provider's own message (redacted) and the likely cause. The cause names
   the `./install.sh local` flag and, for OpenShift, the configuration key
   that `openshift up` turns into it, for example:

   ```text
   Installation failed: Model upstream unavailable (model-upstream-unavailable): http-status: HTTP 401:
   Incorrect API key provided: [redacted]; likely cause: the upstream refused the credential: pass
   --model-credential-file (OpenShift: install.modelCredentialFile) with one bearer token the endpoint
   accepts as "Authorization: Bearer <token>" (docs/operations/bring-your-own-model.md#troubleshooting); ...
   ```

3. **Gateways ready.** Each gateway benchmarks the model before it reports
   ready and logs the measured profile:
   `oc logs -n ai-sdlc-runtime deploy/ai-sdlc-worker -c model-gateway`
   shows `{"event": "model-benchmark", "profile": {"toolCall": true,
   "timeoutSeconds": ...}}`. `./install.sh doctor` reports the
   `model-upstream` check.

The probe sends a minimal non-streaming request, then the gateway
benchmark's first call as the gateway sends it: streamed with
`stream_options.include_usage`, the `read_file` tool and the document's
`directAnswers` setting. Both requests share one 30-second window, and the
second asks for up to 128 answer tokens: a slow local model that answers the
streamed call only near the deadline is refused at install as `timeout`
where the reachability request alone still passed. A non-SSE answer is read
as buffered JSON, the same
fallback the gateway applies. An endpoint that rejects the streamed request
shape, never proposes `read_file` as the first tool call, or refuses
`max_tokens` is refused at install with the class named in the table below
([#1306](https://github.com/os-santiago/ai-sdlc/issues/1306)).

## Troubleshooting

Where each failure shows up: in the **probe** (installer output), in the
**benchmark** (the gateway's termination message, `model-upstream-unavailable:
model unavailable (upstream HTTP 401) after 5 startup benchmark attempts`), or
in a **call** (the gateway's `model-call` event, `reason` and
`upstreamStatus`).

| Symptom | Likely cause | Fix |
|---|---|---|
| 401 | No token, a wrong token, or a header style other than Bearer | Check the credential file; rotate with `--refresh-model-credential`. For `api-key` or `x-api-key` providers, put an OpenAI-compatible proxy in front. |
| 403 | The key is valid but has no access to this model or project, or a source-address allowlist rejects the cluster | Grant model access; allow the cluster's and the installer host's egress addresses. |
| 404 | Wrong `model` name, or the URL is not the service's full Chat Completions path | Fix `model`; use the full path, with the provider's prefix if it has one (`/oai/v1/chat/completions`). |
| 400 | The request shape is refused, for example `max_tokens`, `stream_options`, `tools` or `temperature` (`temperature is deprecated for this model`) | Use a model and server with streaming and tool calling (vLLM: `--enable-auto-tool-choice`); see #1306. For a model that refuses `temperature`, set `"omitSamplingParameters": true`. |
| `streaming-unsupported` (probe) | A 400 named `stream` or `stream_options` | The gateway sends every call with `stream: true` and `stream_options.include_usage`; make the server or proxy accept them. A non-SSE answer is still read as buffered JSON, like the gateway reads it. |
| `tool-calls-unsupported` (probe) | The answer's first tool call was not `read_file`, none was proposed, or a 400 declined tool calling (vLLM without the flag answers `"auto" tool choice requires --enable-auto-tool-choice`) | Enable tool calling on the server (vLLM: `--enable-auto-tool-choice --tool-call-parser <parser for the model>`), or use a model that supports tool calling. |
| `parameter-unsupported` (probe) | A 400 named `max_tokens`, on either probe request | Use a model that accepts `max_tokens`; models that require `max_completion_tokens` instead are not supported. |
| `upstream-status` (call) or `http-status` 204/206 (probe) | The upstream answered a 2xx other than 200 or 202, so no complete completion | Point the URL at the synchronous Chat Completions endpoint. 200 and 202 with a complete answer are both accepted (#1829); a buffered 202 must name a final `finish_reason` (`stop` or `tool_calls`), and a 202 that ends before any stream event is not retried (a 202 stream cut off after content is retried like 200). |
| 413 | A proxy limits request bodies below 144 KiB | Raise the proxy's limit, or declare it as `maxRequestBytes`. Calls then compact older tool results, and only a request that still does not fit fails as `upstream-request-too-large`. |
| 429 | Rate limit or quota | Raise the quota or concurrency for the number of gateways. A `Retry-After` of up to 30 s is honoured before each retry, by the probe, the benchmark and every call. A probe still refused after its retries says so: `(after 5 transient retries, ... s waited)`. |
| `model-upstream-egress-mismatch` | The endpoint's name resolves (from the installer host) to addresses that `cidr` does not list | List every address in `cidr` (see [Network](#network-egress-and-allowlists)), or skip the check when the host's DNS differs from the cluster's. |
| `timeout` (probe) or `deadline` (call) | The endpoint is unreachable, overloaded or too slow for the window | Check the address and firewalls. Raise `seconds` and `callSeconds` within their bounds, or use a faster model. |
| `model-benchmark-failed: model too slow ...` | The derived timeout exceeds `seconds` | Use a faster model, or raise `seconds` (up to 570). |
| `model-benchmark-failed: model did not propose a valid tool call` | Tool calling is off or unsupported | Enable tool calling on the server or choose another model. |
| `tls` | Certificate not valid for the name, from a private CA that is not declared, or, with a declared bundle, not issued by a CA in it | Use a certificate valid for the name. For a private (internal) CA, pass its CA certificates with `install.modelUpstreamCaFile` (`--model-upstream-ca-file`); with a bundle already set, include the CA that issued the server certificate (see [Private CA](#private-ca-internal-endpoints)). |
| `name-resolution` | The installer host cannot resolve the name | Fix DNS, or skip the probe when only the cluster can resolve it (`install.skipModelProbe` on OpenShift, `--skip-model-probe` with `local`). |
| `Exact reviewed model upstream document required: ...` or `... bounded settings: ...` | The document is invalid | The message names the missing, unknown or out-of-range field and its bound. |

See also [model gateway adapters](model-gateway-adapters.md) for the gateway
internals and [OpenShift](openshift.md) for the rest of the configuration.
