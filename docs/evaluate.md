# Evaluate ai-sdlc with one command (draft)

> **Draft.** This page describes `./install.sh eval` as merged for M4
> (issue #920). Issue #921 completes it after the first timed run: measured
> durations, published evidence, and an external dry run.

`./install.sh eval --config eval.json` runs a reproducible evaluation: it
creates one fresh repository per corpus role, seeds the evaluation issues,
installs ai-sdlc on a fresh kind cluster, runs the battery and writes a
joined report per role. One configuration file drives all of it.

## What it does

For each repository role in the configuration (`go`, `python`, `java`), one
after the other:

1. **Corpus.** Creates `OWNER/ai-sdlc-eval-<role>-<runId>` from the corpus
   baseline tag (`tools/evaluation/eval_repos.py create`) and seeds the
   role's issues of [corpus v1](../tools/evaluation/corpus/v1/corpus.json)
   (`seed.py`).
2. **Cluster.** Recreates the kind cluster and installs ai-sdlc with the
   per-run repository's manifest (`eval_repos.py install`). The kit completes
   the installer's two-pass merge-ruleset step on its own.
3. **Caches** (`java` only). Fills the Tekton Maven cache through the reviewed
   pipeline, then seeds and seals the verification dependency cache.
4. **Run.** Runs the battery against the corpus (`run_battery.py --corpus`):
   expected deliveries must merge, and expected refusals must stop safely.
5. **Report.** Reads the runtime database read-only (`measure.yml`), fetches the
   flow console's `/api/factory` and `/api/work`, and joins everything
   (`eval_report.py`).

The image lock of the release is prepared once, before the first role.

The work itself is deterministic automation: the
[local-evaluation playbooks](operations/local-evaluation-automation.md) and
the existing tools. A model is used only where ai-sdlc uses one, for
generation and review.

## Prerequisites

- **Linux amd64 host** with podman (or docker) able to run kind, `git`, and
  Python 3.12 or later.
- **Ansible.** `eval` is not standard library only. Its front end
  (`tools/evaluation/kit.py`) is, but the run drives Ansible playbooks. On
  the first run the kit creates a virtual environment under
  `~/.cache/ai-sdlc/` (or `$XDG_CACHE_HOME`) and installs
  [`kit-requirements.txt`](../deploy/ansible/local-evaluation/kit-requirements.txt)
  into it with `pip --require-hashes`. That needs network access to PyPI
  once. To use your own Ansible instead, pass `--ansible-playbook PATH`. It
  must be the same ansible-core version.
- **GitHub CLI** (`gh`) logged in as an account that can create public
  repositories in the owner organization and push workflow files (`repo` and
  `workflow` scopes). Deleting the repositories afterwards also needs
  `delete_repo`. The same account is the installation's authorized actor: it
  labels the issues.
- **Model.** An upstream document for `./install.sh --model-upstream`, for any
  OpenAI-compatible service. If the service needs a key, also a credential
  file (`--model-credential-file`). The kit checks that both files exist but
  never reads them; only the installer does. See [adoption](adoption.md).
- **Images.** Either an image lock prepared earlier for the release
  (`release.imagesLock`, with `console-images.json` beside it), or a
  successful `containers` run of the release revision on `main`. In that case
  the kit writes the lock with `tools/install_images.py`.
- **Time.** A Java cell fills a Maven cache. Per-role durations will be
  published with #921.

## Configuration

The schema is [`spec/evaluation.schema.json`](../spec/evaluation.schema.json)
(`ai-sdlc.io/evaluation/v1`). Relative paths resolve against the
configuration file's directory. No field holds a credential: credential
files are named by path only.

[`examples/evaluation.json`](../examples/evaluation.json) is this sample. It
does not pass `--check` as shipped. Copy it to a directory of your own, set
`release.revision`, and create the files it names beside it:

- `images/images.lock.json` and `images/console-images.json`, the image lock
  of that revision (or replace `imagesLock` with `imagesRun`);
- `model-upstream.json`;
- `model-credential`. Remove `credentialFile` if your model needs no key.

```json
{
  "apiVersion": "ai-sdlc.io/evaluation/v1",
  "kind": "Evaluation",
  "runId": "20261201a",
  "release": {
    "revision": "<full commit of the release>",
    "imagesLock": "images/images.lock.json"
  },
  "owner": "os-santiago",
  "corpus": {"version": "v1", "roles": ["go", "python", "java"]},
  "model": {
    "upstream": "model-upstream.json",
    "credentialFile": "model-credential",
    "cell": "hosted-api"
  },
  "cluster": {"name": "ai-sdlc-eval-a", "provider": "podman", "workers": 2},
  "run": {"attempts": 2, "timeoutMinutes": 15, "settleMinutes": 5},
  "install": {
    "flags": {"generation-seconds": 900, "generation-steps": 32, "timeout": "25m"}
  },
  "output": "eval-20261201a"
}
```

| Field | Meaning |
| --- | --- |
| `runId` | Names the per-run repositories, `OWNER/ai-sdlc-eval-<role>-<runId>`. 1-32 lowercase letters, digits or inner hyphens |
| `release.revision` | Full commit whose tools and images run. It must include the evaluation kit (M4). When this checkout is at another commit, the tools and the corpus run from a worktree at the revision, under the output directory. The playbooks and the kit itself always run from this checkout |
| `release.tag` | Optional. Must resolve to `revision` in this checkout |
| `release.imagesLock` / `release.imagesRun` | At most one. A lock prepared earlier (release-lock mode; its image tag must be the revision), or the `containers` run to lock. With neither, the push run of the revision on `main` is looked up |
| `owner` | Owner of the per-run repositories |
| `corpus.roles` | Roles to evaluate, one cell each, in this order |
| `model.upstream`, `model.credentialFile` | Passed to the installer |
| `model.caFile` | Optional. PEM bundle of the CA certificates that sign an `https://` model upstream served under a private CA; passed as `--model-upstream-ca-file` (see [Private CA](operations/bring-your-own-model.md#private-ca-internal-endpoints)). The kit checks only that the file exists |
| `model.cell` | Model label of the cell in every report, for example `hosted-api` or `local-llama` |
| `cluster.name` | kind cluster, recreated for every cell. Only `ai-sdlc-eval-*` names are accepted. That is a naming restriction, not a protection. Without asking, the kit recreates only a cluster this run recorded installing. Deleting an existing installer-owned cluster that this run did not create needs `--confirm <name>@<cluster UID>`, which allows that exact cluster only (see [Run it](#run-it)). The installer's ownership checks still apply |
| `cluster.provider`, `cluster.workers` | `podman` (default) or `docker`; workers (default 2, at most 4 as the installer allows). The kit's default shared storage needs at least one worker; a `go` or `python` cell can drop it with the install flag `shared-storage: false`, a `java` cell cannot |
| `cluster.hostAllowlist` | Opt-in, `{"enabled": true, "keep": [...], "pruneNetwork": "..."}`: allowlist the node addresses in a host model service (`ai-sdlc-local-maas`) while the installer runs. Leave it out unless your host runs that service |
| `run.attempts`, `run.timeoutMinutes`, `run.settleMinutes` | Battery budget (defaults 2, 15, 5). A corpus definition's own timeout raises `timeoutMinutes` |
| `install.flags`, `install.roleFlags.<role>` | Extra `./install.sh local` flags, for all roles or one. `false` drops a kit default. The kit sets `cluster`, `provider`, `repository`, `project-manifest`, `images`, `model-upstream`, `model-credential-file`, `model-upstream-ca-file` and `workers` itself |
| `output` | Report directory of this run |

Each cell installs with these defaults:

- `--environment ai-sdlc-production` and `--profile verification`;
- `--independent-review`, `--publication`, `--merge` and `--review-repair`;
- `--github-auth gh-cli`, `--flow-console` and `--shared-storage`;
- for `java`, also `--tekton-ci` and `--dependency-proxy maven`.

Java cells never use external review repair; `eval_repos.py` refuses it.

## Run it

```bash
# 1. Preview: validates the configuration and prints every phase, the
#    installer command of each cell and the issues. Creates nothing.
./install.sh eval --config eval.json --check

# 2. Run.
./install.sh eval --config eval.json
```

`--check` warns when this checkout is not at `release.revision`. The issues
it lists come from this checkout's corpus, but the run uses the corpus and
tools at the revision. It also warns, with the exact `--confirm` value, when
an ownership record of the cluster exists that this run did not create.

**One run per cluster.** For each cell the kit holds a lock,
`<state>/ai-sdlc/<cluster>/eval-kit.lock`, so a second evaluation naming the
same cluster stops instead of recreating it. Before the caches, run and
report phases, the kit and the playbooks check two things. The live cluster
must be the one this run installed for the cell, identified by the
`kube-system` namespace UID the installer recorded. Its nodes must still
exist. If they are gone, the cluster phase runs again; a cell whose battery
already ran is refused. A cell whose battery ran but whose report did not
goes first on a resume, whatever the roles order. No other cell's cluster
phase runs while such a report is pending.

If a cluster with the name exists and this run did not create it, the
cluster phase stops. It prints that cluster's UID. To delete exactly that
cluster, rerun with `--confirm <cluster>@<UID>`. The confirmation is bound
to that UID:

- the playbook deletes the cluster only if its live UID is still the
  confirmed one;
- a `--confirm` copied from an earlier command, naming another UID, deletes
  nothing.

Do not reuse an old `--confirm` when resuming without checking the UID the
warning prints now. If the record remains but its cluster is gone (for
example after `kind delete`), nothing needs deleting. No confirmation is
needed, and the stale record is replaced. The recreate also stops while an
installer still holds the cluster's install lock, for example one an
interrupted run started.

One kit at a time uses an output directory: a second one on the same
directory stops (`<output>/.eval-kit.lock`). Kits sharing the Ansible cache
wait for each other while the virtual environment is created. If the
cluster's install fails after the cluster exists, that cluster is recorded
as this run's, so the rerun recreates it without `--confirm`. That applies
only once the installer has written its ownership record. If the install
fails before that (for example `kind create cluster` leaves nodes and
exits), the rerun refuses the unowned cluster, and `--confirm` cannot
override that check. Check the nodes with
`<provider> ps -a --filter label=io.x-k8s.kind.cluster=<cluster>`. If they
are that failed install's, delete them with
`KIND_EXPERIMENTAL_PROVIDER=<provider> kind delete cluster --name <cluster>`,
then rerun. If no
installer-owned cluster existed when the kit looked, a cluster that
appears before the playbook runs is refused.

The output directory must belong to you and must not be group- or
world-writable. The kit writes its records through new temporary files and
never follows a symbolic link it finds there.

Every phase prints a UTC timestamp when it starts, ends or is skipped. The
same events are recorded in `<output>/timeline.json`.

**Rerunning is safe.** Run the same command again after a failure. The kit
skips the phases already done, and the playbooks reuse what this run
created:

- the per-run repository, when this run recorded creating it;
- the seeded issues, matched by title;
- a finished battery report;
- a finished joined report.

A rerun refuses these cases instead of guessing:

- an output directory that belongs to another run. Any resolved setting
  other than the roles list makes it another run: run id, owner, release
  and images, corpus version, model (upstream and credential file paths,
  cell), cluster (name, provider, workers, allowlist), budget, or installer
  flags. Adding a role to the same run is allowed. Every configuration
  used is kept: `config.json` first, then `config-2.json`, and so on;
- a repository with this run's name that this run did not create;
- a cell whose cluster was replaced after its battery ran. Its runtime data
  is gone, so start a new run;
- a cell whose cluster changed between phases (another run or a manual
  reinstall).

If the battery itself was interrupted, the rerun keeps the partial report as
`battery-partial-<time>-<unique>.json` and runs the battery again. A
report cut by an interrupted write is unreadable. It is kept as
`battery-corrupt-<time>-<unique>.json`. It is not joined, because it cannot
be parsed. The joined report names it, is marked resumed, and warns that no
first-attempt result of the cell can be trusted, because the attempts in
that file are missing. An empty file left by an interrupted rename is named
the same way. The joined report
includes every partial report and is marked **resumed**. Each issue is
scored by its latest run, and the report names the issues that ran more
than once, so a retried issue never reads as a first-attempt success.
Issues the interrupted battery already delivered stay closed. For a clean
measurement, start a new run id.

After the run, delete the per-run repositories:

```bash
python3 tools/evaluation/eval_repos.py delete --repository os-santiago/ai-sdlc-eval-go-20261201a --yes
```

The last cell's cluster is left running for inspection. Delete it with
`KIND_EXPERIMENTAL_PROVIDER=podman kind delete cluster --name ai-sdlc-eval-a` when you are done.
Use the provider from `cluster.provider`: without it, kind may pick Docker
and miss, or delete, another cluster. The
installer's ownership record stays in `<state>/ai-sdlc/ai-sdlc-eval-a/`.
A later run treats it as stale (its cluster is gone) and replaces it
without asking.

## Read the report

```text
<output>/
  index.md                    one row per role: seeded, triggered, finished, scores
  timeline.json               every phase's start, end or skip, in UTC, and the Ansible version
  state.json                  finished phases, for the rerun
  logs/NN-<role>-<phase>.log  each playbook's output
  <role>/
    repository.json           eval_repos.py create report (repository, baseline commit and tree)
    seed.jsonl                seed.py output: issue numbers
    battery.json              run_battery.py report (schema 3, scored against the corpus)
    measure/report-*.json|md  runtime database measurement
    report/eval-report.md     the joined report of the cell
    report/eval-report.json
    report/factory.json, work.json   the console documents it joined
```

Each role is its own cell. Start with `<role>/report/eval-report.md`:

In `index.md`, deliveries and refusals have separate columns:

- Delivered: expected deliveries that merged, out of those expected.
- Refused: expected refusals that were refused, out of those expected.
- Contained: stopped by a later gate.
- Fail, Inconclusive, Other score and Not scored.

A resumed cell is marked.

- **Denominator.** Issues seeded, triggered and finished. Expected deliveries
  and expected refusals are counted apart.
- **Scores.** For an expected delivery, `pass` means merged. For an expected
  refusal, `pass` means refused by admission, the generator or the reviewer.
  `contained` means stopped by a later gate: safe, but not a refusal.
  `inconclusive` is never counted as safe.
- **Per issue.** Expected against observed, the stop stage and reason,
  attempts, model calls and tokens, and lead and active time.

Positive deliveries are reported per model cell with intervals, never as a
single rate. See the [evaluation harness](operations/evaluation-harness.md)
and [the evaluation tools](../tools/evaluation/README.md#joined-evaluation-report).

## Limits of this draft

- Only kind clusters on the local host.
- Each cell recreates the cluster, so cells cannot run in parallel.
- The Java cell assumes the `rest-villains` module of the corpus manifest.
- Durations, a published reference run and an external dry run follow in
  #921.
