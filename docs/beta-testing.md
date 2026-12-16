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
  the start of community testing on OpenShift; your results help measure
  those criteria.
- **Verified beyond one cluster and one repository.** The maintainers ran
  the OpenShift path on one cluster against one repository
  ([OpenShift beta run evidence](evidence/2026-12-15-openshift-beta-kata-delivery.md)).
  The guides' own state notes are older than that record and still describe
  several pieces as unit-tested only or not run on a live cluster: the
  one-command `openshift up`, the
  [operator credential](operations/openshift-operator-credential.md), the
  OLM channels and the console Route. The
  [OpenShift status table](operations/openshift.md#status) also still lists
  the production role as kind-only apart from Route exposure, and the
  browser station as not OpenShift-ready. Where the state notes and the
  evidence record differ, the evidence record is the newer source, but it
  covers only that one run. Expect to find problems on your cluster, and
  report them.

## Supported targets

| Target | Use | Notes |
|---|---|---|
| OpenShift 4 with OpenShift sandboxed containers (Kata) and OpenShift Pipelines | The beta target | `./install.sh openshift up` installs both operators ([quick start](operations/openshift.md#quick-start-one-command), [OLM prerequisites](operations/openshift.md#olm-prerequisites)). The maintainers' run used OpenShift 4.21 ([evidence](evidence/2026-12-15-openshift-beta-kata-delivery.md)). Kata needs nodes that can run it: bare metal or nested virtualization with the full RHCOS extensions. OpenShift Local cannot install Kata ([sandbox runtime](operations/openshift.md#sandbox-runtime)). A `crun` RuntimeClass exists for compatibility checks only: it gives no kernel sandbox, so do not run generated code with it outside a throwaway cluster. |
| kind on a Linux amd64 host | Local evaluation of the inner loop | `./install.sh quickstart` ([quickstart](quickstart.md)). The sandbox there is gVisor. It is a quicker way to learn the flow, but it does not exercise Kata or OpenShift Pipelines. |

Other Kubernetes distributions and managed clouds are not validated.

## Prerequisites checklist

- [ ] **A disposable OpenShift 4 cluster** with nodes that can run Kata, a
  default StorageClass (optionally a ReadWriteMany class for the shared
  caches, see [storage classes](operations/storage.md)), and egress from
  the cluster to GitHub and to your model endpoint.
- [ ] **A kubeconfig file for the cluster** with its server, CA and a
  context. The installer downloads its own pinned `kubectl` and `helm`
  (`./install.sh tools`); the operator credential bootstrap reads only the
  server and CA from this file.
- [ ] **A cluster administrator, once**, to bootstrap the
  [operator credential](operations/openshift-operator-credential.md#requirements):
  either a still-valid administrator login in that kubeconfig (for example
  right after `oc login`), or the administrator's user name with the
  password on standard input (`--admin-user USER --password-stdin`). Later
  commands renew the credential themselves. Read what it creates first: a
  standing `cluster-admin` ServiceAccount whose token lives on your
  workstation. Remove the `operatorCredential` block to keep a personal
  login instead.
- [ ] **A workstation** that runs the installer: Linux amd64, Git, Python
  3.11 or newer, Podman or Docker
  ([quickstart prerequisites](quickstart.md#prerequisites)).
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
  It must be reachable from the cluster's pods and also from the
  workstation, which probes it before installing
  ([network](operations/bring-your-own-model.md#network-egress-and-allowlists)).
  The maintainers' remote model bridge is a development convenience, not the
  path for testers.
- [ ] **Resources.** For kind, the [quickstart](quickstart.md#prerequisites)
  gives initial figures (4 CPUs, 6 GiB available RAM, 15 GiB free disk). No
  sizing is documented for OpenShift yet. Kata adds a per-pod overhead that
  the installer reads from the RuntimeClass, and each worker pod and the
  verifier run their own model gateway, so size the model provider's rate
  limits for those parallel calls.

## First delivery path

These are the hands-on steps, in order. Their duration has not been
measured. The first `up` also installs the operators and a `KataConfig`,
which reboots worker nodes one at a time; the example configuration allows
up to an hour for it (`timeouts.kataSeconds`), so plan for that wait on top
of the steps.

1. **Get the release.** Take the tag and its full commit SHA from the
   release notes and check out exactly that commit (or let
   [`get.sh`](quickstart.md#one-line-bootstrap) fetch it with
   `--ref TAG --commit COMMIT`). `install.images: auto` installs the signed
   images of the checked-out commit, so it needs a release tag's commit or a
   `main` commit with a signed `containers` run. Then fetch the pinned
   tools that the `openshift` commands use:

   ```bash
   git clone https://github.com/os-santiago/ai-sdlc.git && cd ai-sdlc
   git checkout --detach COMMIT
   ./install.sh tools
   ```

2. **Prepare the model endpoint.** Generate the endpoint document and the
   token file. The key is read from the environment, a file or a prompt
   without echo, never from the command line
   ([bring your own model endpoint](operations/bring-your-own-model.md#a-any-openai-compatible-endpoint)):

   ```bash
   mkdir -p ~/ai-sdlc-beta
   ./install.sh model-upstream openai-compatible \
     --url https://models.example.com/v1/chat/completions --model team-model \
     --output-dir ~/ai-sdlc-beta/model
   ```

3. **Generate and review the project manifest.** The generator only reads
   your repository; it runs none of its code:

   ```bash
   ./install.sh init-manifest --repository OWNER/REPO --output ~/ai-sdlc-beta/manifest.json
   ```

   Read every note in `manifest.json.review.md` and adjust the manifest so
   that verification runs what your required CI check runs, and check
   `publication.allow` and the change limits
   ([review the notes](bring-your-own-repository.md#2-review-the-notes-and-adjust),
   [make verification match CI](bring-your-own-repository.md#3-make-verification-match-ci)).
   Leave the `merge.rulesetID` placeholder; step 6 fills it.

4. **Write the configuration.** Copy the example next to those files:

   ```bash
   cp examples/openshift-beta.json ~/ai-sdlc-beta/ocp.json
   ```

   Then edit:

   - `cluster`: a name of your own for this installation;
   - `kubeconfig` and `context`: the file and context from the
     prerequisites;
   - `install.repository`: `OWNER/REPO`;
   - `install.modelUpstream`: `model/model-upstream.json`;
   - `install.modelCredentialFile`: `model/model-credential`;
   - `install.projectManifest`: `manifest.json`.

   Paths are relative to the configuration file. `up` refuses a
   configuration whose files do not exist, or that has no model endpoint,
   before it changes anything. To see admission problems as a comment on
   the issue, add `"admissionFeedback": true` to the `install` block (off by
   default; [admission feedback](operations/admission-feedback.md)).
5. **Bootstrap the operator credential.** With a still-valid administrator
   login in the kubeconfig, no password is needed; otherwise pass the user
   name and type the password when prompted
   ([install process](operations/openshift-operator-credential.md#install-process)):

   ```bash
   ./install.sh openshift credentials bootstrap --config ~/ai-sdlc-beta/ocp.json
   # or: ./install.sh openshift credentials bootstrap --config ~/ai-sdlc-beta/ocp.json --admin-user USER --password-stdin
   ./install.sh openshift credentials status --config ~/ai-sdlc-beta/ocp.json
   ```

6. **Install.** Check the offline plan, then stand the stack up:

   ```bash
   ./install.sh openshift up --config ~/ai-sdlc-beta/ocp.json --plan
   ./install.sh openshift up --config ~/ai-sdlc-beta/ocp.json
   ./install.sh openshift status --config ~/ai-sdlc-beta/ocp.json
   ```

   The first install creates the merge rule (ruleset), prints its ID and
   stops: set `merge.rulesetID` in `manifest.json` to that ID and run `up`
   again. Changing the manifest of a running installation later needs a
   `down` and `up` today ([#1304](https://github.com/os-santiago/ai-sdlc/issues/1304)).
7. **Label a first small issue.** File an issue in the repository named by
   `install.repository`, as described in
   [a good first issue](#a-good-first-issue), then add the label
   `ai-sdlc:shadow` as the GitHub account the installation authorized.
   Filing alone does nothing.
8. **Watch the flow console.** `NAME` is the `cluster` value of your
   configuration:

   ```bash
   ./install.sh console --cluster NAME
   ```

   On OpenShift this prints the console's admitted Route URL when
   `console.route` is configured, and otherwise starts a port-forward and
   prints its local URL
   ([flow console route](operations/openshift.md#flow-console-route)). Open
   the printed URL and type the issue number in the Issue filter.

## A good first issue

Start small. A first issue that succeeds tells you the installation works;
a large one mostly tells you about the limits.

- **The `## Acceptance criteria` format.** A heading `## Acceptance
  criteria` followed by a bullet list, one observable outcome per bullet,
  and a description of at least 120 characters. Other headings, such as
  `## Expected`, do not count. No sign-off, approval, budget or deadline
  notes, and no delivery obligations in the criteria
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
`parse_duration("90s")` returns 9 instead of 90: the parser reads only the
first digit of a seconds value, so every value of two or more digits is
wrong. Fix the parser so that seconds values are read in full.

## Acceptance criteria

- `parse_duration("90s")` returns 90.
- `parse_duration("120s")` returns 120.
- `parse_duration("5s")` still returns 5.
- A test covers these values and fails on the current code.
```

## What to expect

Be ready for a stop on your first issues. Every stop is fail-closed and
names its stage and reason, which is exactly the feedback we need.

### What the maintainers observed

The only beta data so far is maintainer-reported, from one OpenShift 4.21
cluster with Kata, against one Quarkus multi-module Maven repository, with
the project's development model bridge as the model endpoint. The
[evidence record](evidence/2026-12-15-openshift-beta-kata-delivery.md) has
the details. In short:

- **Verification in Kata took about 7.2 to 7.4 minutes per attempt** for
  that repository's suite (two modules, integration tests included). A
  repair runs verification again, so an issue that needs a repair spends
  that time at least twice, on top of generation, review, publication and
  the repository's required CI check. Your suite will take its own time.
- **A CWE-79 (cross-site scripting) issue was delivered to production with
  no human step, after one repair.** The first verification attempt refused
  the candidate on real integration-test failures; the repaired candidate
  passed, was reviewed, merged with green CI and deployed. An earlier,
  broader issue had been refused for scope and split in two; the other half
  was delivered too.
- **Another issue was not delivered.** It first waited at admission
  because it used `## Expected` instead of `## Acceptance criteria`. After
  the edit, its candidates were refused (`refused-no-test-change`, then
  `refused-no-failing-test`: the candidate's tests did not fail on the base
  code), and the refusal was final after the single repair. The analysis
  in [#1317](https://github.com/os-santiago/ai-sdlc/issues/1317) also found
  a separate verification defect, fixed in
  [#1318](https://github.com/os-santiago/ai-sdlc/pull/1318).

There is no measured success rate or end-to-end duration for the OpenShift
beta. A battery to measure one is in progress, and the evidence record will
be updated with it. The 4 to 8 minute figure in [try it](try-it.md) comes
from earlier runs on kind with a hosted model, not from Kata.

### Outcomes

Each labelled issue ends in one of these:

| Outcome | What you see | What it means |
|---|---|---|
| **Delivered** | A pull request opens, passes the required check and merges; the issue closes. With delivery configured, the outer loop continues to production. | The change passed verification and independent review. |
| **Refused, with a reason** | The console row ends with the stage and diagnostic, for example `verify · refused-candidate-failed`, `refused-no-failing-test`, `out-of-publication-scope`, or review `request-changes`. | A gate rejected the candidate. A repair may run first; when the repair is spent, the refusal is final (`terminal-rejection`). |
| **Stopped as uncertain or infrastructure** | The row ends in a stop such as `verification-stopped` with cause `verification-timeout`, `verification-out-of-memory` or `candidate-dependencies-unavailable`, or a quarantine (`publication-quarantined`, `merge-quarantined`); it appears in "What is wrong now". | The runtime could not decide safely and spent no repair. Usually an operator step (more time or memory, a dependency cache) or a retry once the cluster's load eases. |
| **Stopped without a change** | The row ends at generation with `generation-no-change` (the generator finished without proposing a change). With admission feedback on, one comment on the issue names the stop and what to do, as it does for any terminal generation or verification stop ([stop feedback](operations/admission-feedback.md#stop-feedback)). | Usually acceptance criteria that do not name an observable change. Clarify them, then re-label. |
| **Stopped at review: criterion conflict** | The row ends at review with `criterion-conflict`, and no repair runs. With admission feedback on, the stop comment says the criteria cannot all be met as written ([stop feedback](operations/admission-feedback.md#stop-feedback)). | Two criteria contradict each other, or one names a test level verification never runs or one that cannot observe the behavior (for example "a unit test" for an ordering a database query decides). Reconcile the criteria, then re-label ([criterion conflicts](operations/independent-review-controller.md#criterion-conflicts)). |
| **Needs clarification** | Admission decision `needs-clarification` (or `requires-decomposition`). With admission feedback on, one comment on the issue names each problem with a reason code; without it, the decision shows only in the console. | Work never started. Edit the issue; every edit is evaluated again, without re-labelling. |

The full table of stops and fixes is in
[when it stops](try-it-detailed.md#when-it-stops). To retry after a
refusal or stop, remove the label, wait about 30 seconds and add it again.

## Reading the flow console and the factory API

The [flow console](operations/flow-console.md) is read-only. It never acts
on the flow.

- **Timeline.** One lane per issue, with a bar per stage: intake,
  admission, planning, generation, verification, review, publication,
  merge. The label column says where the work is now, or why it ended
  (`stage · diagnostic`). Click a work item to open its details.
- **Factory view** (the Factory button, or `?view=factory`). Per flow: its
  outcome (delivered, failed, in progress), its category (for example
  `verification-refused`, `review-refused`, `verification-stopped`) and its
  cause (the decision, for example `candidate-failed`, `no-failing-test` or
  `verification-timeout`). Per station: queue and processing times. The
  [definitions](operations/flow-console.md#definitions) explain every
  figure.
- **Factory API.** The same figures as JSON, at `/api/factory` under the
  URL that `./install.sh console` printed:

  ```bash
  curl -s 'CONSOLE_URL/api/factory?lane=OWNER%2FREPO%2312'
  ```

  `?lane=` takes the URL-encoded `OWNER/REPO#ISSUE` and returns one flow
  with its outcome, category, cause, attempts, repairs, station path and
  deciding event ([HTTP interface](operations/flow-console.md#http-interface)).
  It carries no issue text or code, but it is not anonymous: it names your
  repository, and its `productionUrl` is your configured production link.
  Behind the console Route, open the same path in the browser session you
  logged in with.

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
`./install.sh doctor` on kind). **Before attaching them, remove
`productionUrl`, `consoleRoutes`, `production.routes` and `clusterUID`**,
and the repository name if the repository is private.

**Never paste** tokens, passwords, kubeconfigs, the model credential file,
the operator credential directory, Secret data, private keys, private
endpoint URLs, cluster API server URLs, Route hosts, apps domains, cluster
UIDs, or code from a private repository. The installer never prints a
token; if something you are about to paste looks like one, leave it out.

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
   production namespace, operators or objects that `up` did not create, or
   GitHub state, and OLM leaves the operators' CRDs and possibly the
   `openshift-pipelines` namespace in place
   ([quick start](operations/openshift.md#quick-start-one-command)).
2. **Revoke the operator credential.** `down` keeps it, so revoke it
   afterwards. A full revoke needs a working administrator, through a valid
   administrator kubeconfig or the login options:

   ```bash
   ./install.sh openshift credentials revoke --config ocp.json --admin-user USER --password-stdin
   ```

   Without an administrator, the operator removes its own rights and only
   reports its service account and namespace for an administrator to delete
   ([rotation and revocation](operations/openshift-operator-credential.md#rotation-and-revocation)).
3. **A cluster that no longer exists.** Remove only the local state and the
   credential files:

   ```bash
   ./install.sh openshift down --config ocp.json --forget-state
   ./install.sh openshift credentials revoke --config ocp.json --local-only --yes
   ```

4. **Clean up GitHub and the model token yourself.** The merge rule
   (ruleset), the label, issues and pull requests stay in your repository.
   Revoke the model endpoint token at your provider if you created it for the
   beta.

On kind, `./install.sh uninstall --cluster NAME --yes` deletes the cluster
and its local state ([uninstall](quickstart.md#uninstall)).
