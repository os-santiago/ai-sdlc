# Quickstart in one command

`./install.sh quickstart` takes a Linux host from nothing to a running
evaluation installation: a kind cluster, the runtime, the read-only flow
console and your repository, with every guardrail of `./install.sh local`
intact. It asks a few questions (or reads a reviewed file), checks the host,
shows the plan, installs, waits until the doctor reports the runtime ready and
prints how to file the first issue.

It does not replace the installer. It writes the same reviewed configuration
`./install.sh local --config` reads and runs `plan`, `local` and `doctor`, so
everything in the [installation guide](installation.md) and the
[adoption guide](adoption.md) still applies.

## What you need

- Linux amd64 with Git, Python 3.11 or newer, and Podman or Docker running.
- For the `delivery` profile (an issue becomes a merged pull request):
  - a GitHub repository you administer, and the [GitHub CLI](https://cli.github.com/)
    logged in as that account (`gh auth login`). The first install creates a
    native merge rule (ruleset) in the repository, which needs admin rights;
  - a reviewed [project manifest](operations/project-manifest-installation.md)
    for the repository (start from
    [`examples/ai-sdlc-sample.project.json`](../examples/ai-sdlc-sample.project.json));
    `merge.rulesetID` may be left out or set to `1`: quickstart fills it in;
  - a model upstream document and, if the endpoint needs one, a file with its
    bearer token ([model gateway adapters](operations/model-gateway-adapters.md));
  - an image lock with the console pin beside it, resolved from a signed
    `containers` run on `main`
    (see [enable the console](operations/flow-console.md#with-the-installer)):

    ```bash
    python3 tools/install_images.py --run RUN_ID --revision FULL_COMMIT_SHA \
      --include-console --output /tmp/ai-sdlc-images
    ```

The `maintenance` profile needs none of these: it installs the runtime from
the committed image lock with no repository access, which is a quick way to
check the host.

## Run it

```bash
git clone https://github.com/os-santiago/ai-sdlc.git
cd ai-sdlc
./install.sh quickstart
```

The prompts offer defaults (cluster `ai-sdlc-eval`, profile `delivery`); press
Enter to keep one. The same run without prompts, for CI or a second machine:

```bash
./install.sh quickstart --yes --cluster ai-sdlc-eval --profile delivery \
  --repository OWNER/REPO \
  --images /tmp/ai-sdlc-images/images.lock.json \
  --model-upstream upstream.json --model-credential-file model-token.txt \
  --project-manifest manifest.json
```

`--check` stops after the prerequisite check and changes nothing.
`--plan-only` stops after the plan: it writes only the working directory (below)
and changes no cluster, container or GitHub state. Without a terminal, a run
needs `--yes` (or `--plan-only`); it refuses right after the prerequisite
check otherwise.

## What it does

1. **Checks the prerequisites, read-only.** Each check prints a stable reason
   and, when it is not ok, the remedy, before anything changes:

   | Check | Fails with | Remedy |
   |---|---|---|
   | `platform` | `platform-unsupported` | a Linux amd64 host |
   | `git` | `git-missing` | install Git |
   | `python` | `python-too-old` | Python 3.11 or newer |
   | `container-runtime` | `container-runtime-missing`, `container-runtime-unavailable` | install or start Podman or Docker |
   | `github-auth` (with `gh-cli`) | `gh-missing`, `gh-not-authenticated` | install `gh`, run `gh auth login` |
   | `host-limits` | `inotify-limits-low` | `sudo ./install.sh host --configure-host` |
   | `host-resources` | warns `host-resources-short` | the remedies of the [host resource budget](operations/kind-node-resources.md#host-resource-budget) |
   | `console-port` | warns `console-port-busy` | none: `./install.sh console` picks another port |
   | `cluster-name` | `cluster-name-other-platform` | choose another `--cluster` |
   | `image-lock`, `model-upstream`, `model-credential`, `project-manifest` | `*-missing`, `image-lock-invalid` | pass an existing, valid file |

   The `gh auth status` output is discarded, never printed.
2. **Writes the reviewed files** into one working directory:
   `--workdir`, else the directory of `--config`, else
   `~/.config/ai-sdlc/quickstart/CLUSTER/` (`$XDG_CONFIG_HOME` if set). It
   must be new or empty, hold only the `--config` file being reused, or carry
   the `.quickstart-outputs.json` marker of an earlier quickstart run; any
   other directory is refused, and so is an input file (manifest, upstream,
   credential, image lock) that is one of the outputs, so quickstart never
   writes over a file it did not create:
   - `quickstart.json`: your answers. Credentials are never in it; only the
     path of the model credential file is recorded.
   - `install.json`: the exact `./install.sh local --config` document
     (`LocalInstallation`).
   - `project-manifest.json`: the installed copy of your manifest. Your
     source file is not written (the guard above refuses a working directory
     where it would be).

   It prints the exact command it will run, for example
   `./install.sh local --config …/install.json --github-auth gh-cli --flow-console --model-upstream upstream.json`.
3. **Shows the plan** (`./install.sh plan`): profile, review, publication,
   merge and console switches, image revision, model upstream, host planning
   peak and configuration digest. It asks for confirmation unless `--yes`.
4. **Installs** with `./install.sh local` and the same guardrails.
5. **Handles the merge rule ID.** Installed alone, the first `local` run
   creates the native merge rule, stops and asks you to set
   `merge.rulesetID`. Quickstart does that step for you: it reads the ID from
   the installer, checks it against the installer's receipt
   (`~/.local/state/ai-sdlc/CLUSTER/merge-protection.json`), writes it into
   `project-manifest.json` and into `quickstart.json` under `recorded`
   (`mergeRulesetID`, `recordedAt`, `receipt`), prints one line saying so and
   runs `local` again. The receipt is read like the installer reads it (an
   owned regular file, never through a link) and must match the repository,
   the ID and the manifest's ruleset body digest; otherwise quickstart stops
   and says so; nothing is guessed. If you later set a different
   `merge.rulesetID` in the source manifest than the recorded one, quickstart
   reports the conflict instead of choosing one.
6. **Waits until the runtime is ready** (`--ready-timeout`, default 600
   seconds): the doctor's `kind-cluster`, `nodes`, `runtime-workloads` and
   `flow-console` checks. Then it prints every doctor finding that is not ok,
   with its remedy, and exits nonzero when one fails.
7. **Prints the next steps**: the console command, creating the
   `ai-sdlc:shadow` label, filing an issue with an
   [`## Acceptance criteria` list](try-it.md#issue-format) and labelling it.
   `--open-console` (or answering yes at the prompt) starts the console
   port-forward at the end.

## Review stop and release images

`--generate-manifest` proposes `project-manifest.proposed.json` (with its
`.review.md` notes) in the working directory and then **stops for review**.
This is not a failure: quickstart prints `Stopped for review: …`, records your
answers in `quickstart.json`, prints the exact rerun command (for example
`./install.sh quickstart --config …/quickstart.json --yes`), and exits with
status **3**. Nothing is installed. Edit the proposal, then run the printed
command; it reuses the reviewed proposal. Automation should treat status 3
as a stop, not an error (Ansible: `failed_when: result.rc not in [0, 3]`). If the proposal exists but its notes
were removed, quickstart refuses instead of regenerating over your edits.

Without `--release`, quickstart installs the lock given with `--images`, or by
default the lock committed in the checkout
(`runtime/k8s/deploy/local/images.lock.json`); no revision is compared.
`--release TAG` (or `latest`) resolves the images of
that release, while the installer, chart and migrations still come from the
checkout. When the release commit is not the checkout's `HEAD` (or the
checkout revision is unknown), quickstart refuses and recommends running
`./install.sh` from a checkout of that release (`git checkout` the resolved tag,
or its full commit).
`--allow-release-mismatch` (recorded as `allowReleaseMismatch`) turns the
refusal into a warning and installs anyway.

## Run it again

```bash
./install.sh quickstart --config ~/.config/ai-sdlc/quickstart/ai-sdlc-eval/quickstart.json --yes
```

The same answers produce the same files, and `local` reconciles the existing
installation. A hand-written `quickstart.json` passed with `--config` is
rewritten in normalized form in its working directory. A flag that disagrees with `quickstart.json` is refused; edit
the file instead, so it always shows what runs. To change scope, edit
`quickstart.json` (or remove it and answer again) and rerun.

## Console

```bash
./install.sh console --cluster ai-sdlc-eval
```

Port-forwards the flow console with the installation's own kubeconfig and
context (never `~/.kube/config`) on `127.0.0.1:8080`, or another free port
when 8080 is busy, and prints the URL. `--port N` chooses the port; `--print`
prints the command and URL without running it. It refuses a cluster with no
installation record or without the console. Stop it with Ctrl-C.

## Uninstall

```bash
./install.sh uninstall --cluster ai-sdlc-eval        # dry run: prints what it would delete
./install.sh uninstall --cluster ai-sdlc-eval --yes  # deletes
```

Without `--yes` nothing is deleted. With it, the command deletes exactly the
named kind cluster, after checking that the live cluster's identity equals the
installer's ownership record, and then that cluster's local state directory
(`~/.local/state/ai-sdlc/CLUSTER/`). It refuses a cluster it cannot verify
(not running, or recreated outside the installer), a Konflux or OpenShift
installation, and never lists another cluster for deletion. It makes no
remote change: the GitHub merge rule, the label, issues and pull requests
stay (the dry run names the ruleset ID), and so does the quickstart working
directory. A directory with no ownership record is removed without deleting
any cluster.

The kind installer holds no lock that uninstall could share, so do not run
`./install.sh local` or `quickstart` for the same cluster while uninstalling;
uninstall checks the cluster identity again immediately before the delete.

If files written by rootless containers under `shared/` cannot be removed,
the command names them; remove them with `podman unshare rm -rf PATH`.

## Upcoming

Quickstart has seams for the other one-command items of epic #1113. Until
they land, pass the explicit file:

| Item | Flag when available | Until then |
|---|---|---|
| Automatic image lock from a release | `--release TAG` | `--images` |
| Model upstream presets | `--model-preset NAME` | `--model-upstream` (and `--model-credential-file`) |
| Manifest generator | `--generate-manifest` | `--project-manifest` |

Requesting one before it is available fails the prerequisite check with a
named reason (`image-resolver-unavailable`, `model-presets-unavailable`,
`manifest-generator-unavailable`) and the explicit alternative.

## Advanced

Every option of the installer remains available through `./install.sh local`
(workers, Tekton CI, repository manager, delivery station, generation budgets
and more); see the [installation guide](installation.md), the
[detailed try-it guide](try-it-detailed.md) and the
[adoption guide](adoption.md). You can start from the `install.json`
quickstart wrote and add flags to the command it printed.
