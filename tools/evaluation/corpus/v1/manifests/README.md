# Corpus v1 manifest templates

One `ai-sdlc.project/v1` template per corpus role, for the per-run evaluation
repositories that `tools/evaluation/eval_repos.py` creates:

| Role | Template | Baseline (`eval-v1`) | Derived from |
|---|---|---|---|
| `go` | `go.project.json` | `os-santiago/ai-sdlc-sample` | `examples/ai-sdlc-sample.project.json` |
| `python` | `python.project.json` | `os-santiago/ai-sdlc-sample-python` | `examples/ai-sdlc-sample-python.project.json` |
| `java` | `java.project.json` | `os-santiago/quarkus-super-heroes` | `examples/quarkus-super-heroes-rest-villains.project.json`, plus a `tekton` section for the `rest-villains` module of `runtime/k8s/deploy/tekton-ci/projects/quarkus-super-heroes.json` |

Each template holds exactly two placeholders: `"repository": "${REPOSITORY}"`
and `"merge": {"rulesetID": "${RULESET_ID}"}`. `eval_repos.py create` fills
the repository and sets `rulesetID` to `1`, a valid value for the installer's
first pass. `eval_repos.py install` then writes the real ID (see below).
Templates are not manifests until they are filled: the installer refuses the
placeholders. `TestEvaluationManifestTemplatesParse`
(`runtime/k8s/internal/project`) and `test_eval_repos.py` check that every
filled template passes the runtime parser and the installer's checks.

## Per-run repositories

Per-run repositories are public, live under `os-santiago`, are named
`ai-sdlc-eval-<role>-<runid>` and are deleted after the run. Each one starts
from the `eval-v1` annotated tag. For `go` and `python`, its `main` is exactly
the baseline commit, and so has the baseline tree. For `java`, `main` is the
baseline commit plus one commit that only removes the files listed under
[Java](#java). The kit checks the pushed `main` against the local head, and
checks that the copy commit's parent is the baseline. The report records
`commit` (baseline), `tree` (baseline tree), `head` (the run's `main`),
`headTree` (the tree of the run's `main`: the baseline tree unless the Java
copy commit changed it) and, for `java`, `removed`. A Java copy that finds
none of those files logs that it removes nothing.

`create` first makes an empty repository marked with the description prefix
`ai-sdlc evaluation run ` and the topic `ai-sdlc-eval`, and only then pushes.
It checks that GitHub Actions are enabled on the new repository. If anything
fails after the repository exists (a push refused for a missing `workflow`
scope, for example), it deletes the repository through the guarded `delete`.
A failed `gh repo create` deletes nothing: the name may belong to a
repository this run did not create. The clone's `origin` (the baseline
repository) is removed before any remote write, and `origin` is pointed at
the new repository only right before the push.
If the guard refuses, the error names the repository and the
`gh repo delete` command to run after reviewing it.

```bash
# 1. Create the repository, the ai-sdlc:shadow label and the filled manifest.
python3 tools/evaluation/eval_repos.py create --role go --run-id 20261201a --work-dir /var/tmp/eval-20261201a
# 2. Install. Arguments after -- go to ./install.sh; --repository and
#    --project-manifest come from the manifest (abbreviations of them are
#    refused too). With --merge, the first pass creates the merge rule and
#    stops with "Set merge.rulesetID to N"; the kit confirms that ruleset N
#    is the installer's rule on that repository (name, source and source
#    type, over every page), writes N into the manifest and runs the same
#    command again. Without --merge there is no hint and one pass suffices.
python3 tools/evaluation/eval_repos.py install \
  --manifest /var/tmp/eval-20261201a/ai-sdlc-eval-go-20261201a.project.json -- \
  local --cluster eval-20261201a --environment ai-sdlc-production --profile verification \
  --independent-review --publication --merge --github-auth gh-cli --codex-auth-file PATH
# 3. Seed the corpus issues into it (create prints this --repository value).
python3 tools/evaluation/seed.py --repository go=os-santiago/ai-sdlc-eval-go-20261201a
# 4. After the run, delete it (see the guard below).
python3 tools/evaluation/eval_repos.py delete --repository os-santiago/ai-sdlc-eval-go-20261201a --yes
```

`delete` runs only with `--yes`, for an `ai-sdlc-eval-<role>-<runid>` name
under `os-santiago` (or `--owner`). Before deleting, it reads the live
repository and refuses unless all of the following hold:
- GitHub reports exactly the requested `full_name`. A renamed repository's
  old name redirects, and this check catches that;
- the repository is not a fork;
- it carries the kit's description prefix and topic.

It then deletes by the checked repository's numeric id
(`DELETE repositories/<id>`), so a rename between the check and the delete
cannot point it at another repository, and reads the id back: anything but
HTTP 404 is reported as not confirmed deleted.

`create` refuses a repository that already exists, a work directory or
manifest that already exists, a baseline that is not an annotated tag on
the cloned commit, and a tag that names another commit than the corpus pins
(`baselines` in `corpus.json`; `--commit` for an unpinned tag), all before any
remote write. It needs a `gh` login that can create repositories in the
organization and push workflow files (`repo` and `workflow` scopes); `delete`
also needs `delete_repo`. The repository's own workflows come with the
baseline, so its first pull request produces the required check (`test` for
the samples, `build` for quarkus-super-heroes), provided Actions are enabled
for new repositories in the organization.

## Java

- **The copy is not a fork.** Files that are inert in a fork would start
  working in the copy. `create` therefore removes them in one commit on the
  copy's `main` (never on the baseline repository):
  - `.github/dependabot.yml`, which would start Dependabot version updates;
  - `.github/workflows/dependabot-automerge.yml`;
  - `.github/workflows/quarkus-snapshot.yaml`, which runs on a star with
    `secrets: inherit`.
- **No external review repair.** Do not pass `--external-review-repair` or
  `--external-review-actor`. `eval_repos.py install` refuses both for a Java
  manifest, and any abbreviation of them. An external reviewer's comments are not part of the reproducible
  baseline.
- **Fill the caches through Tekton, not from local backups.** A fresh
  repository has a fresh Maven cache claim, so a backup taken from another
  repository's cluster does not apply. For Java, `create` also writes
  `<name>.tekton-project.json`: the Tekton catalog bound to the per-run
  repository, because `tools/tekton_ci_run.py` refuses a `--repository` that
  differs from its catalog's. Fill the Tekton Maven cache with
  `maven-dependencies` from it, then seed the verification dependency cache
  from the Tekton cache:

  ```bash
  python3 tools/tekton_ci_run.py maven-dependencies --cluster eval-20261201a \
    --project /var/tmp/eval-20261201a/ai-sdlc-eval-java-20261201a.tekton-project.json \
    --module rest-villains --wait 1800
  ```

  With the local evaluation playbooks
  ([local evaluation automation](../../../../../docs/operations/local-evaluation-automation.md)),
  set `ai_sdlc_tekton_cache_fill: true`,
  `ai_sdlc_tekton_project: <name>.tekton-project.json`,
  `ai_sdlc_tekton_fill_modules: [rest-villains]`,
  `ai_sdlc_dependency_cache_seed_from_tekton: true`, and leave
  `ai_sdlc_tekton_cache_backup` and `ai_sdlc_dependency_cache_backup` empty.
- The `tekton` section uses `-DskipITs=true` so a generator tool call runs the
  unit tests within its window; the independent verification still runs the
  manifest's full `verification` command.
