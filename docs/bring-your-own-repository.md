# Bring your own repository

This guide takes a repository you own from nothing to an installed project
manifest whose verification runs the same tests as your required CI check.
The rule behind every step: **your CI is the source of truth**. A candidate
that passes verification and then fails CI wastes a generation, a review and
a pull request. That happened on quarkus-super-heroes#82: verification ran
the unit tests only, and CI also ran the integration tests
([details](operations/project-manifest-installation.md#run-the-tests-of-the-required-ci-check-integration-tests)).

## Prerequisites

- **A GitHub repository you administer, whose default branch is `main`.**
  The first installation creates a native merge rule (ruleset), which needs
  admin rights. ai-sdlc delivers only to `main` (`baseBranch`); rename
  another default branch first.
- **The GitHub CLI logged in** (`gh auth login`) as the account the
  installation acts as ([quickstart prerequisites](quickstart.md#prerequisites)),
  with the `repo` scope (`public_repo` is enough for a public repository).
  A fine-grained token reports no scopes, so the components that check
  scopes refuse it ([external review repair](operations/external-review-repair.md)).
- **A GitHub Actions check that runs your tests on every pull request.**
  Verification is configured to match it, and the merge rule requires it.
  A repository without one gets a placeholder check named `test`; add the job
  before you install.
- **A supported build**: Maven, Gradle, npm, Go or Python (pnpm and Yarn need
  a custom toolchain image). See [limitations](#limitations).

## 1. Generate the proposal

```bash
./install.sh init-manifest --repository OWNER/REPO [--path CHECKOUT] [--output REPO.project.json]
```

It only reads files (a local checkout, or a temporary shallow clone): no
build, script or test of the repository runs. It writes two files:

- `REPO.project.json`: a strict `ai-sdlc.project/v1` manifest, already checked
  by the installer's loader;
- `REPO.project.json.review.md`: the **review before use** notes, also
  printed on standard error.

`./install.sh quickstart --generate-manifest` runs the same generator and
stops for your review.

## 2. Review the notes and adjust

Read every note. They name what the generator could not decide. The usual
edits:

| Note | What to do |
|---|---|
| `merge.rulesetID is a placeholder` | Leave it: the first install prints the real ID and stops; set it and rerun. |
| `merge.required names the check(s) ...` | Compare with the checks a pull request shows. A matrix job reports one check per combination (`build (17)`, `Node.js 22`); the proposal requires every combination of the chosen job, so keep only those your branch rules require. Override with `--check`. |
| `WARNING: the check names of the CI job ... cannot be derived exactly` | The job's checks could not be named for sure: a computed or `include`/`exclude` matrix, an unquoted matrix value GitHub renders differently (`1.20` is reported as `1.2`), a name with an expression or with combinations that share one name, a reusable workflow (reported as `<caller> / <called job>`), or a name with control characters or over 128 bytes. The job id stands in as a placeholder: replace it with the exact names a pull request shows. |
| `... do not report on every pull request into main` | That workflow has a `paths` filter or a `branches` filter without `main`, so its check would block pull requests it never runs on; it is not required. When no other pull request job exists, the proposal still names it, with a note: choose or add a check that runs on every pull request. |
| `<job> (<workflow>) runs: ...` | The commands of the required job. Make `verification.command` run the same tests (next section). |
| `CI sets up java 17; the proposed image provides JDK 25` | Replace `verification.image` with an image pinned by digest that has the CI version, when the difference matters to the tests. |
| `WARNING: the checkout is on branch "master"` | Rename the default branch to `main`. |
| `... uses Testcontainers ...`, `... uses MongoDB ...` | The verifier has no container engine; see [Docker-dependent tests](#docker-dependent-tests). |
| `PostgreSQL sidecar ...` | Check the database name and that the schema is created at startup. Spring Boot gets a sidecar only when its default profile sets a PostgreSQL URL. |
| `No JUnit report is configured` | Configure a reporter that writes one file and set `verification.result.junitPath`. Without a report, decisions are weak and the reviewer judges them. |
| `Check publication.allow` | Narrow or widen the source directories a candidate may change; see [scope limits](#scope-limits). |

The full field reference is in
[installing a repository with a project manifest](operations/project-manifest-installation.md).

## 3. Make verification match CI

Open the workflow of the required check and compare it with
`verification.command` line by line:

1. **Same phase or script.** Maven: CI's `mvn verify` runs Failsafe
   integration tests too, so the proposal runs `verify` for each module and
   merges both report directories. npm: compare the script CI runs with the
   one in `verification.command`. In cross-env, CI's `npm run test:coverage`
   is `vitest run --coverage`, the same tests as `npm test`; in another
   project the two scripts can select different suites. Use the script the
   required job runs, and keep a coverage threshold in the command if the
   project sets one, because it can fail CI alone.
2. **No excluded tests.** Do not add `-Dtest=!*IT`, `-DskipITs`,
   `--ignore=` or similar unless CI excludes them too. Exclusions are
   reported to the generator and the reviewer, which then count only the
   tests that ran ([only executed tests count as coverage](operations/verification-repair.md#only-executed-tests-count-as-coverage)).
3. **The other steps of the job.** Lint, type check and build steps fail CI
   without failing a test. Run them as `verification.analysis` commands: they
   run offline on the base and on the candidate, and a command that passes on
   the base and fails on the candidate refuses it
   (`refused-candidate-analysis`). The commands run in order on one fresh
   copy of the tree, so the first one installs dependencies again. Give each
   check its own entry: in one `&&` chain, a step that already fails on the
   base hides every later step, so a new lint failure would go unnoticed.
   For an npm project (four entries, so at most 150 seconds each):

   ```json
   "analysis": {
     "commands": [
       ["sh", "-c", "mkdir -p /tmp/npm-cache && cp -R /deps/. /tmp/npm-cache/ && npm ci --offline --ignore-scripts --cache /tmp/npm-cache"],
       ["npm", "run", "build"],
       ["npm", "run", "typecheck"],
       ["npm", "run", "lint"]
     ],
     "timeoutSeconds": 150
   }
   ```

4. **Same toolchain version**, through `verification.image`.
5. **One JUnit report within the parser's bounds**: at most 512 test cases
   (`MaxTests`), 64 MiB, names up to 1 KiB. A larger suite needs a narrower
   command, for example per module in separate installations.

### Docker-dependent tests

Hosted CI runners have Docker; the verifier does not. Tests that start
containers (Testcontainers, Spring Boot Docker Compose, Quarkus Dev Services)
either fail offline or, when they are written to be disabled without Docker
(`@Testcontainers(disabledWithoutDocker = true)`, `assumeTrue` on Docker),
are skipped. Then verification runs fewer tests than CI, and a candidate that
breaks only those tests passes verification and fails CI. Look for skipped
tests in the first JUnit report. Where a test only needs a database on
`localhost`, declare it as a reviewed
[service](operations/project-manifest-installation.md#optional-backing-services-for-the-tests)
and configure the test to use it; accept the rest as a known gap.

## 4. Check it locally before installing

You can reproduce one verification run with podman before you install. Treat
the repository as untrusted code: run its build only in containers.

1. **Fill a dependency cache, online,** in `verification.image` (so the same
   platform's optional native packages are fetched):
   - Maven: run the `maven` step script of
     [`task-maven-dependencies.yaml`](../runtime/k8s/deploy/tekton-ci/ci/task-maven-dependencies.yaml)
     (the `script:` of the step named `maven`, saved as `fill.sh`) once per
     module, as the verifier's fill does. It runs with `set -u`, so set every
     variable it reads, and mount a copy of the tree, the empty cache and a
     writable home:

     ```bash
     podman run --rm --user 65532:65532 --read-only \
       -e HOME=/home/ci -e SOURCE=/w/source -e MODULE=. -e SERVICES=none \
       -e CACHE=/cache -e RESOLUTION=no-tests -e CACHE_LAYOUT=flat \
       -e MAVEN_MIRROR_URL= -e MAVEN_SETTINGS_FILE= -e MAVEN_CONFIG= -e MAVEN_OPTS=-Xmx1g \
       -v ./fill:/w:z -v ./cache:/cache:z -v ./home:/home/ci:z --tmpfs /tmp \
       -v ./fill.sh:/fill.sh:ro,z IMAGE /bin/bash /fill.sh
     ```

     `./fill/source` is a copy of the tree (the fill builds in it), owned
     by uid 65532 like `./cache` and `./home` (under rootless podman that
     uid is in your user namespace: run
     `podman unshare chown -R 65532:65532 fill cache home`, not a plain
     `chown`); `MODULE` is the module directory (`.` for the root) and
     `IMAGE` is `verification.image`;
   - npm: `npm ci --ignore-scripts --cache /cache` in a copy of the tree.
2. **Run the command offline** in a pod with `--network none`, the manifest's
   services as containers of the same pod, and the test container as uid
   1000 with `--read-only`, the manifest's `--cpus` and `--memory`, the tree
   at `/workspaces/repository` (working directory), a writable `/tmp`, the
   cache mounted read-only at `cachePath`, and only the runner's environment:
   `env -i PATH=/usr/local/go/bin:/usr/local/cargo/bin:/opt/java/openjdk/bin:/usr/local/bin:/usr/bin:/bin HOME=/tmp TMPDIR=/tmp LC_ALL=C.UTF-8 TZ=UTC CI=1`
   plus `verification.env`.
3. **Check the result**: exit code 0 on the default branch, the JUnit file at
   `junitPath`, and the skipped tests.
4. **Break something CI would catch** (a test assertion, a type error, a
   formatting violation) and check that the command, or an analysis command,
   now fails.

Remove the pod and its containers afterwards. On SELinux hosts, mount a
directory that several pods share (the cache) with `:z`; a private `:Z`
relabel by a second pod breaks the first one.

## 5. The dependency cache

Verification has no network. Dependencies come from a sealed, read-only
cache mounted at `verification.dependencies.cachePath` (`/deps`), keyed by
the dependency files (`keyGlobs`) of the base revision. See
[the dependency cache](operations/dependency-cache.md).

- **Maven**: with a repository manager, `--dependency-cache-auto` fills and
  seals the cache for each new key, and `dependency_cache_install.py refresh`
  does it on demand. Both need the modules in the reviewed Tekton catalog
  (`tekton.modules`).
- **npm**: not automated. Fill a cache claim on the base revision with
  `npm ci --ignore-scripts --cache <claim>` in `verification.image`, then seal
  it with `dependency_cache_install.py seal`; repeat after every merge that
  changes `package.json` or `package-lock.json`. If the lockfile has packages
  without `resolved` and `integrity`, npm writes the cache index while it
  installs and refuses a read-only cache (`ENOTCACHED`); the proposal then
  installs from a pod-local copy in `/tmp` (sized by
  `verification.ephemeralStorage`).
- **Gradle, Go, Python**: no cache support; the dependencies must be in the
  toolchain image (or vendored).

A change to a key file is a harness change and is refused, except Maven
[dependency version updates](operations/dependency-cache.md#dependency-version-updates).

## Scope limits

`publication` bounds every candidate:

- `allow` / `deny`: the paths a candidate may change. Repository automation
  (`.github/`) is always denied, and `harnessGlobs` (build, dependency and
  test configuration) may not change.
- `maxChangedFiles` (proposal: 8), `maxChangedBytes` (64 KiB, counting each
  changed file's whole new content) and `maxFileBytes` (32 KiB).

A candidate outside them is refused as `out-of-publication-scope` or
`delta-too-large` ([publication scope refusals](operations/verification-repair.md#publication-scope-refusals)).
Raise a limit only when your typical change needs it; otherwise **split big
issues**: one observable outcome per issue, each small enough to change a
handful of files with its tests. Write each with an `## Acceptance criteria`
list ([issue format](try-it.md#issue-format)). Large checkouts have their own
bounds ([large repositories](operations/large-repositories.md)).

## 6. Install and file the first issue

Install with `--project-manifest REPO.project.json`
([install](operations/project-manifest-installation.md#2-install), or
`./install.sh quickstart --project-manifest ...`), set the printed ruleset ID
and rerun, then file and label an issue ([your first issue](quickstart.md#your-first-issue)).

**The issue must have a `## Acceptance criteria` heading with a bullet list
under it**, or one of the other accepted forms listed in the
[issue format](try-it.md#issue-format). A heading such as `## Expected`,
`## Requirements` or a bare `## Acceptance` leaves the issue
`needs-clarification`, and it never starts. For example:

```markdown
Add an is_odd helper to the numbers module so callers stop reimplementing
the modulo check, with tests next to the existing ones.

## Acceptance criteria

- `is_odd(n: int) -> bool` returns True for odd n and False otherwise.
```

Label it `ai-sdlc:shadow` as the account the installation authorized. With
[admission feedback](operations/admission-feedback.md) (on by default with
`./install.sh openshift up` and quickstart's `delivery` profile), an issue
that admission blocks gets one comment naming the fix.
Measure the first verification on the cluster: a Kata VM over network storage
is slower than a local podman run.

## Measured examples

Proposals generated on 2026-12-15 from the default branches, replayed with
podman as in [step 4](#4-check-it-locally-before-installing) (runc, not Kata,
16-core host):

| Repository | Proposal | On the default branch | CI-failing change | Notes |
|---|---|---|---|---|
| [spring-projects/spring-petclinic](https://github.com/spring-projects/spring-petclinic) (`3be767b`), Maven, Spring Boot | `mvn verify`, required check `build (17)` | exit 0 in 22 s, 84 cases (80 pass, 4 skipped), 0.9 GB peak | broken validation: exit 1, 3 failing tests; formatting violation: exit 1 (`spring-javaformat:validate`, as CI) | Cache fill 124 s, 255 MB. The 4 skipped tests (`MySqlIntegrationTests`, `PostgresIntegrationTests`) need Docker and run in CI: a known gap. |
| [kentcdodds/cross-env](https://github.com/kentcdodds/cross-env) (`9951937`), npm, TypeScript, Vitest | `npm test` with Vitest's junit reporter, 3 matrix checks `🔨 Build and Validate (lts/-1)`, `(lts/*)`, `(latest)` | exit 0 in 9 s per repetition (17 s for `repeat: 2`), 63 cases, 0.5 GB peak | broken behaviour: exit 1, 1 failing test; type error only: tests pass, the analysis command above fails, as CI's build and type check do | Cache fill 12 s, 47 MB; the lockfile lacks `integrity` for 192 packages, so the install uses a pod-local cache copy. |

Before the generator fixes made with this guide, the petclinic proposal
declared a PostgreSQL sidecar that pointed the default H2 profile at
PostgreSQL (18 errors on `main`) and required `deploy-and-test-cluster`, a
path-filtered check that most pull requests never report. The cross-env
proposal required `🌐 E2E Tests`, a name CI never reports (the matrix job
reports `🌐 E2E Tests (ubuntu-latest, lts/*)` and a Windows variant), had no
JUnit report, and its install failed offline (`ENOTCACHED`).

## Limitations

- Only `main` as the base branch, and only GitHub with GitHub Actions checks
  detected (other CI systems: pass `--check`).
- No container engine during verification: Docker-dependent tests are
  skipped or fail (see above).
- The dependency cache is automated for Maven only; npm is filled by hand;
  Gradle, Go and Python dependencies must be in the image. pnpm and Yarn need
  a custom image.
- JUnit is proposed for Maven, Gradle and Vitest. Jest (jest-junit), Mocha,
  `node --test`, Go and unittest need a reporter you configure.
- The workflow scan reads plain job definitions with an indentation scan.
  Reusable workflows (job-level `uses:`, whose checks GitHub reports as
  `<caller> / <called job>`), computed matrices, `include`/`exclude`,
  matrix values GitHub renders differently and expressions in job names are
  flagged with the job id as a placeholder, not expanded. The test job is
  recognized by its `run:` steps; a job that tests only through an action
  (`uses:` steps) is chosen by its name.
- At most 512 test cases per report, a 600-second command timeout, a 1 GiB
  workspace for the tree and build output, and the publication limits above.
