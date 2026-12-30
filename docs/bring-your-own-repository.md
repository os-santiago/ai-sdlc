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
  The publication credential also needs GitHub Actions read and write, which
  the `repo` scope includes, to re-run a required check that failed on
  infrastructure ([infrastructure retry](operations/merge-controller.md#infrastructure-retry)),
  or a check that is not required ([a check that is not required failed](operations/merge-controller.md#a-check-that-is-not-required-failed)).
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
build, script or test of the repository runs. It writes three files:

- `REPO.project.json`: a strict `ai-sdlc.project/v1` manifest, already checked
  by the installer's loader;
- `REPO.project.json.review.md`: the **review before use** notes, also
  printed on standard error;
- `REPO.project.json.issue-form.yml`: a proposed GitHub
  [issue form](#issue-form) for the repository (`--no-issue-form` skips it).

`./install.sh quickstart --generate-manifest` runs the same generator and
stops for your review; its stop message names the issue form too.

### Issue form

Issues that reach Delivered name one module, state criteria a test can check
and do not contradict themselves; admission now checks exactly that
([readiness](../spec/definition-of-ready.md#readiness-rd1-rd4)). The proposed
issue form asks for it, so people filing issues in your repository start from
the right shape. Its fields:

| Field | Required | Why |
|---|---|---|
| Module or component | yes | Where the change lives (detected modules are the placeholder) |
| Current behaviour | no | What happens today, with the input and what is observed |
| Expected behaviour | yes | What should happen instead |
| Acceptance criteria | yes | One observable criterion per line, each starting with `- `: status code, field, file, message, command output, endpoint, UI element or test name; 1 to 8 |
| Example inputs and outputs | no | Concrete values and the result each must give |
| Out of scope | no | What the change must not touch |

GitHub renders each field as a `### <label>` section, so an issue filed with
the form has the `### Acceptance criteria` list admission reads and a
`### Module or component` answer the module rule accepts.

`init-manifest` never writes to the repository. Review the file, then commit
it yourself (the command prints these lines with your paths):

```bash
mkdir -p .github/ISSUE_TEMPLATE
cp REPO.project.json.issue-form.yml .github/ISSUE_TEMPLATE/ai-sdlc.yml
git add .github/ISSUE_TEMPLATE/ai-sdlc.yml && git commit -m "Add the ai-sdlc issue form"
```

The form applies **no label** on purpose: filing an issue starts nothing,
and the trigger label must still come from a maintainer the installation
authorizes. Issues written by hand work as before; the form is a guide, not a
requirement. ai-sdlc itself never edits `.github/**` in your repository
(publication always denies it), so this file only changes when you commit it.

## 2. Review the notes and adjust

Read every note. They name what the generator could not decide. The usual
edits:

| Note | What to do |
|---|---|
| `merge.rulesetID is a placeholder` | Leave it: the first install prints the real ID and stops; set it and rerun. |
| `merge.required names the check(s) ...` | Compare with the checks a pull request shows. A matrix job reports one check per combination (`build (17)`, `Node.js 22`); the proposal requires every combination of the chosen job, so keep only those your branch rules require. Override with `--check`. |
| `Cannot determine the checks` | Write each job under `jobs:` as an ID such as `build_linux` (plain or quoted) with its fields indented on following lines. Flow mappings such as `build: {name: Unit}`, anchors, aliases or tags on jobs or on the `jobs` key, explicit `?` keys and duplicate IDs stop generation for the whole workflow. Generation also stops before writing files if the scanner cannot expand a matrix, finds inconsistent list indentation in a matrix axis, or encounters a multiline job name or quoted or spaced `name`, `strategy` or `matrix` keys. Compare the suggested contexts, workflow files and runners with an actual pull request. Rerun with the exact name, for example `--check tests` or `--check 'build (17)'`. |
| `WARNING: OS parity gap` | If the runner is Windows, macOS or unknown, keep native CI required for merge. An explicit check may have no matching job in the scan. For kind, pin a compatible Linux image in `verification.image` and set `verification.command` to run portable tests offline. Verify the baseline on the base branch. Native tests still run in CI. |
| `WARNING: the check names of the CI job ... cannot be derived exactly` | The job's checks could not be named for sure: a non-matrix name with an expression, a reusable workflow (reported as `<caller> / <called job>`), or a name with control characters or over 128 bytes. The job id stands in as a placeholder: replace it with the exact names a pull request shows. |
| `... do not report on every pull request into main` | That workflow has a `paths` filter or a `branches` filter without `main`, so its check would block pull requests it never runs on; it is not required. When no other pull request job exists, the proposal still names it, with a note: choose or add a check that runs on every pull request. |
| `<job> (<workflow>) runs: ...` | The commands of the required job. Make `verification.command` run the same tests (next section). |
| `CI sets up java 17; the proposed image provides JDK 25` | Replace `verification.image` with an image pinned by digest that has the CI version, when the difference matters to the tests. |
| `WARNING: the checkout is on branch "master"` | Rename the default branch to `main`. |
| `WARNING: <module> excludes the integration tests ...`, `WARNING: <module> runs with -DskipITs ...`, `WARNING: <module> needs Docker ...` | Tests that start containers were found; the proposal changed the command for that module, or made it fail until you edit it. See [Docker-dependent tests](#docker-dependent-tests). |
| `... skip themselves without Docker ...`, `... depends on org.testcontainers...`, `... uses MongoDB ...` | The verifier has no container engine; see [Docker-dependent tests](#docker-dependent-tests). |
| `... at least N test cases ...` | The case count is near or over the report bound; see [step 3](#3-make-verification-match-ci), item 5. |
| `PostgreSQL sidecar ...` | Check the database name and that the schema is created at startup. Spring Boot gets a sidecar only when its default profile sets a PostgreSQL URL. |
| `No JUnit report is configured` | Configure a reporter that writes one file and set `verification.result.junitPath`. Without a report, decisions are weak and the reviewer judges them. |
| `Verification repair is disabled: verification.result.junitPath is not set ...` | Without `junitPath`, verification repair does not run at all, not only that decisions are weak: a candidate whose test fails ends the flow as `no-test-report` after a full generation, even when the failure names one test. Have the command write one JUnit report (for pytest, `--junitxml=ai-sdlc-junit.xml`) and set `verification.result.junitPath`. The installer (`plan`, `local`) and `install.sh doctor --project-manifest` name it too. |
| `WARNING: the repository uses pytest, which is not in the pinned Python image` | Replace `verification.image` with an image pinned by digest that has pytest and the test dependencies. The proposed command already writes `ai-sdlc-junit.xml`, named by `junitPath`. |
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

   A formatting gate (Spotless `spotless:check`, Prettier `--check`, or
   for Go `["sh", "-c", "files=$(gofmt -l .) && test -z \"$files\""]`,
   which keeps gofmt's own failure; a check must exit non-zero on a
   difference) belongs in the command too, but declare the matching
   formatter as `verification.format`, so a candidate that is only
   misformatted is formatted before verification instead of spending a
   repair (see [the format step](operations/project-manifest-installation.md#the-format-step)).
   For Maven with the dependency cache:

   ```json
   "format": {
     "command": ["mvn", "-B", "-o", "-Dmaven.repo.local=/tmp/m2", "-Dmaven.repo.local.tail=/deps", "spotless:apply"],
     "timeoutSeconds": 180
   }
   ```

4. **Same toolchain version**, through `verification.image`.
5. **One JUnit report within the parser's bounds**: at most 8192 test cases
   (`MaxTests`, duplicates counted; 512 before issue #1868), 64 MiB, names up
   to 1 KiB. The runner refuses a larger report (`report-too-many-tests`), so
   no verification can decide; a larger suite needs a narrower command, for
   example per module in separate installations. For Maven, the proposal
   counts the verified modules' test annotations (`@Test`,
   `@ParameterizedTest`, `@RepeatedTest`, `@TestFactory`, `@TestTemplate`,
   plus the tests a class inherits from a test class of its module, without
   the integration tests its Docker handling skips or excludes) and
   notes a count above 6144; above 8192 the note is a `WARNING`. For a pytest
   proposal, it notes a static count of `def test` functions in `test_*.py`
   and `*_test.py` files (pytest's default discovery) whenever it finds any,
   with a `WARNING` above 8192; compare it with `pytest --collect-only -q`.
   That count is an estimate, not a bound: a parametrized test reports one
   case per parameter set (context-peer counts about 620 statically and
   reports about 880), and files over 256 KiB or more than four directories
   deep are not fully counted. The Maven count is
   a lower bound, because a parameterized or dynamic test reports one case
   per invocation: for quarkus-super-heroes it gives 303 for rest-villains
   and rest-heroes, which report 319 cases, and 518 for all eight of the
   repository's test-bearing modules, which the former 512-case bound
   flagged and the 8192-case bound admits. Count the cases of the first
   local run (step 4).

### Docker-dependent tests

Hosted CI runners have Docker; the verifier does not (Kata or gVisor, network
`none`). A test that starts a container fails offline, and with it every
verification run. For each Maven module, `init-manifest` reads the module's
POM (and the root POM it inherits from) and its test sources (up to 2,000
files per module, 16 MiB in all, 256 KiB per file and 16 directory levels; a
bigger tree gets a `WARNING` that the scan was incomplete), and handles what it finds:

| Found | Proposal | Note |
|---|---|---|
| An integration test (Failsafe's names: `IT*`, `*IT`, `*ITCase`, and not also a Surefire name) that starts its own container (`org.testcontainers`, `@Testcontainers`, `GenericContainer`, `DockerComposeContainer`, `DockerClientFactory`), that no other test names, and whose name is unique in the module (at most 8 such tests, and only while the command stays within its 1,024-byte argument), when the POM configures no Failsafe `includes`, `excludes` or `test` (in the main build or any profile) | The module runs `verify -Dit.test=IT*,*IT,*ITCase,!<Name>... -Dfailsafe.failIfNoSpecifiedTests=false`: every other integration test still runs | `WARNING: <module> excludes the integration tests ...` |
| More such tests, container test code that only integration tests use (an abstract base class, a Quarkus test resource), an exclusion list too long for the command, an integration test in a module whose POM configures Failsafe's selection in its build or any profile (`-Dit.test` would replace it), or a Failsafe configuration that names Docker or Testcontainers | The module runs `verify -DskipITs`: none of its integration tests runs | `WARNING: <module> runs with -DskipITs ...` |
| A concrete class Surefire runs (default names `Test*`, `*Test`, `*Tests`, `*TestCase`, even when an integration test extends it or the name also matches Failsafe's, as `ITEMRepositoryTest`; any concrete class when the POM configures Surefire's `includes` or `test`; `excludes` keep its default names), test code such a class or a class outside both defaults uses, that starts a container, a Docker build plugin (`docker-maven-plugin`, `dockerfile-maven-plugin`, `docker-compose-maven-plugin`) with an execution that has a goal and no phase after `verify`, or a Quarkus container-image extension with `quarkus.container-image.build=true` (the image is built in the package phase, before Failsafe, and needs an engine; `-Dquarkus.container-image.build=false` builds the jar instead, which `@QuarkusIntegrationTest` then tests) | A placeholder: the command does not build the module; it prints `AI-SDLC-REVIEW-DOCKER: <module> needs Docker; edit verification.command` and fails, so every run fails until you edit it | `WARNING: <module> needs Docker ...`, naming what was found |
| A container test that skips itself without Docker: `@Testcontainers(disabledWithoutDocker = true)`, `@EnabledIfDockerAvailable` or `@DisabledIfDockerUnavailable` on any class (subclasses inherit it, so a gated abstract base gates its tests), or an `isDockerAvailable()` call in a test class (in a helper, the call does not gate the tests that use it) | No change: verification skips it, CI runs it | `... skip themselves without Docker ...` |
| A Testcontainers dependency and no test that starts a container | No change | `WARNING: <module> depends on ...`: check with a local run |

Every change is named in the notes: none is silent. Two details matter if
you edit these switches by hand:

- An `-Dit.test` with exclusions only (`-Dit.test=!SlowIT`) makes Failsafe
  run **every** test class, the unit tests included, in the
  integration-test phase. Measured on quarkus-super-heroes rest-villains:
  `-Dit.test=!UIResourceIT` ran the unit test classes in Failsafe too, while
  `-Dit.test=IT*,*IT,*ITCase,!UIResourceIT` ran the 22 remaining
  integration test cases (25 without the exclusion). State the includes.
- The proposal sets per-module switches through a shell variable, so the
  generator and the reviewer are not told about these exclusions the way
  they are told about a literal `-Dtest=!...` argument
  ([only executed tests count as coverage](operations/verification-repair.md#only-executed-tests-count-as-coverage)).
  The JUnit report still shows what ran.

Then pick the narrowest fix the review allows: where a test only needs a
database on `localhost`, declare it as a reviewed
[service](operations/project-manifest-installation.md#optional-backing-services-for-the-tests)
and configure the test to use it; otherwise exclude only the tests that need
Docker, and accept them as a known gap. A candidate that breaks only an
excluded test passes verification and then fails CI. The scan reads files
only; it does not resolve a test library that starts containers itself, so
run the command locally (step 4) before installing.

The scan matches text and names, so it errs towards changing the command
(fail-closed), never towards a silent pass: a marker in a comment or a
string counts as a container, a class name in a comment counts as a use, and
a class is named after its file (a Kotlin file whose class has another name,
or with several classes, is read as one class with the file's name). The
review notes name what was found; undo a change the notes show is wrong.
Each file is tokenized once, so the scan stays linear: about 1.3 s for 2,000
files and 16 MiB.

### Avoid anonymous Docker Hub pulls in required CI

Docker Hub limits anonymous image pulls per IP address, and GitHub-hosted
runners share their IP addresses. A required check whose tests pull images
anonymously (Testcontainers' Ryuk, Quarkus Dev Services, a database image)
can then fail with `429 Too Many Requests` or `toomanyrequests` before any of
the candidate's code runs. The merge controller recognizes such a failure,
re-runs the failed jobs once; a re-run that fails again is refused as
`required-check-failed`, like any failing check
([infrastructure retry](operations/merge-controller.md#infrastructure-retry)).
A finished, reviewed delivery is still lost when the re-run hits the limit
too, so configure the required workflow not to pull from Docker Hub
anonymously. Use one of these options:

- **A public mirror.** Point Testcontainers and the framework's container
  services at a registry mirror. os-santiago/quarkus-super-heroes#99 sets two
  variables on the required job and uses Google's public Docker Hub mirror:

  ```yaml
  jobs:
    build:
      runs-on: ubuntu-latest
      env:
        # Prefixes Docker Hub images without an explicit registry
        # (testcontainers/ryuk, for example) with the mirror.
        TESTCONTAINERS_HUB_IMAGE_NAME_PREFIX: mirror.gcr.io/
        # Quarkus' default PostgreSQL Dev Services image names docker.io
        # explicitly, so the prefix does not rewrite it: point it at the
        # same image on the mirror.
        QUARKUS_DATASOURCE_DEVSERVICES_IMAGE_NAME: mirror.gcr.io/library/postgres:18
  ```

  Each Dev Services image that names `docker.io` explicitly needs its own
  variable (for example `QUARKUS_KAFKA_DEVSERVICES_IMAGE_NAME`). A mirror
  caches only what it has been asked for, so run the workflow once and check
  that every image resolves.
- **Authenticated pulls.** Log in before the tests, for example with
  `docker/login-action` and a read-only Docker Hub access token stored as a
  repository secret. An authenticated account has its own limit, which does
  not depend on the runner's IP.
- **Your own registry or pull-through cache.** Use the same prefix variable
  with your registry's host.

To find the pulls, search the required workflow's last log for `Pulling docker
image`, `Pulling from` or `docker.io/`. `init-manifest`'s review notes warn
when a verified module's tests pull container images (Testcontainers, or a
framework's container services such as Quarkus Dev Services) and the required
check's job names no image-name override that covers them and runs no
registry login step. A `*_DEVSERVICES_IMAGE_NAME` variable counts only for
its own service (the datasource, Kafka or MongoDB), and for a job that calls a
local reusable workflow the called jobs that run the tests are checked, each
with its own environment. The warning is advice only: onboarding still proposes the manifest,
and the merge controller's infrastructure retry still applies.

The scan reads the workflow as the runner receives it, with the standard
library only. It decodes YAML scalars first (plain, quoted, literal `|` and
folded `>`, with their escapes, comments and line folding), then reads each
`run:` value as shell words. A login counts by an allowlist that fails
closed: a `docker/login-action` step, or a `docker login` command (after
`sudo` or `env` with known options) that is a simple top-level command,
in a step's own `run:` value (bash or sh only, also through `defaults.run.shell`
of the job or the workflow; not in a step with `if:` or `continue-on-error:`), before any `&&`, `||`,
`&`, group, reserved word or substitution, where every earlier command is
an external program (not a dynamic name such as `$cmd`; redirections are
read first, so `>/dev/null exit 0` is `exit`) or one of the builtins `cd`, `echo`, `printf` (not
`-v`), `export`, `:`, `true`, `test`, `[`, `pwd`, `umask` or `set` with
only `-e`, `-u`, `-x`, `-o pipefail` or `--` (any other builtin, such as
`command exit`, `builtin`, `trap` or `unset`, ends the credit), or in the
script's last list when it joins such commands by `&&` only (a failed item
there fails the step). Anything else does not
count, even where Bash would log in: text after a shell comment or inside an
argument (`echo "docker login"`), `if docker login`, `{ docker login; }`,
`! docker login`, `bash -c "docker login"`, `timeout 5 docker login`, a login
inside `$( )`, or after `true || set -n`. A malformed script counts nothing. It decodes a strict subset
of YAML. A node it cannot decode with certainty, such as a flow mapping
(`{run: ...}`), an alias, a custom tag, an explicit block indentation
indicator or an unclosed quote, proves nothing, so the warning stays (fail
closed). Write the login as an ordinary `run:` or `uses:` step if such a
warning is wrong.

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
   `junitPath`, the skipped tests, and the [memory](#memory) the run used.
4. **Break something CI would catch** (a test assertion, a type error, a
   formatting violation) and check that the command, or an analysis command,
   now fails.

Remove the pod and its containers afterwards. On SELinux hosts, mount a
directory that several pods share (the cache) with `:z`; a private `:Z`
relabel by a second pod breaks the first one.

### Memory

`verification.memory` (proposal: `3Gi` for Maven and Gradle, `1Gi` for npm,
`512Mi` for Go and Python) is the tests container's limit, set per project
in the manifest. A run that the out-of-memory killer stops is decided as
`verification-out-of-memory`, an infrastructure stop that spends no repair
([verification-repair](operations/verification-repair.md)). Size it from a
local run, and read the right counter: the cgroup's `memory.peak` counts the
page cache, which the kernel fills up to the limit and reclaims under
pressure, so a long build reports a peak near the limit even with room to
spare. The memory that cannot be reclaimed is the `anon` line of the
container's `/sys/fs/cgroup/memory.stat`; sample it during the run, for
example every second from a background loop in the test container.

Measured on quarkus-super-heroes (UI-tests example, `mvn verify` on two
modules with browser UI tests and `@QuarkusIntegrationTest`, 2 CPUs and a
3 GiB limit, podman with runc): `memory.peak` reached the full 3 GiB, the
`memory.events` `max` counter was 1 and `oom_kill` 0, while the anonymous
memory peaked at 2.09 GB (65% of the limit) and the page cache at 1.08 GB.
The plain rest-villains module (`verify` with integration tests, Maven image)
peaked at 1.31 GB anonymous. The default therefore stays at 3 GiB. Raise
`verification.memory` when the sampled anonymous peak exceeds about 80% of
the limit, or after a `verification-out-of-memory` stop. Each GiB costs three
GiB of the verification namespace's quota, because three runs (baseline,
cross and candidate) may run at once, and the installer sizes that quota
from the manifest.

The JVMs size themselves from the limit: each takes at most 25% of it as heap
by default (`MaxRAMPercentage`), and a Maven `verify` with integration tests
runs up to three at once (Maven, the forked test JVM and the packaged
application of `@QuarkusIntegrationTest`), plus a browser for UI tests. No
JVM option is needed at 3 GiB. If you set one, prefer
`JAVA_TOOL_OPTIONS=-XX:MaxRAMPercentage=...` in `verification.env`, which
every JVM reads; `MAVEN_OPTS` sizes only Maven's own JVM, and setting it
also stops the generator from being told about the command's test
exclusions (the derivation drops them when a runner's option variable is
set).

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
- `outOfScopeModules` (optional): the repository's other modules, which
  publication never takes. The proposal lists every module the checkout
  declares (Maven and Gradle modules, directories with their own build file)
  that no `allow` glob reaches, for example `ui-super-heroes` when only the
  REST services are verified. Admission refuses an issue whose module
  declaration names only these modules (`scope-out-of-bounds`, see
  [scope fit](operations/admission-feedback.md#scope-fit-1338)) instead of
  letting the generator change another module. The list grants and denies no
  path. To deliver to one of these modules, add its source globs to `allow`
  (and its tests to `verification`) and remove it from the list.

A candidate outside them is refused as `out-of-publication-scope` or
`delta-too-large` ([publication scope refusals](operations/verification-repair.md#publication-scope-refusals)).
An issue that declares one module (a `type(module):` title, a `Module:` line
or the issue form's module field) must be changed in that module: a
candidate that changes only other modules is refused as `module-mismatch`
([module mismatch refusals](operations/verification-repair.md#module-mismatch-refusals)).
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
[issue format](try-it.md#issue-format); the [issue form](#issue-form)
produces it. At least one criterion must name something a test can check,
and no two may contradict each other. A heading such as `## Expected`,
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
  excluded, skipped or fail, and `init-manifest` names each case (see
  [Docker-dependent tests](#docker-dependent-tests)); its scan reads Maven
  POMs and test sources only (Gradle gets a generic note).
- The dependency cache is automated for Maven only; npm is filled by hand;
  Gradle, Go and Python dependencies must be in the image. pnpm and Yarn need
  a custom image.
- JUnit is proposed for Maven, Gradle, Vitest and pytest. Jest (jest-junit),
  Mocha, `node --test`, Go and unittest need a reporter you configure; until
  then verification repair does not run for them (`no-test-report`).
- The workflow scan reads plain job definitions with an indentation scan.
  Reusable workflows (job-level `uses:`, whose checks GitHub reports as
  `<caller> / <called job>`), computed matrices, `include`/`exclude`,
  matrix values GitHub renders differently and expressions in job names are
  flagged. An unresolved matrix requires an explicit `--check`. The test job is
  recognized by its `run:` steps; a job that tests only through an action
  (`uses:` steps) is chosen by its name.
- At most 8192 test cases per report, a 600-second command timeout, a 1 GiB
  workspace for the tree and build output, and the publication limits above.
- Production delivery (`--delivery`) builds Quarkus JVM fast-jars only, on
  the reviewed JDK 25 runtime base, and the production role provisions no
  database other than PostgreSQL. A single-module repository with `pom.xml`
  at the root delivers through `delivery.modules[].path: "."`; its `%prod`
  profile must start without other external services
  ([production-delivery.md](operations/production-delivery.md#another-repository)).
