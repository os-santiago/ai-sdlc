# Try it: deliver one issue and watch it (TL;DR)

You need an installation with delivery enabled for your repository and the flow
console. The [detailed guide](try-it-detailed.md) explains each step.

1. **Install** with delivery and the console (once per repository; see the
   [adoption guide](adoption.md) for the manifest and model endpoint).
   `./install.sh quickstart` does this step, including the merge rule ID, in
   one guided command ([quickstart](quickstart.md)); no repository yet?
   `./install.sh sample-target --owner YOU` creates one
   ([sample target](sample-target.md)). Manual installation (advanced): first
   resolve the image pins, including the console's, from a signed `containers`
   run on `main` (see [enable the console](operations/flow-console.md#with-the-installer);
   use a new `--output` directory each time):

   ```bash
   python3 tools/install_images.py --run RUN_ID --revision FULL_COMMIT_SHA \
     --include-console --output /tmp/ai-sdlc-images
   ```

   Then install. The first run creates the merge rule, stops and prints its ID;
   set `merge.rulesetID` in the manifest and run it again:

   ```bash
   ./install.sh local --cluster my-eval --repository OWNER/REPO \
     --environment ai-sdlc-production --profile verification \
     --independent-review --publication --merge --review-repair \
     --github-auth gh-cli \
     --model-upstream upstream.json --project-manifest manifest.json \
     --images /tmp/ai-sdlc-images/images.lock.json --flow-console
   ```

2. **Open the console** with `./install.sh console --cluster my-eval`, or by hand:

   ```bash
   kubectl --kubeconfig ~/.local/state/ai-sdlc/my-eval/kubeconfig \
     --context kind-my-eval -n ai-sdlc-runtime \
     port-forward svc/ai-sdlc-flow-console 8080:8091
   ```

   Then browse to <http://127.0.0.1:8080/>. (The kubeconfig lives under
   `$XDG_STATE_HOME` instead of `~/.local/state` if you set it.)

3. **File a small issue** (`./install.sh first-issue --repository OWNER/REPO`
   prints a ready one for a sample target) in that repository, with an `## Acceptance criteria`
   section, inside a package that already exists (see
   [issue format](#issue-format)):

   ```markdown
   Report odd numbers.

   ## Acceptance criteria

   - `is_odd(n: int) -> bool` reports whether n is odd.
   - Tests cover 0, a negative odd number and a positive even number.
   ```

4. **Add the label `ai-sdlc:shadow`** to the issue, as the GitHub account the
   installation authorized. Creating the issue alone does nothing.

5. **Watch it** in the console: type the issue number in the "Issue" filter.
   In about 4 to 8 minutes with a hosted model (median under 5 in our runs),
   the row goes through generation, verification, review, publication and merge. A pull request
   opens and merges, and the issue closes.

## Issue format

> **Required: an acceptance criteria heading with a bullet list under it.**
> Use `## Acceptance criteria`; the other accepted forms (such as `## AC`)
> are listed below. Without one, the issue is decided `needs-clarification`
> and never starts. A heading such as `## Expected`, `## Requirements` or a
> bare `## Acceptance` is not read as criteria. The smallest issue that
> starts:
>
> ```markdown
> Add an is_odd helper to the numbers module so callers stop reimplementing
> the modulo check, with tests next to the existing ones.
>
> ## Acceptance criteria
>
> - `is_odd(n: int) -> bool` returns True for odd n and False otherwise.
> ```
>
> The description must be at least 120 characters by default (rule below).

Admission reads the issue before any work starts. It needs:

- **A heading for the criteria.** Use `## Acceptance criteria` (or `## AC`),
  at any level from `#` to `######`. When the issue has no such heading with
  a list, these are accepted too: `## Acceptance criterion` and
  `## Criterios de aceptación`, and either form in any case, in bold, or with
  a trailing colon (`## Acceptance Criteria:`). `## Acceptance` alone is not
  accepted, because it also heads sign-off notes. These need a space after the `#` run, and
  headings inside fenced code blocks (```` ``` ````) are ignored. A bold line
  or plain text such as `Acceptance criteria:` is not a heading and does not
  count.
- **A list under that heading**: at least one bullet (`- ...` or `* ...`), a
  numbered item (`1. ...`) or a checkbox (`- [ ] ...`), one observable outcome
  per item, before the next heading. A heading with only prose under it
  counts as no criteria. Only the section that supplies the criteria is
  exempt from the operational-notes rule below; any other section, even a
  second `## Acceptance criteria`, is checked like the rest of the issue.
- **Under a heading other than `## Acceptance criteria` or `## AC`, no
  sign-off notes**: approvals, expiry, budget, authority or deadline notes in
  the section or in an item ("Approval by the platform lead expires Friday",
  or "Approval from the platform lead is required." followed by "The change
  request expires Friday.") are refused (`criterion-operational-note`). If
  they describe product behavior, use the heading `## Acceptance criteria`.
- **A description of the change**: by default at least 120 characters
  (`triggers.min_body_length` in the repository contract).
- **Criteria that can all be met together.** Ask for a behavior and its
  observable result rather than a specific test level, unless that level
  matters. The independent review accepts an executed test at the same or a
  stronger level (an integration test against the real query for "a unit
  test of the ordering"), but criteria that contradict each other, or that
  name a test level the project's verification never runs or that cannot
  observe the behavior, stop the work at review as `criterion-conflict`
  without a repair
  ([criterion conflicts](operations/independent-review-controller.md#criterion-conflicts)).
- **Only reviewable criteria**: no delivery obligations (independent review,
  required checks, signed build, provenance, deployment), no "byte-for-byte" or
  "every other file unchanged" clauses, and no sections with approvals,
  expiry, budget or deadline notes. See
  [Definition of Ready](../spec/definition-of-ready.md).
- **Criteria a test can check** ([readiness](../spec/definition-of-ready.md#readiness-rd1-rd4)):
  an issue whose criteria are all vague is refused as
  `criteria-not-observable`. A criterion is vague when it is only a vague
  phrase ("Faster", "It works correctly", "Funciona correctamente"), the
  same after a generic subject ("The bug is fixed."), or a short subject
  with a comparison that has no baseline ("The page loads faster.", "Error
  handling is improved.") and names nothing concrete (no number, code
  span, path, HTTP method or quoted value). A specific subject ("The login
  redirect loop is fixed") or saying anything more ("is cached so repeat
  visits are faster") makes it testable enough to admit. Plain
  testable phrasing such as "Heroes are sorted by name" or "La búsqueda no
  distingue mayúsculas" is fine. Two criteria that are the same statement
  with a different status code or limit (`POST /api/heroes` with an empty
  `name` returns `400` / returns `422`; `name` accepts at most 50 / at most
  100 characters) are refused as `criteria-contradictory`. A bullet is read
  with the bullets it is nested under and with a label line above it
  ("For heroes:", "**As an admin**"), so the same request with a different
  outcome per role or case is fine.

Admission also reports **advisories** that never stop work: some (not all)
criteria are vague (`criterion-not-observable`), no module,
component, file or endpoint is named (`module-not-named`), or more than 8
criteria where the installation sets no ceiling (`criteria-count-high`).
When the issue is refused for another reason, the feedback comment lists them
too, so one edit fixes everything. The
[issue form](bring-your-own-repository.md#issue-form) that `init-manifest`
proposes for your repository asks for each of these.

An issue that does not meet these is decided `needs-clarification` and never
starts. With [admission feedback](operations/admission-feedback.md), ai-sdlc
posts one comment on the issue that names each problem and how to fix it. It
is on by default with `./install.sh openshift up` and the quickstart's
`delivery` profile, and off with a plain `./install.sh local` unless you pass
`--admission-feedback`. Edit the issue to fix it; every edit is evaluated
again, with no need to re-label. Without admission feedback the decision
appears only in the console (stage `admission`, diagnostic
`needs-clarification`).

If it stops, the row's label names the stage and diagnostic (for example
`verify · refused-candidate-failed`, or `generate · generation-no-change` when
the generator finished without proposing a change). Blocked or quarantined
work also appears in the "What is wrong now" box. With admission feedback
enabled, a lane that stops for good at generation or verification also gets
one comment on the issue that names the stop and what to do
([stop feedback](operations/admission-feedback.md#stop-feedback)).
To retry, remove the label, wait about 30 seconds and add it again. Common
stops and fixes are in the [detailed guide](try-it-detailed.md#when-it-stops).
