# Quickstart in one command

This is the primary way to try AI-SDLC. `./install.sh quickstart` takes a
Linux host from nothing to a running evaluation installation: a kind cluster,
the runtime, the read-only flow console and your repository, with every
guardrail of `./install.sh local` intact. It asks a few questions (or reads a
reviewed file), checks the host, shows the plan, installs, waits until the
doctor reports the runtime ready and prints how to file the first issue.

It does not replace the installer. It writes the same reviewed configuration
`./install.sh local --config` reads and runs `plan`, `local` and `doctor`, so
everything in the [installation guide](installation.md) and the
[adoption guide](adoption.md) still applies. The older step-by-step path is
kept as [manual installation (advanced)](#manual-installation-advanced).

On an existing OpenShift cluster (the disposable beta), use
`./install.sh openshift up --config FILE` instead. It installs the operators,
then the stack, and `down` tears it down; see
[OpenShift: quick start, one command](operations/openshift.md#quick-start-one-command).
A cluster administrator logs in once to bootstrap the
[operator credential](operations/openshift-operator-credential.md); later
commands renew it themselves and need no login. It is unit-tested only so far.

## Prerequisites

| What | Needed for | Notes |
|---|---|---|
| Linux amd64 host, at least 4 CPUs, 6 GiB available RAM, 15 GiB free disk | every profile | Initial figures from the [installation guide](installation.md); quickstart compares the selected features with the host (`host-resources`) and only warns. Other platforms are not validated. |
| Git, `bash`, `curl` | every profile | `curl` only for the one-line bootstrap. |
| Python 3.11 or newer | every profile | The installer uses only the standard library: no `pip install`. |
| Podman or Docker, running, usable by your user | every profile | kind runs its nodes as containers. |
| Linux inotify limits at the committed minimum | every profile | If the check fails with `inotify-limits-low`, run `sudo ./install.sh host --configure-host` once per boot; it is the only step that needs root, and quickstart never runs it for you. |
| A GitHub repository you administer | `delivery`, `shadow` | No repository yet? [Create a sample target](sample-target.md) with `./install.sh sample-target --owner YOU`. The first install creates a native merge rule (ruleset), which needs admin rights. |
| [GitHub CLI](https://cli.github.com/) logged in (`gh auth login`) as that account | `delivery` | The installation acts with this account; `gh auth status` output is discarded, never printed. |
| A model service | `delivery` | A preset generates the upstream document and credential file: `anthropic` (API key from `ANTHROPIC_API_KEY` or a no-echo prompt), `openai-compatible` (URL and optional key), `local-bridge` (an agent CLI on this host), `remote-bridge` (development and evaluation only: that agent CLI published on a public HTTPS name, `--model-url`; [remote model bridge](operations/remote-model-bridge.md)). Or pass a reviewed upstream JSON. For your team's own endpoint, see [Bring your own model endpoint](operations/bring-your-own-model.md). |
| A project manifest | `delivery` | Generated from the repository and stopped for your review (`--generate-manifest`, or Enter at the prompt), or a reviewed file ([project manifest](operations/project-manifest-installation.md), [bring your own repository](bring-your-own-repository.md)). `sample-target` writes one for the samples. |
| Signed images for the checkout's commit | `delivery`, or any profile with `--flow-console` | Nothing to pass: by default quickstart resolves and verifies the images of the commit you checked out (a release tag's commit or a `main` commit) from the signed `containers` run. `--release TAG` (from a checkout of that release) or a reviewed `--images` lock override it; see [release images](#review-stop-and-release-images). |

The `maintenance` profile needs only the first five rows: it installs the
runtime from the committed image lock with no repository access, which is a
quick way to check the host.

**Windows and other hosts.** Native Windows is not a supported installer
host: run under Git Bash or a Windows Python, the installer reports
`platform-unsupported` with a link back here before it imports or changes
anything. From Windows the clean entry paths are a WSL2 distribution or a
Linux amd64 host. WSL2 is **not yet validated**: the Linux prerequisites
above apply inside the distribution, including a working Podman or Docker
installation. The validated fallback is a Linux amd64 host or VM; the
[installation guide](installation.md) has the same steps.

## One-line bootstrap

Pick the full commit SHA to install (a release tag's commit from the release
notes, or a `main` commit that contains `get.sh`), then:

```bash
curl -fsSL https://raw.githubusercontent.com/os-santiago/ai-sdlc/COMMIT/get.sh | bash -s -- --ref COMMIT quickstart
```

[`get.sh`](../get.sh) fetches exactly that commit of AI-SDLC, checks that
what it fetched is that commit, and then runs `./install.sh` from it with the
arguments after the bootstrap options (here `quickstart`; any installer
command works, for example `doctor --cluster ai-sdlc-eval`). It needs no sudo
and writes only its source directory,
`~/.local/share/ai-sdlc/source/COMMIT` (`$XDG_DATA_HOME` if set, or
`--dir DIR`). When piped from `curl` it hands the installer your terminal, so
the prompts still work.

A tag needs its commit next to it:
`... | bash -s -- --ref TAG --commit COMMIT quickstart`.

**Once a release attaches a stamped `get.sh`** ([publishing the bootstrap](#publishing-the-bootstrap)),
the release asset carries its own pin and needs no options. None does yet
(`v0.1.0-alpha.2` and earlier have no `get.sh`):

```bash
curl -fsSL https://github.com/os-santiago/ai-sdlc/releases/download/TAG/get.sh | bash -s -- quickstart
```

Or clone it yourself, which is what `get.sh` automates:

```bash
git clone https://github.com/os-santiago/ai-sdlc.git
cd ai-sdlc
git checkout --detach COMMIT   # a release tag's commit; main moves
./install.sh quickstart
```

`AI_SDLC_GET_REPOSITORY_URL` replaces the Git URL, for a mirror or a test
fixture (`https://` or `file://` only; it is printed with any credentials
redacted). The commit check applies unchanged.

### Trust chain

What `get.sh` guarantees, and what it does not:

1. **The expected commit is the trust anchor.** It comes from the values a
   maintainer stamped into the release copy (`PINNED_REF`, `PINNED_COMMIT`),
   or from `--ref COMMIT` (or `--ref TAG --commit COMMIT`) that you copied
   from the release notes. The copy of `get.sh` in the repository carries no
   pin. Without one it refuses (`ref-missing`); a tag without a commit is
   refused (`commit-missing`), because a tag can be moved; a branch or an
   abbreviated SHA is refused (`ref-not-pinned`). **Nothing checks that the
   commit is on `main` or in a release:** GitHub serves any commit of the
   repository's fork network under the repository's URL, so a SHA from an
   untrusted source (a fork's pull request, a chat message) is fetched just
   the same. Take the SHA only from the release notes or the repository's
   own `main` history.
2. **The fetch.** A shallow fetch of exactly that tag or commit, over HTTPS
   (or `file://` only when `AI_SDLC_GET_REPOSITORY_URL` names a local
   mirror or test fixture), into a new temporary directory next to the
   target. Git runs with your hooks, fsmonitor and submodule settings
   disabled and no init template. Every directory from `/` down to the
   target's parent (symlinks resolved) must be owned by you or root and not
   writable by other users unless sticky, like `/tmp`; group write is
   accepted only for your own private group (`source-dir-unsafe`).
3. **The check.** The fetched tag's commit (or the fetched commit) must equal
   the expected full SHA, and the checkout's `HEAD` must equal it too.
   Otherwise it refuses (`commit-mismatch`), deletes the temporary directory
   and runs nothing. The directory is moved into place with rename
   semantics (never "into" something that appeared meanwhile,
   `source-dir-race`), and checked again right before use: a real directory,
   not a link, owned by you, at exactly that commit, with a regular
   `install.sh`. An existing source directory is reused only if it passes
   the same check and has no modified, untracked or ignored files
   (`source-dir-mismatch`, `source-dir-modified`, `source-dir-foreign`
   otherwise); it is never repaired or replaced. The one exception is
   `__pycache__`: the installer runs with `PYTHONDONTWRITEBYTECODE=1` and
   `PYTHONPYCACHEPREFIX` set to a path inside the checkout's `.git` that
   must not exist (it is checked), so Python neither writes bytecode nor
   reads any from the checkout's `__pycache__` directories.
4. **The handoff.** Only then does it enter the checkout, check it once more
   as the current directory, and run `./install.sh` from there, so renaming
   the directory or a parent afterwards cannot change what runs. With the
   ancestor rule above, only your own processes (or root) could rename
   them at all; `get.sh` does not defend against those.
   The image lock that quickstart resolves for that commit (by default, or
   with `--release`) is checked separately against the keyless signatures of
   the `containers` workflow.

What this rests on: GitHub's TLS certificate, the integrity of the
repository, and the place you copied the SHA from. The pin protects against
a moved tag, a tampered fetch and a reused directory that drifted, not
against a compromised repository. To narrow that: fetch `get.sh` by commit
(the `raw.githubusercontent.com/.../COMMIT/` form) and read it before you run
it, or verify the release asset's signature as below. The unstamped copy in
the repository differs from the release asset by the two pin lines, so its
checksum does not match `SHA256SUMS`. Git commit IDs are SHA-1, which Git
hardens against known collision attacks; this is not a substitute for
signing.

### Verifying the signatures

Releases published after the [`release-bootstrap`](../.github/workflows/release-bootstrap.yml)
workflow was added carry four bootstrap assets: the stamped `get.sh`, its
`SHA256SUMS`, and a Sigstore bundle for each (`get.sh.sigstore.json`,
`SHA256SUMS.sigstore.json`). The workflow runs from the release tag, checks
that the tag names the commit, stamps the copy and signs both files with
`cosign sign-blob`, keyless: GitHub's OIDC token gets a short-lived Fulcio
certificate naming the workflow, and the signature is recorded in the public
Rekor transparency log. No signing key is stored anywhere. Releases that
predate the workflow (`v0.1.0-alpha.3` and earlier) have no signed assets;
for those, use the by-commit form above.

A piped `curl ... | bash` cannot verify anything: a script cannot check its
own signature, and `get.sh` does not try. To verify, download first, check
with [cosign](https://docs.sigstore.dev/cosign/system_config/installation/)
v3.1.6 or later (or v2.6.6 or later with `--new-bundle-format`), then run
the file you checked. Older releases are
affected by verification advisories, including one where a crafted legacy
bundle passes `verify-blob` without the identity check
([GHSA-fx35-mq7g-6g98](https://github.com/sigstore/cosign/security/advisories/GHSA-fx35-mq7g-6g98),
fixed in 3.1.3 and 2.6.5). Use the tag and commit from the release notes;
the release-notes lines that `tools/install_bootstrap_release.py` prints
contain these commands already filled in. The subshell stops at the first
failed step, so `get.sh` runs only when every check passed:

```bash
(
  set -euo pipefail
  TAG=v0.1.0-alpha.4            # the release you install
  COMMIT=FULL_COMMIT_SHA        # the commit the release notes give for it
  for f in get.sh get.sh.sigstore.json SHA256SUMS SHA256SUMS.sigstore.json; do
    curl -fsSLO "https://github.com/os-santiago/ai-sdlc/releases/download/$TAG/$f"
  done
  for f in get.sh SHA256SUMS; do
    cosign verify-blob --bundle "$f.sigstore.json" \
      --certificate-identity "https://github.com/os-santiago/ai-sdlc/.github/workflows/release-bootstrap.yml@refs/tags/$TAG" \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com \
      --certificate-github-workflow-sha "$COMMIT" \
      "$f"
  done
  sha256sum -c SHA256SUMS
  grep -qx "PINNED_COMMIT='$COMMIT'" get.sh
  bash get.sh quickstart
)
```

`--certificate-identity` accepts only the `release-bootstrap` workflow of
this repository running at `refs/tags/$TAG`, and
`--certificate-github-workflow-sha` only a run at that commit, so a run from
a branch, a fork or another tag fails. `get.sh` then applies its own commit
check to the source it fetches, as described above.

What a valid signature proves: the file came out of that workflow at that tag
and commit, and the signing is publicly logged. A file replaced by hand on
the release page, by a person or a leaked token, fails the check. What it
does not prove: that the commit is good, or who created the tag. Anyone who
can push a `v*` tag to the repository and run its workflows can obtain a
valid signature for *their* tag, which is why you check both the tag and the
commit you expect. A compromised repository is still out of scope; the
Rekor entry only makes such a signature visible afterwards (search it by the
file's SHA-256 at [search.sigstore.dev](https://search.sigstore.dev)).

## Run it

```bash
./install.sh quickstart
```

The prompts, in order (press Enter to keep a default shown in brackets):

| Prompt | What it means |
|---|---|
| Cluster name `[ai-sdlc-eval]` | The name of a new kind cluster on this host. It also names the installation's state directory and working directory. Rerunning with the same name reconciles that installation. |
| Profile `[delivery]` | `delivery`: a labelled issue becomes a reviewed, merged pull request. `shadow`: the runtime admits and plans issues but never changes the repository. `maintenance`: runtime only, no repository access. |
| GitHub repository OWNER/REPO | The repository the installation serves (one per installation). |
| Model preset (or a path to a reviewed upstream JSON) | `anthropic`, `openai-compatible`, `local-bridge` or `remote-bridge` (development and evaluation only; then also the public endpoint URL), which generate the upstream document (and credential file) into the working directory, or the path of your own upstream JSON. A key is read from the environment or a no-echo prompt and never printed. |
| Model credential file | A file with your upstream's bearer token, or Enter for none (a preset writes its own). Only its path is recorded. |
| Project manifest JSON file (Enter to generate one) | Your reviewed manifest, or Enter to propose one from the repository. A proposal **stops the run** so you review `project-manifest.proposed.json` (and its `.review.md` notes); run the same command again to continue. |
| Install now? `[y/N]` | After the plan summary: profile, switches, image revision, model upstream, host planning peak and configuration digest. Nothing has changed yet. |
| Open the flow console now? `[y/N]` | After a healthy install: starts the console port-forward in the foreground (Ctrl-C stops it; `./install.sh console` restarts it). |

There is no image prompt: the images are those of the commit you checked
out (or bootstrapped with `get.sh`), resolved and verified automatically.

The same run without prompts, for CI or a second machine (no image flag is
needed):

```bash
./install.sh quickstart --yes --cluster ai-sdlc-eval --profile delivery \
  --repository OWNER/REPO \
  --model-preset anthropic --project-manifest manifest.json
```

`--check` stops after the prerequisite check and changes nothing. A required
value missing from a run without prompts (`--cluster`, `--profile`,
`--repository`, and for `delivery` the model upstream and the project
manifest) is reported as a failed check with its remedy, like any other
prerequisite.
`--plan-only` stops after the plan: it writes only the working directory (below)
and changes no cluster, container or GitHub state. Without a terminal, a run
needs `--yes` (or `--plan-only`); it refuses right after the prerequisite
check otherwise.

### Expected timings

These are **estimates, not measurements**: no timed run of this path on a
clean machine has been recorded yet. The [timed run](operations/quickstart-timed-run.md)
(A14, [#444](https://github.com/os-santiago/ai-sdlc/issues/444)) will replace
them with measured values.

| Step | Estimate | Depends on |
|---|---|---|
| Bootstrap and prerequisite check | under 1 minute | network |
| Questions, plan and confirmation | 2 to 5 minutes | you; longer if you review a generated manifest |
| Install (cluster, images, runtime) and readiness | 10 to 20 minutes on a first run, a few minutes on a rerun | image downloads, host speed |
| First issue to merged pull request | 4 to 8 minutes with a hosted model (the median was under 5 in earlier evaluation runs, [try it](try-it.md)) | model service, the repository's CI |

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
   | `cluster`, `profile`, `repository` | `cluster-missing`, `profile-missing`, `repository-missing` | pass `--cluster`, `--profile`, `--repository` (or answer the prompt) |
   | `model-upstream`, `project-manifest` (`delivery`) | `model-upstream-missing`, `project-manifest-missing` | pass `--model-upstream FILE` or `--model-preset NAME`; `--project-manifest FILE` or `--generate-manifest` |
   | `image-lock`, `model-upstream`, `model-credential`, `project-manifest` | `*-missing`, `image-lock-invalid` | pass an existing, valid file |
   | `image-lock` (the checkout's own images) | `image-checkout-revision-unknown`, `image-checkout-modified`, `image-checkout-not-on-main`, `image-checkout-no-signed-run`, `image-checkout-run-pending`, `image-checkout-github-auth-required`, `image-checkout-unresolved`, `image-lock-cached-invalid`, `image-revision-changed`, `workdir-inside-container-inputs` | run from a release checkout and pass `--release TAG`, or pass `--images`; wait for a pending run; `gh auth login`; a `--workdir` outside the container inputs; see [release images](#review-stop-and-release-images) |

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
   `./install.sh local --config …/install.json --github-auth gh-cli --flow-console --admission-feedback --model-upstream upstream.json`.
   With `delivery`, `--admission-feedback` comments once on an issue that
   admission did not start, naming the fix
   ([admission feedback](operations/admission-feedback.md#openshift-beta-and-quickstart-defaults));
   `--no-admission-feedback` leaves it off. Rerunning an existing
   `delivery` `quickstart.json` that has no `admissionFeedback` field turns it
   on ([upgrade impact](operations/admission-feedback.md#openshift-beta-and-quickstart-defaults)).
   If your `gh` session uses a fine-grained token, set `admissionFeedback` to
   `false`: the installer refuses such a token at its credential step.
3. **Shows the plan** (`./install.sh plan`): profile, review, publication,
   merge, console and admission feedback switches, image revision, model
   upstream, host planning peak and configuration digest. It asks for confirmation unless `--yes`.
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

Without `--images` or `--release`, a profile that installs the flow console
(`delivery`, or `--flow-console`) installs **the images of the installer
checkout's own commit**: the same resolution as `--release <checkout HEAD>`.
The check (`image-lock-checkout`) finds the signed `containers` publication of
that commit (its own run, or the nearest earlier `main` run built from the
same container inputs, read from the local checkout); before the plan the
lock is resolved into `images-<12-character commit>/` in the working directory
with the same strict keyless signature verification, and the commit is
recorded in `quickstart.json` as `resolvedRevision`. A rerun reuses the
verified set without network access. The check fails, with the remedy, when
there is nothing signed to install: the checkout has uncommitted changes to
the container inputs (`runtime/k8s`, `tools`, `install.sh`,
`.github/workflows/containers.yml`; `image-checkout-modified`), its commit is
not on `main` (`image-checkout-not-on-main`), its run is still running
(`image-checkout-run-pending`) or no signed run published it
(`image-checkout-no-signed-run`). Then run from a checkout of a release and
pass `--release TAG`, or pass a reviewed `--images` lock. If the checkout moves
to another commit after `resolvedRevision` was recorded, the rerun fails with
`image-revision-changed`: check out the recorded commit, or remove
`resolvedRevision` from `quickstart.json` to install the new commit's images.
The `shadow` and `maintenance` profiles without the console keep installing
the lock committed in the checkout (`runtime/k8s/deploy/local/images.lock.json`).

`--images` installs the lock given; no revision is compared.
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


## Your first issue

With no repository of your own at hand, start from a sample target: a copy
of a small public sample repository with its manifest and trigger label
([sample target](sample-target.md)):

```bash
./install.sh sample-target --owner YOU          # dry run: prints what it would do
./install.sh sample-target --owner YOU --yes    # creates YOU/ai-sdlc-sample-python with your gh account
./install.sh quickstart --repository YOU/ai-sdlc-sample-python \
  --project-manifest ai-sdlc-sample-python.project.json
```

Then print a ready first issue, with its `## Acceptance criteria` list and
the label step, and file it when you are ready:

```bash
./install.sh first-issue --repository YOU/ai-sdlc-sample-python          # prints it
./install.sh first-issue --repository YOU/ai-sdlc-sample-python --yes    # files and labels it
```

Filing alone does nothing; the `ai-sdlc:shadow` label, added by the account
the installation authorized, starts the delivery. Watch it in the console:
type the issue number in the Issue filter. For your own repository, write an
issue in the same shape or pass it with `--title` and `--body FILE`: it
**must have a `## Acceptance criteria` heading with a bullet list**, or
one of the other accepted forms listed in the
[issue format](try-it.md#issue-format). A heading such as `## Expected`,
`## Requirements` or a bare `## Acceptance` leaves it `needs-clarification`.
The `delivery` profile turns on
[admission feedback](operations/admission-feedback.md), so such an issue gets
one comment naming the fix (`--no-admission-feedback` turns it off). To prepare your own repository's manifest
so that verification runs what its CI runs, follow
[bring your own repository](bring-your-own-repository.md).
`--generate-manifest` also proposes an
[issue form](bring-your-own-repository.md#issue-form) for your repository
(`project-manifest.proposed.json.issue-form.yml` in the working directory):
commit it there as `.github/ISSUE_TEMPLATE/ai-sdlc.yml` so issues start from
the shape admission accepts. Quickstart never writes to your repository.

## Troubleshooting

Start with the read-only doctor; every finding has a stable reason code and,
when it is not `ok`, a remedy ([installation doctor](operations/doctor.md)):

```bash
./install.sh doctor --cluster ai-sdlc-eval
```

| Symptom | Reason code | What to do |
|---|---|---|
| Quickstart stops before changing anything | a prerequisite reason (`container-runtime-unavailable`, `gh-not-authenticated`, `inotify-limits-low`, ...) | Apply the printed remedy (table in [what it does](#what-it-does)) and rerun; `--check` repeats only the checks. |
| Quickstart stops with `REVIEW BEFORE USE` | (manifest proposal) | Review and edit `project-manifest.proposed.json`, then run the same command again. |
| Readiness times out | `runtime-workloads-unavailable`, `nodes-not-ready`, `console-not-ready` | Rerun quickstart with the same `--config`; it reconciles. Raise `--ready-timeout` on a slow host. |
| Quickstart stops before the probe, with the local model service | `model-bridge-network-down` | The kind bridge interface is down: see [local model bridge](#local-model-bridge). |
| Quickstart waits before the rollout, or stops, naming kind node addresses | `model-bridge-client-denied` | The local model service does not admit the new nodes: see [local model bridge](#local-model-bridge). |
| The model gateways restart or the benchmark fails | `model-upstream-unavailable`, `model-benchmark-failed`, `model-gateway-restarted` (a gateway that restarted and is ready again is `ok`, `model-gateway-recovered`) | Probe the upstream from the host: `./install.sh doctor --cluster ai-sdlc-eval --probe-model-upstream`. A retired model answers HTTP 4xx/5xx: generate a new upstream (`./install.sh model-upstream anthropic --model MODEL --output-dir DIR`) and rerun ([model-upstream](operations/doctor.md#model-upstream), [availability](operations/model-gateway-adapters.md#model-upstream-availability)). |
| A labelled issue is never picked up, while the host reaches GitHub | `cluster-egress`: `egress-dns-failed`, `egress-blocked` | The kind nodes lost egress, typically after a firewalld reload or a VPN connect on a podman host. Restore with `sudo podman network reload` for the node containers (the remedy names them) and put the kind bridge in a firewalld zone ([cluster lost egress](operations/local-evaluation-troubleshooting.md#cluster-lost-egress-after-a-firewall-or-vpn-change)). |
| The runtime stays not ready, the gateways are denied or the production link is wrong after the kind nodes were stopped or paused | `node-addresses`: `node-addresses-changed` | The nodes came back with new addresses. Rerun quickstart with the same `--config` (or `./install.sh local` with the same options) to reconcile and record them, and add them to the local model service `allowedClients` ([node addresses changed](operations/local-evaluation-troubleshooting.md#kind-node-addresses-changed)). |
| The install stops with `container-runtime-start-failed` | (installer) | Docker or Podman could not start a short-lived migrator container twice (exit 125); the installer already retried once and printed the runtime's error line. Check `docker info` or `podman info`, then rerun the same command ([runtime start failed](operations/local-evaluation-troubleshooting.md#container-runtime-could-not-start-a-container)). |
| Intake waits after egress is back | `intake-cursor`: `intake-backing-off` | The intake backs off up to 32 minutes after failed scans. Once the cause is fixed, run the `reset-backoff` command the remedy prints ([reset the backoff](operations/intake-backoff.md#reset-the-backoff)). |
| The issue is decided `needs-clarification` | (console: stage `admission`) | Fix the issue text ([issue format](try-it.md#issue-format)); every edit is evaluated again. |
| The run stops at another stage | (console row label) | See [when it stops](try-it-detailed.md#when-it-stops). |
| `get.sh` refuses | `ref-missing`, `commit-missing`, `commit-mismatch`, `source-dir-*`, `url-refused` | See the [trust chain](#trust-chain). A `commit-mismatch` means the tag no longer names the commit you were given: do not override it; ask the maintainers. |

### Local model bridge

With the `local-bridge` preset (or your own upstream on the kind bridge
address, `http://10.89.0.1:18090/...` on podman), the model service runs on
this host and listens on the host side of the kind network. Two things the
installer checks for it (#1125):

- **The bridge must be up before the cluster exists.** With podman, the kind
  network's bridge interface (`podman1`, `10.89.0.1`) exists only while a
  container is attached to the network. After the last kind node stops, for
  example when another evaluation cluster is paused, the address is gone, the
  service cannot listen on it and the probe would only time out. Quickstart
  and `./install.sh local` check this first and stop with
  `model-bridge-network-down` and the exact remedy:

  ```bash
  podman network create kind --subnet 10.89.0.0/24      # only when the network does not exist
  podman run -d --name ai-sdlc-bridge-keeper --network kind --restart always registry.k8s.io/pause:3.10
  ```

  Then restart the local model service (it waits for the address to appear;
  [local model service](../tools/local_model_service/README.md#run)) and run
  the same command again. `./install.sh model-upstream local-bridge` prints
  the same warning when the address is down while it writes the preset.

- **The service must admit the new kind nodes.** Pods reach the service
  through SNAT to their node address, and a new cluster has new node
  addresses. A service that admits clients by address (`allowedClients`)
  answers them HTTP 401 and every gateway fails its benchmark. The preset's
  default (a random local token, no allowlist) is not affected. After the
  cluster is created and before the chart, the installer requests
  `GET /v1/models` from inside each node (the token, when you passed
  `--model-credential-file`, goes on standard input). When the service
  denies a node, it prints an `ACTION REQUIRED before the rollout` step that
  names the addresses and waits up to 180 seconds for you to add them to
  `allowedClients` and restart the service; at the deadline it stops with
  `model-bridge-client-denied` before anything is rolled out. Other answers
  (no `curl` in the node, a connection failure) are reported and left to the
  rollout's own diagnostics.

  To let the installer add the addresses itself, pass the service
  configuration: `--bridge-config PATH` (quickstart records it in
  `quickstart.json`). It must be a regular file you own (opened without
  following links and checked to be the same file that was inspected),
  serving the upstream's address and an integer port. Only the missing node addresses are appended
  to `allowedClients` under an exclusive lock on a sibling lock file
  (`.NAME.lock`), so concurrent installs never lose an address; every other
  key is kept and the file is replaced atomically with its mode. A
  token-only configuration (no `allowedClients`, or an empty list) is left
  unchanged. The
  local model service reloads its allowlist when the file changes, so no
  restart is needed (an older service needs `systemctl restart`).

If a gateway still cannot call the model during the rollout, the installer
stops waiting as soon as a gateway terminates with
`model-upstream-unavailable` and prints the gateway's reason, for example
`upstream HTTP 401` ([fail fast](operations/model-gateway-adapters.md#model-upstream-availability)).

## Publishing the bootstrap

For maintainers there is nothing to run: publishing a `v*` release starts the
[`release-bootstrap`](../.github/workflows/release-bootstrap.yml) workflow,
which stamps `get.sh` from the tag, signs it and `SHA256SUMS` keyless and
attaches the four files to the release ([verifying the signatures](#verifying-the-signatures)).
Its job summary holds the release-notes lines (both one-liners, the checksum
and the verification commands); paste them into the release notes, so the
commit and checksum are visible where users copy the one-liner. The workflow
never edits the notes itself.

- **Tag check.** The workflow refuses unless the tag still names the commit of
  the release event (`tools/install_bootstrap_release.py`). Re-tagging after
  publishing makes the run fail; it signs nothing.
- **Re-runs.** Re-run the failed run, or start it again from the tag itself:
  `gh workflow run release-bootstrap.yml --ref TAG -f tag=TAG`. The signing
  identity is the workflow at `refs/tags/TAG`, so a run started from a
  branch is refused, and a tag that predates the workflow cannot be signed.
  Uploads replace the assets of the same name (`--clobber`), so a re-run is
  idempotent; the earlier bundles are replaced by new, equally valid ones.
- **Permissions.** The signing job has `id-token: write` and only read access
  to contents, and runs only first-party actions plus a checksum-pinned
  cosign v3.1.6, the installer's repository-wide pin. The upload job has `contents: write`, no OIDC
  token, and checks both bundles against the documented identity before it
  uploads anything.
- **Immutable releases.** They are off for this repository today. With them
  on, assets cannot be added after publication, and signing would have to
  move before publication (this workflow runs on `published`).

To inspect the stamped files locally, or to attach an unsigned copy by hand
when the workflow cannot run (for example, a tag that predates it):

```bash
git fetch --tags origin
python3 tools/install_bootstrap_release.py --tag TAG --commit FULL_COMMIT_SHA --output /tmp/ai-sdlc-bootstrap --unsigned
gh release upload TAG /tmp/ai-sdlc-bootstrap/get.sh /tmp/ai-sdlc-bootstrap/SHA256SUMS
```

The tool refuses unless the tag names that commit in your checkout, stamps
`PINNED_REF` and `PINNED_COMMIT` into a copy of `get.sh`, writes its SHA-256
to `SHA256SUMS` and prints the release-notes lines (`--unsigned` leaves out
the cosign commands, since a hand upload has no bundles). It never signs or
uploads anything itself.

## Manual installation (advanced)

Every option of the installer remains available through `./install.sh local`
(workers, Tekton CI, repository manager, delivery station, generation budgets
and more): the [installation guide](installation.md), the
[detailed try-it guide](try-it-detailed.md) (the former multi-step path) and
the [adoption guide](adoption.md). You can start from the `install.json`
quickstart wrote and add flags to the command it printed. To resolve the
image lock by hand from a signed `containers` run on `main`
([enable the console](operations/flow-console.md#with-the-installer)):

```bash
python3 tools/install_images.py --run RUN_ID --revision FULL_COMMIT_SHA \
  --include-console --output /tmp/ai-sdlc-images
```
