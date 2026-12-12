# Try ai-sdlc on your repository (alpha)

This guide installs ai-sdlc on a local kind cluster and delivers one issue in
your repository. It takes about 30 minutes on Linux amd64 with Podman or
Docker, Python 3.11 or later, and about 16 GB of free memory.

## 1. Prerequisites

- **GitHub:** a repository you administer, with one CI workflow whose check
  must pass before a merge (for example a `test` job). The `gh` CLI must be
  logged in as an account with admin rights on it. That account is the
  authorized issue actor, and the runtime publishes with its credential.
- **Model service:** either the bundled Codex CLI with a local Codex login
  file (`--codex-auth-file`), or one OpenAI-compatible endpoint, such as vLLM,
  llama.cpp, LiteLLM, a hosted API or the
  [local simulator](../tools/local_model_service/README.md). With the Codex CLI,
  a fresh installation needs the login file, because it creates the model
  credential Secret; you can omit it only when that Secret already exists and you
  do not pass `--refresh-model-credential`. With an OpenAI-compatible endpoint
  (`--model-upstream`), `./install.sh local` needs no Codex login (the
  prepared Konflux configuration path still requires it).
- **Toolchain:** a container image pinned by digest that runs your tests
  offline. Dependencies must be vendored or present in the image.

## 2. Write the project manifest

Start from [`examples/ai-sdlc-sample.project.json`](../examples/ai-sdlc-sample.project.json)
and read [project manifest installation](operations/project-manifest-installation.md).
Set the repository, the toolchain image and test command, the test file globs,
the paths a change may touch, and your required check (context and GitHub App
ID, which is `15368` for GitHub Actions). Add a JUnit report path if your tests
can produce one; it makes verification decisions strong instead of weak.

## 3. Describe the model service (OpenAI-compatible endpoint only)

Skip this step if you use the bundled Codex CLI. For an OpenAI-compatible
endpoint, write a document like one of these. A service on a private address
over plain HTTP, reachable from the kind node:

```json
{"adapter": "openai", "url": "http://10.89.0.1:18090/v1/chat/completions", "model": "your-model",
 "cidr": "10.89.0.1/32", "port": 18090, "seconds": 300, "directAnswers": false,
 "callSeconds": 330, "reviewCallSeconds": 170, "credentialSecret": ""}
```

Or a service over HTTPS on port 443 with a DNS name, usually with a bearer
token in a file that you pass with `--model-credential-file`:

```json
{"adapter": "openai", "url": "https://models.example.com/v1/chat/completions", "model": "your-model",
 "cidr": "", "port": 443, "seconds": 300, "directAnswers": false,
 "callSeconds": 330, "reviewCallSeconds": 170, "credentialSecret": ""}
```

Or generate the document (and, when needed, the credential file, mode
0600) with a preset. The key is read from an environment variable, a file
(`--key-file`) or a no-echo prompt, and is never printed:

```bash
./install.sh model-upstream anthropic --output-dir ~/.config/ai-sdlc            # ANTHROPIC_API_KEY
./install.sh model-upstream openai-compatible --url https://models.example.com/v1/chat/completions \
  --model your-model --output-dir ~/.config/ai-sdlc                              # OPENAI_API_KEY, or --no-key
./install.sh model-upstream local-bridge --output-dir ~/.config/ai-sdlc \
  --pass-env CLAUDE_CODE_USE_VERTEX --pass-env ANTHROPIC_VERTEX_PROJECT_ID \
  --pass-env CLOUD_ML_REGION --pass-env GOOGLE_APPLICATION_CREDENTIALS          # Claude CLI with Vertex on the host
./install.sh model-upstream remote-bridge --url https://model.example.net/v1/chat/completions \
  --output-dir ~/.config/ai-sdlc/remote-model                                    # that service, for a remote cluster
```

`remote-bridge` serves a cluster that is not on this host: the service listens
on loopback with a required token, and a TLS front end publishes it; see
[Expose the local model service to a remote cluster](operations/remote-model-bridge.md).

The local model service starts the CLI with a minimal environment, so name
every variable the CLI needs with `--pass-env`. The values stay in the
host environment of the service and are not written to the configuration.
A Claude subscription login needs none of these variables.

It prints the flags for `./install.sh local`: `--model-upstream` and, when a
credential was written, `--model-credential-file`. `plan` takes only
`--model-upstream`; the credential file is accepted only by `local`. `anthropic` uses Anthropic's OpenAI-compatible endpoint
(the installation document accepts only the `openai` adapter); that endpoint
has not yet been exercised live with this preset. `./install.sh local` probes it once
before changing anything; confirm it with a first test delivery
before relying on it. `local-bridge`
also writes the configuration of the
[local model service](../tools/local_model_service/README.md) and a random
local token shared by the service and the gateways (not a provider key);
start the service before installing. Every generated document is checked
with the installer's own validator.

The service binds to the kind bridge address (`10.89.0.1` by default), which
exists only once the container network `kind` exists, and `./install.sh local`
probes the service before it creates the cluster. On a new host, create that
network first (kind reuses an existing network named `kind`), for example
`podman network create kind --subnet 10.89.0.0/24` (or `docker network create
kind --subnet 10.89.0.0/24`). If a `kind` network already exists, read its
gateway with `podman network inspect kind` and pass it as `--bridge-address`.

Plain HTTP is accepted only for a literal private address. For anything else
(a private CA, another port), run a relay on the host. See
[two endpoint forms](operations/model-gateway-adapters.md#two-endpoint-forms).

At startup each model gateway benchmarks the model and derives a call timeout
`T` (at most `seconds`). Work starts only when `T + 20` fits the window:
`T + 20 <= callSeconds` for generation, and `T + 20 <= reviewCallSeconds` for
review. With the values above, a model measured at more than 150 s can
generate but will never be reviewed. Check the `model-benchmark` line in each
gateway's log (`timeoutSeconds`), then choose a faster model or raise the
windows. See [model gateway adapters](operations/model-gateway-adapters.md).

## 4. Install

With an OpenAI-compatible endpoint:

```bash
./install.sh local --cluster my-eval --repository OWNER/REPO \
  --environment ai-sdlc-production --profile verification \
  --independent-review --publication --merge --review-repair \
  --github-auth gh-cli \
  --model-upstream upstream.json --project-manifest manifest.json
```

Add `--model-credential-file token.txt` when the service needs a bearer token.
With the bundled Codex CLI, replace `--model-upstream upstream.json` with
`--codex-auth-file ~/.codex/auth.json`.

A slow model, for example a local model on an integrated GPU, can run out of
the default generation budget of 600 seconds and 24 tool steps. Add
`--generation-seconds 900` (600-1800; a hosted model bridge at about one
minute per call may need 1800, at the cost of up to 30 minutes of wall-clock
time per generation) to the first installation and, with an
OpenAI-compatible endpoint only, `--generation-steps 32` (24-64; 48 allows up
to 1.5 times the model calls of 32 on hard issues, and 64 twice). Repeat them
on every later run of the same command; changing them afterwards requires a
reinstallation.
If the model falls back to rewriting whole files and its answers stop as
`truncated`, add `--generation-answer-tokens 8192` (4096-8192, OpenAI-compatible
endpoint only), so one answer can hold a whole-file rewrite of most files
publication accepts. Repeat it on every later run in the same way.
See [selecting the generation budget](operations/candidate-runtime.md#selecting-the-generation-budget).

The first run creates the native merge rule on GitHub, then stops and prints
its ID. Set `merge.rulesetID` in the manifest to that ID and run the same
command again. With an OpenAI-compatible endpoint, wait until both model
gateways report their startup benchmark before you file work. The bundled
Codex CLI has no benchmark.

## 5. Deliver an issue

1. Create the trigger label `ai-sdlc:shadow` in your repository.
2. Open an issue with an `## Acceptance criteria` section of bullet points.
3. Add the label to the issue, as the authorized actor.

The runtime admits and plans the issue, then generates, verifies and reviews a
candidate. It opens a pull request and merges it once your required check
passes. Every stop is fail-closed. To retry after a stop, remove the label,
wait about 30 seconds, and add it again as the authorized actor. The new label
event is admitted and planned as a new work item, which gets a fresh execution.

## 6. Know the limits

Read the [alpha release notes](releases/v0.1.0-alpha.1.md) before relying on a
result.
