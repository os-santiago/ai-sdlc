# Local model-as-a-service simulator (development only)

AI-SDLC depends on exactly one external capability: a model-as-a-service
reached through a standard API. Every other part of the SDLC flow is
provided by AI-SDLC's own components: admission, planning, isolated
generation, behavior verification, independent review, repair, publication,
build, provenance and deployment.

When no hosted model service is available, `agent_cli_openai_service.py`
simulates one on the developer host. It serves the standard OpenAI Chat
Completions API and translates each call to a local agent CLI, Claude Code,
used purely as a completion model. The installation in kind does not know about
the CLI. It uses the regular `openai` gateway adapter against this endpoint,
like any other model service. No agent CLI, provider credential or wrapper
code enters the cluster or its images.

```
ai-sdlc (kind)  --OpenAI API (allowlist/token)-->  host service  -->  claude -p (no native tools)  -->  provider
  worker/verifier gateways (openai adapter)   10.89.0.1:18090     per call, isolated        host credentials
```

## Contract

- `POST /v1/chat/completions`: an OpenAI request becomes a `chat.completion`
  with native `tool_calls` and `usage`. A request with `stream: true` (and
  optionally `stream_options: {"include_usage": true}`) gets the same answer
  framed as server-sent events: the CLI answers at once, so only the framing
  changes. The gateway's `openai` adapter streams to guard local models.
- `GET /v1/models`: the configured aliases.
- Authentication: a local bearer token (`tokenFile`, not a provider key),
  and/or an allowlist of client addresses (`allowedClients`, for example the
  kind node on the bridge; reloaded when the configuration file changes). The installation's credential inventory is
  closed, so until the installer manages a service Secret, use the client
  allowlist. Inside the cluster, the chart's egress policy (enforced only
  when the cluster's network plugin applies NetworkPolicy) selects pods, not
  containers: every container sharing a gateway pod's network, such as
  `verifier` beside `model-gateway`, can reach the endpoint, and an address
  allowlist cannot tell them apart. In kind, pod traffic to the bridge is
  usually masqueraded to the node address, so allowlisting the node admits
  every pod and process on that node: allowlist-only access is no stronger
  than NetworkPolicy enforcement. Where access must be limited to the
  gateway itself, use an independent credential (`tokenFile`) held only by
  the gateway.
- Token rule: `tokenFile` is required unless the service listens on one
  private, non-loopback address (RFC 1918 or IPv6 unique local, such as the
  kind bridge or a LAN address) and every `allowedClients` entry is such an
  address too. On loopback, on every interface (`0.0.0.0`, `::`) or on a
  public address the service refuses to start without a token: a reverse
  proxy or tunnel on the host makes every internet caller arrive from
  `127.0.0.1`, so an address allowlist cannot tell them apart. A hot
  allowlist reload that would break the rule is refused
  (`allowlist-reload-refused`). A tokenless allowlist may still name this
  host's own addresses (the kind bridge configuration lists its gateway); the
  service then logs `tokenless-allowlist-includes-host` at start, because any
  local process, or a local proxy or tunnel pointed at that private address,
  is admitted without the token. Never point a proxy or tunnel at a tokenless
  service.
- Limits: `concurrency` completions at once (1-64, default 2; saturation is
  429 without `Retry-After`), `rateLimitPerMinute` completions per client
  address in any 60-second window (1-6000; opt-in: without the key there is
  no limit, and the `remote-bridge` preset writes 60; 429 with
  `Retry-After`; only valid, authorized requests that got a slot count), and
  256 KiB per request body (413 above it; the runtime gateway sends at most
  144 KiB, issue #1015). Behind a proxy all callers share the proxy's
  address, so the rate limit applies to the whole service.
- Logging: a refused request logs `request-refused` with the reason
  (`unauthorized`, `rate-limited`) and the client address, at most 10 lines
  per reason per minute (then one `request-refused-suppressed` count); a
  completion logs sizes and shapes. Headers, the token and prompts are never
  logged, and the `Server` header names no software version.

Each call runs `claude -p` in a fresh empty directory with a minimal
environment:
- no native tools (`--tools ""`); the model can neither read files nor run
  commands;
- no session, settings, hooks, MCP servers, slash commands or CLAUDE.md;
- structured output (`--json-schema`, on by default): the schema, built per
  call, describes one turn: `content` and at most eight `requested_actions`
  whose `action` is one of the offered names. The CLI gives the model a single
  internal tool that only returns that object; it reads nothing and runs
  nothing. The turn is taken from the CLI's `structured_output` and validated
  strictly and by the same completion contract as the gateways (tool
  allowlist, object arguments and size bounds). If the model never produces a
  valid structured output (`error_max_structured_output_retries`), its text
  is parsed as below; it is an invalid turn, not a backend failure;
- text answers (structured output off, or the fallback above) must hold one
  JSON turn: either at the start (after an optional opening fence; text after
  the object, such as a continuation the model imagined, is ignored) or as
  the only ```` ```json ```` fenced block, whose surrounding prose or stray
  markup is ignored. Several fenced JSON blocks, a block that is not exactly
  one strict JSON object, turn-looking JSON or another fence outside the
  block, or text imitating this call's transcript markers are refused. A
  plain answer with no structure is a content-only (final) turn. Any other
  structured-looking answer, or one that ends by announcing an action it
  never requested, is retried once within the call's time budget and then
  answered with 502. Every refused answer is logged as `"valid": false`.

Why structured output: models trained to call tools may write tool-call
markup they cannot use. After the switch to `claude-sonnet-5-5`, half the
completions of one run were refused: the model wrote prose, `<invoke ...>`
or `<invoke_placeholder>` lines and then a fenced JSON turn, or markup only
(issue #1104). With `--tools ""` alone, the model had no tool to answer
through. Set `"structuredOutput": false` in the configuration to return to
text-only answers.

The agent's system messages go in the system prompt. Transcript turn headers
carry a random per-call marker, so text inside files or tool results cannot
impersonate a turn. Backend failures return 502, invalid requests 400 and
saturation 429.

## Run

```json
{"address": "10.89.0.1", "port": 18090, "allowedClients": ["10.89.0.5"],
 "binary": "/root/.local/share/claude/versions/2.1.329", "seconds": 300, "concurrency": 2,
 "models": {"claude-sonnet": "sonnet"},
 "environmentValues": {"CLAUDE_CODE_USE_VERTEX": "1", "ANTHROPIC_VERTEX_PROJECT_ID": "<project>",
                       "CLOUD_ML_REGION": "global",
                       "GOOGLE_APPLICATION_CREDENTIALS": "/root/.config/gcloud/application_default_credentials.json"}}
```

```bash
python3 tools/local_model_service/agent_cli_openai_service.py --config /etc/ai-sdlc-local-maas/config.json
```

`structuredOutput` (boolean, default `true`) asks the CLI for the turn as
structured output; `false` keeps text answers only.

`seconds` bounds a whole completion, the invalid-turn retry included. Keep it
at or below the gateway's per-call budget (`upstream.seconds` in the
installation, and the derived timeout its benchmark serves): the gateway ends
the call at its own deadline, so a retry this service plans past it can never
finish. With `"seconds": 300` behind a 250-second gateway budget, a first
attempt refused after 71 seconds left its retry 179 seconds, not 229, and the
call failed as `deadline` (issue #1054; see
[upstream retries inside the gateway budget](../../docs/operations/executor-failure-diagnostics.md#upstream-retries-inside-the-gateway-budget)).

Bind only to the kind bridge address. In the installation, select the `openai`
adapter with `url: http://10.89.0.1:18090/v1/chat/completions`, `cidr:
10.89.0.1/32`, `port: 18090` and the model alias.

### A remote cluster

For a cluster that is not on this host (for example a disposable OpenShift
cluster), run the service on `127.0.0.1` with `tokenFile` and publish it on a
public DNS name with TLS on 443: `./install.sh model-upstream remote-bridge
--url https://NAME/v1/chat/completions` writes the upstream, the token and
this service's configuration (`127.0.0.1:18091`, its own unit and file
names, so it runs beside the kind bridge service on 18090). [`deploy/`](deploy/) holds a Caddyfile (ACME,
cluster egress allowlist, only the API paths), a Cloudflare Tunnel
configuration and hardened systemd units. The step-by-step guide, with the
router, firewall, CGNAT, token rotation and teardown steps, is
[Expose the local model service to a remote cluster](../../docs/operations/remote-model-bridge.md).

### The bridge address and the allowlist over time

With podman, the kind network's bridge interface (`podman1`, `10.89.0.1`)
exists only while a container is attached to the network: before the first
kind node starts, and after the last one stops, the address is gone (issue
#1125). The service handles this itself:

- `bindWaitSeconds` (integer 0-3600, default 120): at start, while the
  address is not on any interface (`EADDRNOTAVAIL`), the service retries
  every 2 seconds and logs `waiting-for-address` once; after the bound it
  exits with the error. Any other bind error (for example the port in use)
  fails at once.
- `rebindOnAddressLoss` (boolean, default `true`): while serving, the service
  checks every 5 seconds that the address is still present. When it
  disappears, the service closes its listener (`address-lost`) and listens
  again, without a limit, as soon as the address is back, so a bridge that
  goes down and up never leaves a dead socket.
- `allowedClients` is reloaded when the configuration file changes (its
  modification time, size or inode), so new kind node addresses take effect
  without a restart (`allowlist-reloaded`). Only the allowlist is reloaded;
  an invalid change is refused (`allowlist-reload-refused`) and the previous
  allowlist stays. Removing a non-empty allowlist (the key, `null` or `[]`)
  is refused as a hot change too: dropping the address restriction needs a
  restart. A listener reopened after the address returned keeps the
  last validated allowlist and shares the concurrency slots with calls still
  running from the previous listener. Every other setting needs a restart.

`./install.sh local` and quickstart add new node addresses to
`allowedClients` before the chart when you pass this file as
`--bridge-config PATH`, and otherwise check from each node that the service
admits it ([local model bridge](../../docs/quickstart.md#local-model-bridge)).

To keep the bridge up while no kind node runs, attach a tiny keeper container
to the network once:

```bash
podman run -d --name ai-sdlc-bridge-keeper --network kind --restart always registry.k8s.io/pause:3.10
```

As a systemd service, order the service after the keeper and restart it on
failure, so a bind that ran out of `bindWaitSeconds` is retried:

```ini
# /etc/systemd/system/ai-sdlc-local-maas.service (example)
[Unit]
Description=AI-SDLC local model service (development only)
After=network-online.target podman.service
Wants=network-online.target

[Service]
ExecStart=/usr/bin/python3 /path/to/ai-sdlc/tools/local_model_service/agent_cli_openai_service.py --config /etc/ai-sdlc-local-maas/config.json
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

## Evidence

An offline trial on Saferus issue #4 used the real executor profile (600 s /
24 steps) and reviewer profile (180 s / 8 steps):
- generation succeeded in 207 s, with only the three requested files changed
  and tests passing;
- the independent review approved in 122 s.

A JSON-serialized conversation exhausted its steps instead, and rewrote an
unrelated file from memory.
