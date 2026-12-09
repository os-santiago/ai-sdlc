# Quickstart timed run (A14)

A checklist for the timed run of the [quickstart](../quickstart.md) on a
clean machine, item A14 ([#444](https://github.com/os-santiago/ai-sdlc/issues/444))
and epic [#1113](https://github.com/os-santiago/ai-sdlc/issues/1113) Q9. **No
run has been recorded yet**; the timings in the quickstart are estimates until
one is. Record the result as a dated file under `docs/evidence/` and then
replace the estimates with the measured values and a link to it.

## Before

- [ ] A clean, supported host: Linux amd64, a fresh VM or a user with no
      `~/.local/share/ai-sdlc`, `~/.local/state/ai-sdlc`,
      `~/.config/ai-sdlc` or kind clusters. Record the OS, kernel, CPUs,
      memory, disk and the container runtime and its version.
- [ ] Only the documented prerequisites installed (git, bash, curl, Python
      3.11+, Podman or Docker, `gh` logged in). Record their versions.
- [ ] The release under test has a stamped `get.sh` and `SHA256SUMS`
      ([publishing the bootstrap](../quickstart.md#publishing-the-bootstrap)),
      or a `main` commit is chosen for the commit form. Record it, and
      whether its Sigstore bundles verified
      ([verifying the signatures](../quickstart.md#verifying-the-signatures)).
- [ ] A target repository: a fresh [sample target](../sample-target.md)
      (record the command and the time it took) or another repository you
      administer.
- [ ] A model service and its preset; record the preset and model, never the key.

## During

Follow only [docs/quickstart.md](../quickstart.md), as written, with a
stopwatch or `date -u` timestamps:

- [ ] T0: run the one-line bootstrap.
- [ ] T1: the prerequisite check finishes. Record every check that is not `ok`
      and whether its remedy was enough.
- [ ] T2: the plan is shown (answers given, manifest reviewed if generated).
- [ ] T3: quickstart reports the runtime ready (doctor readiness checks).
- [ ] T4: the console opens.
- [ ] T5: the first issue is filed and labelled (`first-issue --yes` or by hand).
- [ ] T6: the pull request merges and the issue closes, as shown in the console.
- [ ] Every point where the documentation was wrong, unclear or needed a step
      it does not describe, with the exact text and what was done instead.

## After

- [ ] `./install.sh doctor --cluster CLUSTER` output: reason codes only, no
      credentials or private hostnames.
- [ ] `./install.sh uninstall --cluster CLUSTER` (dry run, then `--yes`), and
      what remained (rulesets, labels, issues, the working directory).
- [ ] The evidence file: environment, versions, T0 to T6 and the durations
      between them, deviations and follow-up issues. Each problem becomes an
      issue before the next run.
- [ ] Update the quickstart's expected timings with the measured values,
      stating the environment they were measured on.
