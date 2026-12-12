# Sample target: a first repository and a first issue

The easiest first target for [quickstart](quickstart.md) is a copy of one of
the two small public sample repositories that the evaluation corpus already
delivers end to end. Each uses only its language's standard library, runs its
tests in seconds and has a GitHub Actions `test` check:

| `--language` | Source | Verification | Sample issues |
|---|---|---|---|
| `python` (default) | [os-santiago/ai-sdlc-sample-python](https://github.com/os-santiago/ai-sdlc-sample-python) | `python3 -m unittest`, offline | `py-is-pangram`, `py-count-suffix`, `py-is-armstrong` |
| `go` | [os-santiago/ai-sdlc-sample](https://github.com/os-santiago/ai-sdlc-sample) | `go test ./...`, offline | `go-power-of-two`, `go-trim-values` |

Larger projects such as `quarkus-super-heroes` work too, but need a Maven
cache and more host memory; start with a sample.

## Create the copy

```bash
./install.sh sample-target --owner YOU                 # dry run: prints every step, changes nothing
./install.sh sample-target --owner YOU --yes           # does it with your gh account
```

With `--yes`, using the account of your `gh` session (`gh auth login`):

1. fetches the source's annotated `eval-v1` baseline tag into a new local
   repository and refuses unless that tag still names the commit pinned in
   the installer (the commit is checked out as `main`, so git prints no
   annotated-tag warning);
2. creates `YOU/ai-sdlc-sample-python` (`--name` to change it, `--private`
   for a private repository) with that commit as `main`, and pushes it. It
   refuses a repository that already exists;
3. checks that `main` is the baseline commit and that GitHub Actions are
   enabled, and warns if they are not (the `test` check must run for a merge);
4. creates the trigger label `ai-sdlc:shadow`;
5. writes the matching [project manifest](operations/project-manifest-installation.md)
   to `./ai-sdlc-sample-python.project.json` (`--manifest-out` to change it).
   `merge.rulesetID` is the placeholder `1`; quickstart records the real ID.

It is a copy, not a fork, so issues, Actions and pull requests belong to your
repository. It never deletes anything: if a step after the creation fails,
it names the repository and leaves it for you to finish or delete
(`gh repo delete YOU/ai-sdlc-sample-python`).

Then install against it:

```bash
./install.sh quickstart --repository YOU/ai-sdlc-sample-python \
  --project-manifest ai-sdlc-sample-python.project.json
```

## File the first issue

```bash
./install.sh first-issue --repository YOU/ai-sdlc-sample-python                  # prints title, body and steps
./install.sh first-issue --repository YOU/ai-sdlc-sample-python --body-out issue.md
./install.sh first-issue --repository YOU/ai-sdlc-sample-python --yes            # files it and adds the label
```

The dry run prints the issue (a small, reviewable change with an
`## Acceptance criteria` list, taken from the evaluation corpus) and the three
`gh` commands: create the label if missing, file the issue, add the label.
`--yes` runs them with your `gh` account; `--no-label` files the issue
without the label, so you can start it later. `--issue` picks another sample
issue, `--language go` the Go ones.

For your own repository, pass your own text:
`--title "..." --body issue.md`. Before anything is filed, the body is checked
for the basics admission requires ([issue format](try-it.md#issue-format)):
at least 120 characters and an `## Acceptance criteria` heading with a list.
This is a convenience check; admission in the runtime remains the authority.

## Template repository (for maintainers)

The samples are not marked as template repositories today. A maintainer can
offer the GitHub "Use this template" path as an alternative to
`sample-target` by marking a sample as a template:

```bash
gh repo edit os-santiago/ai-sdlc-sample-python --template
```

A repository created from a template starts from the source's default branch
(not the pinned `eval-v1` baseline) with a single squashed commit, so
`sample-target` stays the reproducible path: it pins the baseline commit the
evaluation corpus measures. Users of the template path then create the label
and manifest themselves (`./install.sh init-manifest --repository
YOU/REPO`, or the example manifest in
[`examples/ai-sdlc-sample-python.project.json`](../examples/ai-sdlc-sample-python.project.json)
with `repository` changed).
