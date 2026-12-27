# Daily pre-release

Every day ai-sdlc ships a functional, validated pre-release that the community
can install and test (issue #1821). This runbook is how anyone cuts, verifies
and reproduces one. The first daily pre-release, `v0.2.0-beta.2`, was cut by
hand; from then on the notes and the summary deck come from
`tools/release/daily_release.py`.

A daily pre-release is a GitHub **pre-release** for evaluation on disposable
clusters, like `v0.2.0-beta.1`. It does not claim the stage exit criteria in
the [release plan](../releases/release-plan.md#exit-criteria) or the release
gates of the [regression watch](../development/regression-watch.md#how-the-battery-steers-work).
Those decide a stage promotion (Beta, Release Candidate, General
Availability), not a daily pre-release. The release notes say so.

## Versioning

- Tags are `vMAJOR.MINOR.PATCH-beta.N`, for example `v0.2.0-beta.2`, with
  **one tag per day** at most. `N` goes up by one for each daily pre-release.
  A day without a validated candidate has no release, and the next day takes
  the next `N`: numbers are never reused, and gaps are allowed.
- The tool refuses a version that is not in this form, that is not newer than
  the previous tag (by major, minor, patch, stage and `N`; alpha < beta < rc <
  final), or that already exists as a tag for another commit. A tag that
  names the candidate itself is accepted, so a published release can be
  reproduced.
- `MAJOR.MINOR.PATCH` changes only with a planned stage step; a daily release
  never changes it on its own.

## The candidate rule

The candidate is one commit of `main`, named by its full 40-character SHA,
that:

1. is on `main` (`git merge-base --is-ancestor CANDIDATE origin/main`) and
   descends from the previous tag, with at least one commit since then;
2. has **every** check run completed with `success`, `skipped` or `neutral`.
   A failed, cancelled, timed-out, stale, queued or in-progress check is red;
3. has its container images built and signed: at least one `images (NAME)`
   check run, and a `sign (NAME)` check run for each of them (the
   `containers` workflow on the push to `main`).

Pick the newest commit of `main` that meets the rule, so the release carries
the most fixes. Record the listing of its check runs; the tool checks it:

```bash
git fetch origin main --tags
CANDIDATE=$(git rev-parse origin/main)   # or an older green commit of main
gh api --paginate --slurp "repos/os-santiago/ai-sdlc/commits/$CANDIDATE/check-runs?per_page=100" \
  > "$WORK/checks.json"
```

`$WORK` is a new working directory outside the checkout. The listing must be
complete: the tool compares the number of check runs with GitHub's
`total_count` and refuses a truncated listing.

## The validation gate

Build a cluster from the candidate revision and record the outcome as
validation evidence:

1. **Install or upgrade** from that revision: a fresh `./install.sh openshift up`
   (or `local` on kind), or an upgrade with `up` over the previous release.
   An upgrade from the previous tag is the preferred gate, since that is what
   testers do. Record the result and its duration.
2. **One end-to-end flow** on that cluster: label one issue of a test
   repository and let the flow run to its terminal outcome (delivered, or
   stopped). Record the lane, the outcome, the attempts, each stage's
   duration, the model calls and tokens, and the stop reason if it stopped.

Write the evidence file against
[`spec/daily-release-evidence.schema.json`](../../spec/daily-release-evidence.schema.json).
The fixture `tools/release/fixtures/evidence.json` is a complete example:

| Field | Meaning |
| --- | --- |
| `schema` | `ai-sdlc/daily-release-evidence/v1` |
| `revision` | Full commit the cluster was built from. Must equal the candidate. |
| `date` | UTC date of the validation, `YYYY-MM-DD`. May not precede the candidate's commit date. |
| `cluster.kind`, `cluster.platform` | `sno`, `openshift` or `kind`; platform and version such as `openshift-4.21`. |
| `install.mode`, `install.result`, `install.seconds` | `install` or `upgrade`; `pass` or `fail`; duration. |
| `install.from_revision` | Required for an upgrade: the full commit installed before. |
| `flow.lane`, `flow.outcome`, `flow.attempts`, `flow.stop_reason` | Lane name; `pass`, `fail` or `uncertain`; attempts (1-10); the named stop class, or `null`. |
| `stages[]` | `{name, seconds}` per stage, in flow order, unique names. |
| `model.calls`, `model.input_tokens`, `model.output_tokens` | Model calls and tokens of the flow. |

Every value is a number, an enumerated word or a short identifier. The
evidence must not contain any credential, token, hostname, IP address, URL,
cluster domain, e-mail address or local path. The tool refuses such a value
anywhere in the file (keys included) through its refusal list, and it refuses
any field the schema does not declare, so the file cannot carry anything else.
A refusal names the field and the rule, never the value.

### Optional context

Highlights, known limitations and upgrade notes are written by the releaser
in an optional context file
([`spec/daily-release-context.schema.json`](../../spec/daily-release-context.schema.json),
example `tools/release/fixtures/context.json`). Each entry is one plain
sentence or short paragraph. Refer to issues as `#N` and to documents by
repository path; the same refusal list applies, so URLs, hostnames and paths
outside the repository are refused. Without it, the notes carry a standard
limitation and the standard upgrade command.

## What blocks a release

Any of these stops the day's release; fix the cause or take an older
candidate:

- The candidate breaks the candidate rule: red, pending or missing checks,
  images not built or not signed, not on `main`, nothing new since the
  previous tag.
- The validation gate did not pass: the install or upgrade failed, the flow
  outcome is `fail` or `uncertain`, or a passing flow carries a stop reason.
- The evidence names another revision, is dated before the candidate commit,
  misses a field or adds one, or holds sensitive data.
- An open regression of class R1 (an unsafe negative case, see the
  [regression watch](../development/regression-watch.md)), or a known open
  security or data-loss defect in the candidate. The tool does not check
  these: the releaser does, before cutting the release.

The tool exits 1 with `refused: <reason>: <message>` and writes nothing. The
reasons are `version-format`, `previous-tag-format`, `candidate-format`,
`version-not-newer`, `tag-exists`, `evidence-unreadable`, `evidence-schema`,
`evidence-sensitive`, `evidence-revision-mismatch`, `evidence-predates-candidate`,
`evidence-install-not-pass`, `evidence-upgrade-without-origin`,
`evidence-outcome-not-pass`, `evidence-stop-reason-on-pass`,
`evidence-duplicate-stage`, `checks-unreadable`, `checks-incomplete`,
`checks-empty`, `checks-wrong-revision`, `checks-red`, `checks-no-images`,
`checks-unsigned-image`, `context-unreadable`, `context-schema`,
`context-sensitive`, `git-unknown-commit`, `git-unknown-tag`,
`git-not-on-main`, `git-not-descendant`, `git-nothing-to-release`,
`git-failed` and `output-exists`.

## Write the notes and the deck

```bash
python3 tools/release/daily_release.py \
  --version v0.2.0-beta.N --previous-tag v0.2.0-beta.M \
  --candidate "$CANDIDATE" --checks "$WORK/checks.json" \
  --evidence "$WORK/evidence.json" --context "$WORK/context.json" \
  --output "$WORK/release"
```

It reads only local files and the local git objects (fetch `main` and the
tags first) and writes a new directory with:

- `release-notes.md`: the header, highlights, the validation summary and
  stage timings, every first-parent commit since the previous tag grouped by
  kind (Conventional Commit type; the pull request number is taken from the
  squash-merge subject `(#N)` or a merge commit, otherwise the short SHA is
  shown), known limitations, upgrade notes and how to install and give
  feedback;
- `summary-deck.html`: a self-contained deck (no script, no external
  resource) with six fixed slides: title and version, highlights, validation
  evidence, what changed (grouped, one example per group), known limitations
  and upgrade, how to install and give feedback.

The output depends only on the inputs and the git objects. Running it again
with the same inputs gives byte-identical files. Pull request titles are
escaped in both files: HTML in the deck, Markdown and HTML punctuation in
the notes, and `@name` is put in a code span so the notes mention no one.

### Turn the deck into a PDF

With LibreOffice installed, locally:

```bash
soffice --headless --convert-to pdf --outdir "$WORK/release" "$WORK/release/summary-deck.html"
```

That writes `summary-deck.pdf`, six 16:9 pages. If a desktop LibreOffice is
open, add `-env:UserInstallation=file://$WORK/lo-profile` so the conversion
uses its own profile. Check that it has six pages (`pdfinfo`) and read it
before you attach it. The HTML file also prints from a browser.

## Publish

1. Tag the candidate and push the tag (maintainers only):

   ```bash
   git tag -a v0.2.0-beta.N "$CANDIDATE" -m "ai-sdlc v0.2.0-beta.N"
   git push origin v0.2.0-beta.N
   ```

2. Create the **pre-release** from the generated notes, with the PDF and the
   evidence file attached:

   ```bash
   gh release create v0.2.0-beta.N --prerelease --verify-tag \
     --title "ai-sdlc v0.2.0-beta.N" --notes-file "$WORK/release/release-notes.md" \
     "$WORK/release/summary-deck.pdf" "$WORK/evidence.json"
   ```

3. Publishing starts the [`release-bootstrap`](../../.github/workflows/release-bootstrap.yml)
   workflow. It checks that the tag still names the commit, stamps and signs
   `get.sh` and `SHA256SUMS` keyless, and attaches them
   ([publishing the bootstrap](../quickstart.md#publishing-the-bootstrap)).
   Wait for it to pass, then paste the release-notes lines from its job
   summary (checksum and verification commands) into the notes.
4. Check the published release: `gh release view v0.2.0-beta.N` lists the
   four signed files, and the one-line bootstrap from the notes starts.

## Rolling back

A published pre-release with a defect is fixed forward by the next day's
release. To withdraw one, edit its notes with the defect and the replacement,
or delete the release and its tag (`gh release delete v0.2.0-beta.N
--cleanup-tag`). Its number is not reused. The tool itself only ever writes
its output directory; deleting it undoes everything it did.

## Reproducing a release

Anyone can check a published daily release: fetch the tag, download the
attached evidence file and the candidate's check runs, and run the tool with
the same version and previous tag into a new directory. The notes match the
published ones up to the bootstrap lines pasted after publication, as long
as the check runs of the candidate have not changed since (a re-run on GitHub
changes the listing).
