# Beta testing guide (`v0.2.0-beta.1`)

This is the single entry point for a community tester of the
`v0.2.0-beta.1` pre-release. It links to the detailed guides instead of
repeating them, so follow the links for every flag and field.

## What the beta is, and what it is not

The beta opens the end-to-end autonomous delivery flow on OpenShift to
outside teams: a labelled GitHub issue goes through admission, generation,
verification in a Kata sandbox, independent review, a pull request and a
gated merge, and, for a project manifest with delivery, on to production.
The flow console shows every stage and every stop.

It is:

- **A pre-release for evaluation on disposable clusters.** Install it on a
  cluster you can recreate, against a repository you can afford to receive
  autonomous pull requests.
- **A request for feedback.** We want to learn where the flow stops on your
  repository, your model and your cluster, and what was confusing.

It is not:

- **Production-supported.** There is no support guarantee, no service level
  and no upgrade promise between pre-releases.
- **A claim that the Beta exit criteria are met.** The
  [release plan](releases/release-plan.md#alpha--beta) sets measurable
  exit criteria (delivery rates per repository and model path, a kernel
  sandbox, signed images, installation by the documentation). The name marks
  community testing; your results help measure those criteria.
- **Verified on every part of the OpenShift path.** Several pieces are
  marked in their own guides as unit-tested only, or not yet run on a live
  cluster: the one-command `openshift up`, the
  [operator credential](operations/openshift-operator-credential.md), the
  OLM channels, the console Route and parts of the production role (see the
  [OpenShift status table](operations/openshift.md#status)). Expect to
  find problems there, and report them.

## Supported targets

| Target | Use | Notes |
|---|---|---|
| OpenShift 4 with OpenShift sandboxed containers (Kata) and OpenShift Pipelines | The beta target | `./install.sh openshift up` installs both operators ([quick start](operations/openshift.md#quick-start-one-command), [OLM prerequisites](operations/openshift.md#olm-prerequisites)). Kata needs nodes that can run it: bare metal or nested virtualization with the full RHCOS extensions. OpenShift Local cannot install Kata ([sandbox runtime](operations/openshift.md#sandbox-runtime)). A `crun` RuntimeClass exists for compatibility checks only: it gives no kernel sandbox, so do not run generated code with it outside a throwaway cluster. |
| kind on a Linux amd64 host | Local evaluation of the inner loop | `./install.sh quickstart` ([quickstart](quickstart.md)). The sandbox there is gVisor. It is a quicker way to learn the flow, but it does not exercise Kata or OpenShift Pipelines. |

Other Kubernetes distributions and managed clouds are not validated.

## Prerequisites checklist

- [ ] **A disposable OpenShift 4 cluster** with nodes that can run Kata, a
  default StorageClass (optionally a ReadWriteMany class for the shared
  caches, see [storage classes](operations/storage.md)), and egress from
  the cluster to GitHub and to your model endpoint.
- [ ] **A cluster administrator, once.** The administrator bootstraps the
  [operator credential](operations/openshift-operator-credential.md#requirements);
  later commands renew it themselves. Read what it creates first: a standing
  `cluster-admin` ServiceAccount whose token lives on your workstation.
  Remove the `operatorCredential` block to keep a personal login instead.
- [ ] **A workstation** that runs the installer: Linux amd64, Git, Python
  3.11 or newer, Podman or Docker ([quickstart prerequisites](quickstart.md#prerequisites)),
  plus `kubectl` access to the cluster.
- [ ] **A GitHub repository you administer**, default branch `main`, with a
  GitHub Actions check that runs its tests on every pull request, and the
  GitHub CLI logged in as the account the installation acts as
  ([bring your own repository](bring-your-own-repository.md#prerequisites)).
  Supported builds: Maven, Gradle, npm, Go or Python, with the
  [limitations](bring-your-own-repository.md#limitations) listed there.
- [ ] **A model endpoint your team operates or buys**: OpenAI Chat
  Completions with streaming and tool calling, HTTPS on 443 with a public
  certificate, and a bearer token, fast enough for the startup benchmark
  ([what you provide](operations/bring-your-own-model.md#what-you-provide)).
  The maintainers' remote model bridge is a development convenience, not the
  path for testers.
- [ ] **Resources.** For kind, the [quickstart](quickstart.md#prerequisites)
  gives initial figures (4 CPUs, 6 GiB available RAM, 15 GiB free disk). No
  sizing is documented for OpenShift yet. Kata adds a per-pod overhead that
  the installer reads from the RuntimeClass, and each worker pod and the
  verifier run their own model gateway, so size the model provider's rate
  limits for those parallel calls.

## A 30-minute path

The steps below are the order to follow. The time depends on your cluster:
installing the operators and the `KataConfig` reboots worker nodes and can
take much longer than the rest, so do the first step ahead of time if you
can.

1. **Install.** Copy and edit the example configuration (kubeconfig,
   context, repository, model endpoint document and token file), check the
   offline plan, then stand the stack up:

   ```bash
   cp examples/openshift-beta.json ocp.json
   ./install.sh openshift up --config ocp.json --plan
   ./install.sh openshift up --config ocp.json
   ./install.sh openshift status --config ocp.json
   ```

   The model endpoint document and token file come from
   `./install.sh model-upstream openai-compatible ...`
   ([bring your own model endpoint](operations/bring-your-own-model.md#a-any-openai-compatible-endpoint)).
   `up` refuses a configuration without a model endpoint before it changes
   anything. To see admission problems as a comment on the issue, set
   `"admissionFeedback": true` in the `install` block (off by default;
   [admission feedback](operations/admission-feedback.md)).
2. **Operator credential.** With the `operatorCredential` block in the
   file, the first `up` bootstraps it from a fresh administrator login, or
   bootstrap it explicitly before `up`:

   ```bash
   ./install.sh openshift credentials bootstrap --config ocp.json --admin-user USER --password-stdin
   ./install.sh openshift credentials status --config ocp.json
   ```

   The password is read without echo and never stored
   ([install process](operations/openshift-operator-credential.md#install-process)).
3. **Generate and review the project manifest.** The generator only reads
   your repository; it runs none of its code:

   ```bash
   ./install.sh init-manifest --repository OWNER/REPO --output REPO.project.json
   ```

   Read every note in `REPO.project.json.review.md` and adjust the manifest
   so that verification runs what your required CI check runs, and check
   `publication.allow` and the change limits
   ([review the notes](bring-your-own-repository.md#2-review-the-notes-and-adjust),
   [make verification match CI](bring-your-own-repository.md#3-make-verification-match-ci)).
   Point `install.projectManifest` at it and run `up` again. The first
   install creates the merge rule and prints its ID: set `merge.rulesetID`
   and rerun. Changing the manifest of a running installation later needs a
   `down` and `up` today ([#1304](https://github.com/os-santiago/ai-sdlc/issues/1304)).
4. **Label a first small issue.** File an issue as described in
   [a good first issue](#a-good-first-issue), then add the label
   `ai-sdlc:shadow` as the GitHub account the installation authorized.
   Filing alone does nothing.
5. **Watch the flow console.**

   ```bash
   ./install.sh console --cluster NAME
   ```

   On OpenShift this prints the console's admitted Route URL when
   `console.route` is configured, and otherwise starts a port-forward
   ([flow console route](operations/openshift.md#flow-console-route)). Type
   the issue number in the Issue filter.

## A good first issue

Start small. A first issue that succeeds tells you the installation works;
a large one mostly tells you about the limits.

- **The `## Acceptance criteria` format.** A heading `## Acceptance
  criteria` followed by a bullet list, one observable outcome per bullet,
  and a description of at least 120 characters. No sign-off, approval,
  budget or deadline notes, and no delivery obligations in the criteria
  ([issue format](try-it.md#issue-format)).
- **Small scope inside the manifest's publication scope.** The change and
  its tests should touch a handful of files under `publication.allow`,
  within `maxChangedFiles` and the byte limits. A candidate outside them is
  refused (`out-of-publication-scope`, `delta-too-large`); split bigger work
  into one issue per observable outcome
  ([scope limits](bring-your-own-repository.md#scope-limits)).
- **Preferably a bug fix that a new test can prove.** Verification requires
  a new test that fails on the base code and passes with the change, so an
  issue whose criteria name the failing behavior (input and expected
  result) is the easiest to verify.

For example:

```markdown
`parse_duration("90s")` returns 9 instead of 90 seconds: the parser drops
the last digit of a seconds value. Fix the parser so that seconds values
are read in full.

## Acceptance criteria

- `parse_duration("90s")` returns 90.
- `parse_duration("5s")` still returns 5.
- A test covers both values and fails on the current code.
```

## What to expect

Be ready for a stop on your first issues. Every stop is fail-closed and
names its stage and reason, which is exactly the feedback we need.

### Timing

What has been measured on the beta so far, on the maintainers' disposable
OpenShift cluster, is limited:

- **Verification in Kata takes about 7.3 minutes per attempt.** A repair
  runs verification again, so an issue that needs a repair spends that
  time at least twice, on top of generation, review, publication and your
  repository's required CI check.
- **One CWE-79 (cross-site scripting) issue was delivered to production
  unattended, after one repair.**
- **Another issue was refused for generator quality**: the candidate's new
  tests did not fail on the base code, so verification refused it as
  `refused-no-failing-test`. The analysis is in
  [#1317](https://github.com/os-santiago/ai-sdlc/issues/1317).

There is no measured success rate or end-to-end duration for the OpenShift
beta. The 4 to 8 minute figure in [try it](try-it.md) comes from earlier
runs on kind with a hosted model, not from Kata. Your timing depends on the
model's speed, the size of your test suite and your cluster's storage.

### Outcomes

Each labelled issue ends in one of these:

| Outcome | What you see | What it means |
|---|---|---|
| **Delivered** | A pull request opens, passes the required check and merges; the issue closes. With delivery configured, the outer loop continues to production. | The change passed verification and independent review. |
| **Refused, with a reason** | The console row ends with the stage and diagnostic, for example `verify · refused-candidate-failed`, `refused-no-failing-test`, `out-of-publication-scope`, or review `request-changes`. | A gate rejected the candidate. A repair may run first; when the repair is spent, the refusal is final (`terminal-rejection`). |
| **Stopped as uncertain or infrastructure** | The row ends in a stop such as `verification-stopped` with cause `verification-timeout`, `verification-out-of-memory` or `candidate-dependencies-unavailable`, or a quarantine (`publication-quarantined`, `merge-quarantined`); it appears in "What is wrong now". | The runtime could not decide safely and spent no repair. Usually an operator step (more time or memory, a dependency cache) or a retry once the cluster's load eases. |
| **Needs clarification** | Admission decision `needs-clarification` (or `requires-decomposition`). With admission feedback on, one comment on the issue names each problem with a reason code. | Work never started. Edit the issue; every edit is evaluated again, without re-labelling. |

The full table of stops and fixes is in
[when it stops](try-it-detailed.md#when-it-stops). To retry after a
refusal or stop, remove the label, wait about 30 seconds and add it again.

## Reading the flow console and the factory API

The [flow console](operations/flow-console.md) is read-only. It never acts
on the flow.

- **Timeline.** One lane per issue, with a bar per stage: intake,
  admission, planning, generation, verification, review, publication,
  merge. The label column says where the work is now, or why it ended
  (`stage · diagnostic`). Click a bar for its events.
- **Factory view** (the Factory button, or `?view=factory`). Per flow: its
  outcome (delivered, failed, in progress), its category (for example
  `verification-refused`, `review-refused`, `verification-stopped`) and its
  cause (the decision, for example `candidate-failed`, `no-failing-test` or
  `verification-timeout`). Per station: queue and processing times. The
  [definitions](operations/flow-console.md#definitions) explain every
  figure.
- **Factory API.** The same figures as JSON, which is the most useful thing
  to attach to a report:

  ```bash
  curl -s 'http://127.0.0.1:8080/api/factory?lane=OWNER%2FREPO%2312'
  ```

  `?lane=` takes the URL-encoded `OWNER/REPO#ISSUE` and returns one flow
  with its outcome, category, cause, attempts, repairs, station path and
  deciding event. It carries only enumerated values, counts, durations,
  times and ids, never issue text or code
  ([HTTP interface](operations/flow-console.md#http-interface)). It does
  name your repository: remove that before sharing if the repository is
  private. Behind the console Route, open the same path in the browser
  session you logged in with.

## How to report results

Report every outcome, including a delivery: a success on a new repository,
language or model is data too.

- **Results and confusion**: open a
  [beta feedback](https://github.com/os-santiago/ai-sdlc/issues/new?template=beta-feedback.yml)
  issue. It asks for the environment, the ai-sdlc commit, the outcome, the
  decision and reason codes the console showed, the time to outcome and
  what was confusing.
- **A defect**: open a
  [beta bug](https://github.com/os-santiago/ai-sdlc/issues/new?template=beta-bug.yml)
  issue, with steps, expected and actual behavior, and sanitized output.
- **A vulnerability**: never in a public issue. Use private vulnerability
  reporting as described in [SECURITY.md](../SECURITY.md).

Give the full commit SHA of the ai-sdlc checkout you installed from
(`git rev-parse HEAD` in it). Useful attachments are the
`/api/factory?lane=...` JSON, the stage and diagnostic of the stop, and the
JSON of `./install.sh openshift status --config ocp.json` (or
`./install.sh doctor` on kind), after you read them.

**Never paste** tokens, passwords, kubeconfigs, the model credential file,
the operator credential directory, Secret data, private keys, private
endpoint URLs or code from a private repository. The installer never prints
a token; if something you are about to paste looks like one, leave it out.

## Known limitations

These are tracked as open issues. Read them before reporting the same
problem, and add your observations there:

- [#1304](https://github.com/os-santiago/ai-sdlc/issues/1304): project
  manifest rotation on a running installation.
- [#1305](https://github.com/os-santiago/ai-sdlc/issues/1305): an
  in-cluster model Service as the model upstream.
- [#1306](https://github.com/os-santiago/ai-sdlc/issues/1306): the model
  upstream probe and the gateway's real request shape.
- [#1315](https://github.com/os-santiago/ai-sdlc/issues/1315): the flow
  console Route's OpenShift login.
- [#1317](https://github.com/os-santiago/ai-sdlc/issues/1317): verification
  and a flaky integration test.

The guides also list their own limits: the
[OpenShift status table](operations/openshift.md#status),
[bring your own repository limitations](bring-your-own-repository.md#limitations),
[size and time limits of the model endpoint](operations/bring-your-own-model.md#size-and-time-limits),
and the [capability matrix](capabilities.md).

## Uninstall cleanly

1. **Tear the stack down.** `down` lists what it will delete and asks you
   to type the cluster name:

   ```bash
   ./install.sh openshift down --config ocp.json --plan                # list only
   ./install.sh openshift down --config ocp.json                       # delete the installation
   ./install.sh openshift down --config ocp.json --remove-operators    # also the operators up created
   ```

   Deleting the runtime namespace also deletes the installation's database
   backups. `--remove-operators` deletes the `KataConfig`, which reverts and
   reboots every worker node of the selected pools. `down` never deletes the
   production namespace or GitHub state
   ([quick start](operations/openshift.md#quick-start-one-command)).
2. **Revoke the operator credential.** `down` keeps it, so revoke it
   afterwards:

   ```bash
   ./install.sh openshift credentials revoke --config ocp.json
   ```

   For a cluster that no longer exists, add `--local-only --yes`
   ([rotation and revocation](operations/openshift-operator-credential.md#rotation-and-revocation)).
3. **Clean up GitHub and the model token yourself.** The merge rule
   (ruleset), the label, issues and pull requests stay in your repository.
   Revoke the model endpoint token at your provider if you created it for the
   beta.

On kind, `./install.sh uninstall --cluster NAME --yes` deletes the cluster
and its local state ([uninstall](quickstart.md#uninstall)).
