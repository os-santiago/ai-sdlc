# Installing a repository with a project manifest

A repository that is not a built-in reference (Homedir, Saferus) is adopted
through a reviewed project manifest (`ai-sdlc.project/v1`). The manifest is
installation configuration: it is never read from the target repository, an
issue or model output. See the [design](../architecture/generic-inner-loop.md)
for the rules it drives.

## 1. Write the manifest

To start from a proposal instead of a blank file, let the installer inspect
the repository (a local checkout, or a temporary shallow clone without
`--path`). It only reads files; nothing in the repository runs:

```bash
./install.sh init-manifest --repository OWNER/REPO [--path CHECKOUT] [--output REPO.project.json]
```

It detects the build tool (Maven, Gradle, npm/pnpm/yarn, Python, Go), the
modules with tests (`--module` to choose), an offline test command with a
merged JUnit report where the build writes one (Maven and Gradle reports,
Vitest's built-in junit reporter for an npm `test` script that is Vitest, and
pytest's `--junitxml=ai-sdlc-junit.xml` for a repository that uses pytest),
conservative test and harness globs, PostgreSQL sidecars for Quarkus
datasources and for Spring datasources set in the default profile (throwaway
credentials), and the CI job to require (`--check` to choose). The required
job is the pull request job whose steps run the ecosystem's tests; a matrix
job contributes one check per combination (`build (17)`, or its name with
`${{ matrix.* }}` expanded), and a workflow whose `pull_request` trigger has a
`paths` filter, or a `branches` filter without `main`, is not required unless
no other pull request job exists (then a note asks you to choose or add a
check that runs on every pull request). Use block mappings with
unquoted keys for static matrices. Axis values may be simple inline or block
lists. Use simple keys such as `name: Unit`. Explicit mapping keys (`? key`)
in a job or strategy and flow mappings on the next line under `strategy:`
or `matrix:` require an explicit `--check`. Quoted keys and computed values
can also prevent exact detection. If the runner OS is unknown, confirm OS parity manually.
If the selected matrix cannot be expanded exactly (including computed values,
include/exclude or colliding names), generation stops before writing files.
Run `./install.sh init-manifest --repository OWNER/REPO --check 'build (17)'`
with the exact context from a pull request. After review, pass the manifest
to quickstart with `--project-manifest FILE`. Quickstart's own `--check`
only checks prerequisites. For unresolved non-matrix jobs, the job id
stands in and a warning asks for the real names. The notes list the commands that job runs and
its toolchain version, to compare with `verification.command` and the image,
and warn when the checkout's branch is not `main`. Maven tests that need
Docker, which the verifier lacks, are excluded by name, skipped with
`-DskipITs` or replaced by a failing placeholder, each with a `WARNING`; a
static test count near or over the 8192-case report bound is noted too (for
a pytest proposal, a static count of `def test` functions is noted whenever it
finds any, with its limits: parametrized tests report more cases, and large or
deeply nested files are not fully counted). A proposal without a JUnit report
says so by name: verification repair is disabled and a candidate whose test
fails ends the flow as `no-test-report`. The
[bring your own repository](../bring-your-own-repository.md) guide walks
through the review and making verification match CI. The proposal
keeps every default (no network, required exit code, strict checks, resolved
threads, zero human approvals). Because the manifest format refuses unknown
fields, the **review before use** notes go to `REPO.project.json.review.md`
and to standard error: they name the placeholder `merge.rulesetID`, the
dependency cache to fill, and anything the tests need that the proposal could
not provide.

Start from [`examples/ai-sdlc-sample.project.json`](../../examples/ai-sdlc-sample.project.json)
(Go) or [`examples/ai-sdlc-sample-python.project.json`](../../examples/ai-sdlc-sample-python.project.json)
(Python, for [ai-sdlc-sample-python](https://github.com/os-santiago/ai-sdlc-sample-python)):

| Section | What to set |
|---|---|
| `verification.image` | The toolchain image pinned by digest. Tests run offline, so dependencies must be vendored, in the image, or in a sealed dependency cache (`verification.dependencies`). Browsers for UI tests must be in the image; see [browser UI tests](#optional-browser-ui-tests-playwright) |
| `verification.command` | The test command as an argument list, run from the repository root. Tests it effectively excludes (a Maven `-Dtest=!PATTERN` entry in a run that does not reach Failsafe, pytest `--ignore=` or `--ignore-glob=`, also inside a `sh -c` script; `PYTEST_ADDOPTS`, `MAVEN_ARGS` or `MAVEN_OPTS` in `verification.env` drop them) are stated to the generator and the independent review, which count only executed tests as acceptance coverage; see [only executed tests count as coverage](verification-repair.md#only-executed-tests-count-as-coverage) |
| `verification.result` | `exitCode: true`, plus an optional JUnit `junitPath` for per-test evidence. Without a report the decision is *weak* and the reviewer must judge it, and [verification repair](verification-repair.md) does not run at all: a candidate whose test fails ends the flow as `no-test-report`. `install.sh plan`/`local` and `install.sh doctor --project-manifest` (check `verification-repair`) name a manifest without `junitPath`. For pytest, add `--junitxml=ai-sdlc-junit.xml` to the command and set `"junitPath": "ai-sdlc-junit.xml"` (see [`examples/context-peer.project.json`](../../examples/context-peer.project.json)) |
| `verification.testGlobs` | The files that count as tests |
| `verification.harnessGlobs` | Files a candidate may not change (build, dependency and test configuration, and the configuration of any `verification.analysis` tool, such as `.golangci.yml`, so a candidate cannot switch off its own analysis) |
| `verification.env` | Optional reviewed toolchain variables, for example `GOTOOLCHAIN=local` |
| `verification.dependencies` | Optional read-only dependency cache: `cachePath` (absolute; not under `/workspaces`, `/tmp`, `/runner`, `/etc`, `/proc`, `/sys`, `/dev`, `/run`, `/var/run`, `/var/tmp` or a system binary or library directory) and 1–32 `keyGlobs` naming the dependency-defining files (for Maven `**/pom.xml`, `.mvn/**`, `mvnw`), and an optional `overlayPath` for a candidate's sealed dependency overlay. Key files are harness files, except that a `pom.xml` change limited to dependency version updates is accepted (it must also be within `publication.allow`, for example `rest-villains/pom.xml`, or publication refuses it first); see [dependency version updates](dependency-cache.md#dependency-version-updates). With it, a command that runs Maven with a reactor selection (`-pl`/`--projects`) is refused, and so is a command whose program the check cannot read (a shell expansion such as `$MVN`, a command substitution, `env -S`, `xargs`): the cache is filled per module, so run `mvn -f <module>/pom.xml` per module. Omitted when absent, so existing digests do not change. See [the dependency cache](dependency-cache.md) and [`examples/quarkus-super-heroes-rest-villains.project.json`](../../examples/quarkus-super-heroes-rest-villains.project.json) |
| `verification.services` | Optional backing services (databases, brokers) that the tests reach on `localhost`, in place of Quarkus Dev Services or Testcontainers. See [backing services](#optional-backing-services-for-the-tests) |
| `verification.analysis` | Optional static analysis: up to 4 argv `commands` and one `timeoutSeconds` (10–300, at most 600 in total), for example `{"commands": [["go", "vet", "./..."]], "timeoutSeconds": 120}`. They run offline in `verification.image`, on the baseline and on the candidate. A command that passes on the baseline and fails on the candidate refuses it (`refused-candidate-analysis`). See the [candidate baseline](../architecture/candidate-quality-baseline.md#static-analysis) |
| `verification.format` | Optional deterministic formatter: an argv `command`, one `timeoutSeconds` (10–300) and optional `paths` (up to 16 globs, each within a `publication.allow` pattern), for example `{"command": ["mvn", "-B", "-o", "-Dmaven.repo.local=/tmp/m2", "-Dmaven.repo.local.tail=/deps", "spotless:apply"], "timeoutSeconds": 180}`. After generation and before capture, the execution controller runs it on the exported candidate in one offline pod in `ai-sdlc-verifiers`: `verification.image`, `workingDir` and `env`, the sealed dependency cache (and an empty `overlayPath`), the verification CPU, memory and storage bounds, no network and the sandbox RuntimeClass. Its output is kept only when every file it changed is one the candidate already changed, matches `paths`, no harness glob and the publication rules, a second run changes nothing, and the formatted candidate fits the publication limits; otherwise the candidate is captured unformatted with the reason. See [the format step](#the-format-step). Omitted when absent, so existing digests do not change |
| `publication` | The paths a candidate may change, and the file and size limits |
| `publication.commitIdentity` | Optional `name` and `email` of the author, committer and `Signed-off-by` of every published commit. Defaults to `ai-sdlc[bot] <noreply@ai-sdlc.invalid>`; omitted when absent, so existing digests do not change. Images older than this field refuse a manifest that sets it, so reinstall the manifest without it before rolling back (see [rollback](publication-writer.md#rollback)). See [commit identity](publication-writer.md#commit-identity) |
| `publication.outOfScopeModules` | Optional list (at most 64) of the repository's other module directories, which publication never takes, for example `["ui-super-heroes"]`. Admission's scope fit refuses an issue whose module declaration names only these modules (`scope-out-of-bounds`); an entry the `allow` list reaches, a test path (by directory, file name or `verification.testGlobs`), or one holding a Tekton module or npm directory, is ignored. It grants and denies no path. `init-manifest` writes it, keeping the longest leading part of the sorted list that fits the 16 KiB manifest bound and naming any modules left out in its review notes. Omitted when absent, so existing digests do not change; images older than this field refuse a manifest that sets it, so reinstall the manifest without it before rolling back. See [scope fit](admission-feedback.md#scope-fit-1338) |
| `merge` | The required checks (context and GitHub App ID), strict checks, resolved threads, zero human approvals. `baseBranch` must be `main` |
| `generation.toolchain` | Optional. The toolchain root inside `verification.image` and the directories under it for the generator's `PATH`. See below |
| `delivery` | Optional. How merged changes reach the production namespace: the registry, the pinned base image, the rollout and smoke windows, and the modules with their Deployments and smoke paths. See [delivery](#delivery) |

The pod limits in the manifest set the verifier namespace quota for three
concurrent runs. The installer derives that quota.

Every candidate is also scanned for added credentials before verification
starts, whatever the manifest says (`refused-candidate-secret`). Test
fixtures that need a key or token-shaped value should generate it at run
time; see the [candidate baseline](../architecture/candidate-quality-baseline.md#secret-scanning).

### Optional: backing services for the tests

Frameworks such as Quarkus (Dev Services) and Spring Boot (Testcontainers)
start databases and brokers for their tests through a container engine. The
offline verifier has none, so those tests fail. `verification.services`
declares up to six reviewed services instead. Each one runs as a sidecar of
every test pod, and the tests reach it on `localhost`. `init-manifest`
finds Maven tests that start containers and excludes, skips or flags them,
each with a review note
([Docker-dependent tests](../bring-your-own-repository.md#docker-dependent-tests)).

Example: the `rest-villains` module of
[quarkus-super-heroes](https://github.com/os-santiago/quarkus-super-heroes)
with a PostgreSQL sidecar
([`examples/quarkus-super-heroes-rest-villains.project.json`](../../examples/quarkus-super-heroes-rest-villains.project.json)):

```json
"env": {
  "QUARKUS_DEVSERVICES_ENABLED": "false",
  "QUARKUS_DATASOURCE_JDBC_URL": "jdbc:postgresql://localhost:5432/villains_database",
  "QUARKUS_DATASOURCE_USERNAME": "superbad",
  "QUARKUS_DATASOURCE_PASSWORD": "superbad",
  "QUARKUS_OTEL_SDK_DISABLED": "true"
},
"services": [{
  "name": "villains-db",
  "image": "docker.io/library/postgres@sha256:87c8b42f423b45d5247e6aa8fdb2e7762fec164c68a50fe3eb07e7bfcaf4dbcf",
  "env": {"POSTGRES_USER": "superbad", "POSTGRES_PASSWORD": "superbad",
          "POSTGRES_DB": "villains_database", "PGDATA": "/var/lib/postgresql/data/pgdata"},
  "user": 999,
  "port": 5432,
  "readySeconds": 120,
  "writablePaths": ["/var/lib/postgresql/data", "/var/run/postgresql", "/tmp"],
  "cpu": "500m", "memory": "512Mi", "ephemeralStorage": "512Mi"
}]
```

The framework switches go in `verification.env`. That map already reaches
the test command, so no other mechanism is needed: Quarkus reads
`quarkus.devservices.enabled` from `QUARKUS_DEVSERVICES_ENABLED`, and Spring
reads `spring.datasource.url` from `SPRING_DATASOURCE_URL`. Variable names are
upper case, at most 16 entries.

| Field | Rule |
|---|---|
| `name` | 1–15 lower-case letters, digits and inner hyphens; unique. The sidecar is `service-<name>` |
| `image` | Pinned by digest |
| `args` | Optional, at most 32 arguments. They replace the image's `CMD`; its `ENTRYPOINT` is kept |
| `env` | Optional, at most 16 upper-case variables. These go to the service only, never to the tests |
| `user`, `group` | Numeric identity, never root (`user` ≥ 1, and `group` ≥ 1 when set). `group` defaults to `user` |
| `port` | TCP port 1024–65535, unique. Also the readiness check |
| `readySeconds` | 1–180: how long the runner waits for `port` to accept a connection |
| `writablePaths` | Up to 8 absolute, distinct, non-nested directories the service writes to (data, sockets, `/tmp`). Each one is mounted from the service's own empty volume |
| `writableRootFilesystem` | Optional `true` for an image that cannot run with a read-only root filesystem. Omit it whenever possible |
| `cpu`, `memory`, `ephemeralStorage` | Same formats as the tests container. Requests equal limits. `ephemeralStorage` also bounds the service's volume |

`args` and `env` values cannot contain `$`. Kubernetes would expand
`$(NAME)` and collapse `$$`, so the value that runs would differ from the
reviewed one. Service values are visible in the pod spec and in the
verifier's settings, so use throwaway test credentials only.

**Lifecycle.** Each run (baseline, cross, candidate) is a new pod with new,
empty services. The sidecars start after the transfer sidecar and before the
tests container. Before any repository code runs, the runner waits for every
port on `127.0.0.1`. It checks all services in parallel, each within its own
`readySeconds` from the same start. A service that is not ready in time fails
the run as a transport failure, not a decision.

The port is the only readiness signal, so the service must accept
connections on it only once it is fully ready. The official PostgreSQL and
MySQL/MariaDB images do this: their entrypoints initialize with TCP off and
open the port for the final server. A broker or registry that opens its port
before it can serve, such as Kafka, needs an image whose entrypoint opens
the port only when ready, or tests that tolerate a warming service. A longer
`readySeconds` does not help on its own, because the wait ends as soon as
the port accepts.

The candidate pod's
repetitions share its services. Repetition 1 always runs on fresh services,
and later repetitions see what earlier ones left. A test that relies on a
pristine database can therefore disagree between repetitions, and the
verifier refuses that candidate as `uncertain`. Shared state can also hide
flakiness: a test that stores a favourable result in repetition 1 may skip
the flaky operation later, so the repetitions agree. Recreating the schema
at startup avoids both, as `rest-villains` does with `drop-and-create`. A service that exits or restarts
also fails the run. So does a service that stops before the tests
container finishes, is OOM-killed, or exits other than as a kubelet stop (0,
or 143 or 137 after SIGTERM or SIGKILL), because its failure could have made
the tests fail (`observe-service`). Without this, the cross run could count
those failures as new tests that fail on the old code.

**Isolation.** A service gets no service account token, no secrets and no
service links. It does not mount the workspace, the runner, the settings or
the pod identity. It runs non-root with every capability dropped, no
privilege escalation, RuntimeDefault seccomp and, unless the manifest opts
out, a read-only root filesystem. It runs inside the same gVisor sandbox
(`network=none`) as the tests, so loopback is its only network. The images
come only from the installed manifest. A candidate cannot change them
because the manifest is installation configuration. Images must be pullable
by the cluster, like the toolchain image.

**Budgets.** Service images are pulled within the pod's existing 300-second
pull budget, before the tests container starts; pre-pull large images on the
nodes. The pod deadline adds the longest `readySeconds`. The verifier
namespace quota adds every service's CPU and memory to each of the three
concurrent runs. The test timeout stays at most 600 seconds. With services,
the candidate run's deadline must fit the signed verification command's
1800-second lifetime. That deadline is 600 s of pulls, import wait and
margin, plus the longest `readySeconds`, `repeat` × `timeoutSeconds` and
the analysis. The installer refuses a manifest that exceeds it with a
message naming the budget. For example, 600 + 180 + 2 × 540 = 1860 is
refused, and lowering `readySeconds` to 120 brings it to exactly 1800. The
import wait grew from 120 to 240 seconds in #1740 (the overhead from 480 to
600 seconds), so a manifest with services whose candidate run needed more
than 1680 seconds of readiness, tests and analysis is now refused.

The example is for illustration. The Maven image above has no project
dependencies, and tests run offline, so use a toolchain image that already
holds the dependency repository. The command excludes `UIResourceTests`,
which needs a browser that the Maven image does not have; see
[browser UI tests](#optional-browser-ui-tests-playwright) to include them. It
also excludes the `*IT` integration tests: an explicit `-Dtest` overrides
Surefire's default excludes, and those tests need the packaged application.

Measured on 2026-11-27 in a podman pod with `--network none`:
- the sidecar used this PostgreSQL image with the example's hardening (uid
  999, read-only root, every capability dropped, no new privileges, the
  three writable paths on group-writable volumes);
- the tests container ran as uid 1000 with a read-only root and a populated
  local Maven repository;
- the example command passed 72 of 72 tests in 69 seconds;
- that was the second run against the same database, so repetitions
  sharing a service work for this module.

**Reuse beyond the verifier.** A service definition is independent of the
code that builds pods. It is the reusable `project.Service` type
(`runtime/k8s/internal/project/services.go`), with no Kubernetes types in
it. The offline verifier renders it as a native sidecar. A Tekton task
renderer for deterministic build and test tasks can map the same manifest
entry to a Task's `sidecars`:

| `project.Service` field | Tekton sidecar |
|---|---|
| `name` | sidecar name (`service-<name>`) |
| `image` | the same digest-pinned image |
| `args` | `args` |
| `env` | `env` |
| `user`, `group`, `writableRootFilesystem` | `securityContext` |
| `writablePaths` | `volumeMounts` from a task `emptyDir` |
| `cpu`, `memory`, `ephemeralStorage` | `computeResources` |
| `port`, `readySeconds` | a step waits for the port, or a TCP readiness probe where the sidecar is reachable |

The same rules should hold there: non-root, all capabilities dropped,
pinned images from the reviewed manifest only, fresh state per task run.

### Optional: browser UI tests (Playwright)

UI tests that drive a browser, such as the Playwright `UIResourceTests` of
quarkus-super-heroes (`io.quarkiverse.playwright:quarkus-playwright`), can
run in verification. No pod or runtime change is needed. The browser must be
in the pinned `verification.image`, because the pod has no network and
Playwright normally downloads its browsers at run time.

Example: both modules of quarkus-super-heroes with their UI tests
([`examples/quarkus-super-heroes-ui-tests.project.json`](../../examples/quarkus-super-heroes-ui-tests.project.json)).
The parts that differ from a Maven-only manifest are:

```json
"image": "quay.io/os-santiago/ai-sdlc@sha256:fe07d3e8cf9489245d02854c9830a8b9c5c688005669210512911ba37d2be849",
"command": ["sh", "-c", "mvn -B -o -C ... -f rest-villains/pom.xml verify; ..."],
"env": {
  "PLAYWRIGHT_BROWSERS_PATH": "/ms-playwright",
  "PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD": "1"
}
```

- **The image.** The example pins the factory's own Chromium-only
  [Playwright Java toolchain image](#the-factory-playwright-java-toolchain-image)
  by the digest above: the signed `main` publication of `a643b45`
  (`containers` run 47587693203). It has JDK 25, Maven 3.9.12
  (`/usr/local/bin/mvn`, on the runner's default `PATH`), the browser system
  libraries, and Chromium in `/ms-playwright`, in about 0.57 GB compressed.
  The upstream Playwright Java image
  `mcr.microsoft.com/playwright/java:v1.61.0-noble`
  (`mcr.microsoft.com/playwright/java@sha256:a23837c4bb84165c2156f64411ae79d7e42ef91c9d8f960691d06c5d43a684f4`,
  the example's image until #991) remains a documented alternative that
  behaves the same for Chromium tests. It is a third-party image of about
  1.5 GB compressed that also ships Firefox and WebKit, and the Tekton
  `-browser` pipelines do not admit it.
- **The version must match.** Playwright looks for browsers by revision. The
  image's Playwright driver version must equal the version of the
  repository's `com.microsoft.playwright` dependency (1.61.0 through
  `quarkus-playwright` 2.3.10). Read it in `/ms-playwright/.toolchain-info`
  (`/ms-playwright/.docker-info` in the upstream image). When the repository
  upgrades Playwright, rebuild the toolchain image for that version (or pin
  the matching upstream tag's digest). Otherwise the browser launch fails with "Executable doesn't exist",
  on the baseline too.
- **The environment.** The runner passes no image environment to the command
  (only `PATH`, `HOME`, `TMPDIR`, `LC_ALL`, `TZ`, `CI` and
  `verification.env`), so the image's own `PLAYWRIGHT_BROWSERS_PATH` is not
  inherited. Set it in `verification.env`. `PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1`
  stops the driver from trying to install browsers when a test starts.
- **The sandbox.** No browser flags are needed. Playwright launches Chromium
  with `--no-sandbox` unless a test asks for the Chromium sandbox, and with
  `--disable-dev-shm-usage`, so the browser runs as the pod's uid 1000 with
  every capability dropped, no privilege escalation, a read-only root and
  no `/dev/shm` volume. The Playwright Java driver unpacks into `/tmp` (the
  scratch volume, bounded by `verification.ephemeralStorage`), and the
  browser profile goes there too. Recorded videos go under the module's
  `target/`, in the workspace volume.
- **Self-contained pages.** The browser has no network either. A page that
  loads a script or stylesheet from the internet (a CDN) behaves differently
  offline. In quarkus-super-heroes, both `UIResource/index.html` templates
  load jQuery from `code.jquery.com`, so `tableFilters` fails offline on the
  unchanged base code. Every candidate run would then fail
  (`candidate-failed`). Serve such assets from the application first, for
  example from `src/main/resources/META-INF/resources/js/`, before you
  include the UI tests.

  A remote resource that the page does not need, such as an image, only
  has to fail quickly. Every run pod (verification and the Tekton
  build-test task) has `dnsPolicy: None` and a single nameserver,
  `127.0.0.1`. Nothing answers on that address, so a name lookup fails at
  once and Chromium can still reach the page's `load` event. This matters
  on a sandbox that has a pod network, such as Kata on OpenShift. Without
  this setting the pod would use the cluster resolver, and the namespace's
  deny-all policy drops those queries without a reply. Each lookup would
  then wait for resolver timeouts. The quarkus-super-heroes villains table
  links 100 pictures on `raw.githubusercontent.com`, so
  `UIResourceTests` would hit Playwright's 30-second navigation timeout.
  An IP literal still waits for the TCP connect timeout, so serve those
  resources locally.
- **Pulls.** The image is about 0.57 GB compressed (the upstream image about
  1.5 GB). Pre-pull it on the nodes that run verification so it fits the
  300-second pull budget.
- **The dependency cache.** The cache key includes `verification.image`, so
  changing the image needs a new sealed `deps-<key>` claim. Fill and seal it
  as for any new key (see [the dependency cache](dependency-cache.md)). The
  Maven dependencies are the same, because the Playwright driver jar
  (`com.microsoft.playwright:driver-bundle`) is already a test dependency.
- **Tekton runs, opt-in.** A `tekton.modules` entry with `"browser": true`
  runs the generator's `build_test` (and the module's cache fill) in the
  catalog's `-browser` pipelines, whose maven step uses this same pinned
  factory image ([browser variants](tekton-ci.md#the-catalog)). The
  example's modules opt in and drop the `UIResourceTests` exclusion, so
  `build_test` reports UI failures before verification does. Without the key
  the module keeps the plain Maven image, and its `mavenArgs` must keep
  excluding the UI tests. Enabling it needs the Tekton CI reinstalled from a
  checkout with those pipelines
  ([enable browser UI tests](tekton-ci.md#enable-browser-ui-tests)).

#### The factory Playwright Java toolchain image

The recommended `verification.image` for Java projects with Playwright tests
is the factory's `playwright-java` toolchain image. The `containers` workflow
builds it from
[`runtime/k8s/components/playwright-java/Containerfile`](../../runtime/k8s/components/playwright-java/Containerfile)
and publishes it like the component images. Only a push to `main` signs it
and attests its SBOM, and only that signed `main` publication is accepted by
`tools/install_images.py`. A `build/**` push also publishes it, unsigned. It
runs no ai-sdlc code.

| | Contents |
|---|---|
| Base | Eclipse Temurin 25 JDK on Ubuntu 24.04, pinned by index digest |
| Maven | 3.9.12 in `/opt/maven` and `/usr/local/bin/mvn`, SHA-256 pinned (Apache's SHA-512 checked when pinned) |
| Browsers | Playwright 1.61.0 driver's `install --with-deps chromium`: Chrome for Testing and Chrome Headless Shell (revision 1228, Chromium 149) plus FFmpeg, in `/ms-playwright`. No Firefox or WebKit |
| Environment | `PLAYWRIGHT_BROWSERS_PATH=/ms-playwright`, `PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1`, `HOME=/tmp`. The runner does not pass image variables, but its default `PATH` contains `/opt/java/openjdk/bin` and `/usr/local/bin`, so `mvn` finds Java without `JAVA_HOME`. The smoke test checks this with the runner's exact environment |
| User | uid/gid 1000 (`ubuntu`); the browsers and Maven are root-owned and read-only, and `/tmp` is the scratch path |
| Size | About 1.43 GB unpacked and 0.57 GB compressed (linux/amd64), against about 1.5 GB compressed for the upstream image. The smoke test measures the unpacked root filesystem with `du` inside the container, the same in every engine, and fails above 1.6 GB |

**What is pinned, and how.**

- **Base image:** by index digest.
- **Maven and the Playwright `driver` and `driver-bundle` jars:** by version and SHA-256. They come from Maven Central, or its Google Cloud mirror when Central rate-limits the runner.
- **Browser archives:** Chrome for Testing, Chrome Headless Shell (149.0.7827.55) and FFmpeg (revision 1011), by SHA-256. They come from the Playwright CDN, or Google's `chrome-for-testing-public` bucket and Microsoft's Playwright CDN, which serve identical bytes. Playwright's own installer checks only the download size. So the build-only stage verifies the archives, serves them on `127.0.0.1`, and runs `install --with-deps chromium` with `PLAYWRIGHT_DOWNLOAD_HOST` pointing there. The installer therefore unpacks only verified archives into the standard Playwright layout. The build also fails if the driver's `browsers.json` names another Chromium version or FFmpeg revision than the pinned archives.
- **Ubuntu packages:** the browser libraries and fonts that `--with-deps` installs, and the build-only `curl`, resolve against a dated Ubuntu archive snapshot (`APT::Snapshot`, `UBUNTU_SNAPSHOT` in the Containerfile, also recorded in `/ms-playwright/.toolchain-info` and an image label). They are GPG-verified by apt but not pinned per package. A rebuild with the same snapshot resolves the same versions, but the image bytes are not bit-for-bit reproducible (file times, the apt and dpkg state). The SBOM attested to each published digest records what shipped. Bump the snapshot together with the base digest to pick up security updates.

The driver that installs the browsers is not left in the image. The repository's tests bring their own driver jar through the dependency cache, and the browser revisions match because the versions match. A repository that moves off Playwright 1.61.x needs a new image built with its version: `PLAYWRIGHT_VERSION`, `CHROMIUM_VERSION`, `FFMPEG_REVISION` and the matching checksums in the Containerfile.

Every pull request and push that touches `runtime/k8s/**` builds the image
and runs
[`smoke.sh`](../../runtime/k8s/components/playwright-java/smoke.sh): as
uid 1000 with `--network=none`, a read-only root and only `/tmp` writable, it
checks the size budget, the JDK, Maven (with the verification runner's exact
environment) and browser contents, launches Chrome Headless Shell directly,
and launches Chromium through Playwright 1.61.0 to render a page and confirm
the network is unreachable. The tested image is the `toolchain` stage loaded
from the same build. On publication runs a further step pulls the pushed
digest and requires it to have exactly the tested image's layers. A failing smoke test
fails the job before its identity artifact is uploaded. On `main` the image
has already been pushed to the registry by then, but without an identity
artifact the run's publication is incomplete: `tools/install_images.py`
cannot resolve it and no signature is made. A manifest could still name that
digest by hand, so take digests only from `toolchain-images.json`. To run it
locally:

```bash
cd runtime/k8s
podman build -f components/playwright-java/Containerfile -t localhost/ai-sdlc-playwright-java:dev .
podman build --target smoke -f components/playwright-java/Containerfile -t localhost/ai-sdlc-playwright-java:smoke .
CONTAINER=podman components/playwright-java/smoke.sh localhost/ai-sdlc-playwright-java:dev localhost/ai-sdlc-playwright-java:smoke
```

**Switching a manifest to it.** The image digest exists only after a push to
`main` has published it:

1. Take the successful `containers` push run on `main` for the revision and
   resolve it with the toolchain images:
   `python3 tools/install_images.py --include-toolchain --run RUN_ID --revision FULL_COMMIT_SHA --output DIR`.
   The resolver verifies the keyless signature (see
   [image-lock upgrades](image-lock-upgrades.md)) and writes
   `DIR/toolchain-images.json`.
2. Set `verification.image` to its `images["playwright-java"]` value
   (`quay.io/os-santiago/ai-sdlc@sha256:...`). Keep
   `PLAYWRIGHT_BROWSERS_PATH` and `PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD` in
   `verification.env`: the runner passes no image environment.
3. The cache key includes `verification.image`, so fill and seal a new
   dependency cache for the changed key, then pre-pull the image on the
   verification nodes and reinstall the manifest.

The example and the Tekton `-browser` pipelines pin the publication of `main`
`a643b452efee428444522f8efd4329a744b3101e`, `containers` run 47587693203,
resolved and signature-verified with
`tools/install_images.py --include-toolchain --run 47587693203 --revision a643b452efee428444522f8efd4329a744b3101e`:
`quay.io/os-santiago/ai-sdlc@sha256:fe07d3e8cf9489245d02854c9830a8b9c5c688005669210512911ba37d2be849`.
The Tekton maven step runs it as uid 65532, not 1000: the browsers, Maven and
the JDK are world-readable and `HOME` and `/tmp` are volumes, so any uid works
(see [browser variants](tekton-ci.md#the-catalog)).

Measured on 2026-12-05 with podman and gVisor (`runsc` release-20261109.0,
pod network namespace with loopback only). The tests container ran as uid
1000 with a read-only root, every capability dropped, a clean environment as
above, 2 CPUs, a 3 GiB memory limit, and a copy of a filled Maven cache
mounted read-only at `/deps`. The two PostgreSQL sidecars ran with the
example's hardening.
- quarkus-super-heroes `main` (`7d78587`) with jQuery served locally in both
  modules: the example command exited 0 in 146 seconds. `rest-villains`
  passed 85 tests and `rest-heroes` 72, with 0 failures, and the merged JUnit
  report held 157 cases. `UIResourceTests` took 13 and 6 seconds.
- Unchanged `main`, with jQuery loaded from the CDN: `rest-heroes`
  `UIResourceTests.tableFilters` failed (expected 1 row, found 100), and the
  other 71 tests passed.

### Run the tests of the required CI check (integration tests)

Verification must run the same tests as the target repository's required CI
check, integration tests included, so that a candidate that would fail CI is
refused before a pull request is published. quarkus-super-heroes#82 showed
the gap: its candidate passed verification (Surefire unit tests only:
`mvn ... '-Dtest=!*IT' ... test`) and the independent review, and its pull
request #84 then failed the fork's required `build` check, which runs
`./mvnw -B clean verify -pl rest-villains,rest-heroes` with Dev Services:
`VillainResourceIT` (Failsafe) had 4 failures and 3 errors.

The UI-tests example
([`examples/quarkus-super-heroes-ui-tests.project.json`](../../examples/quarkus-super-heroes-ui-tests.project.json))
therefore runs `verify` for each module and merges both report directories:

```sh
mvn -B -o -C -Dmaven.repo.local=/tmp/m2 -Dmaven.repo.local.tail=/deps -f rest-villains/pom.xml verify; v=$?
mvn -B -o -C -Dmaven.repo.local=/tmp/m2 -Dmaven.repo.local.tail=/deps -f rest-heroes/pom.xml verify; h=$?
{ echo '<testsuites>'
  for f in rest-villains/target/surefire-reports/TEST-*.xml rest-villains/target/failsafe-reports/TEST-*.xml \
           rest-heroes/target/surefire-reports/TEST-*.xml rest-heroes/target/failsafe-reports/TEST-*.xml; do
    [ -f "$f" ] && sed -e '1{/^<?xml/d}' -- "$f"; done
  echo '</testsuites>'; } > ai-sdlc-junit.xml
[ $h = 0 ] || exit 1; exit $v
```

(one line in the manifest). The design:

- **Both modules, every time.** The required check builds both modules on
  every pull request, so a candidate that breaks either one fails it. The
  two POMs are independent (no parent, no inter-module dependency), so
  `-f <module>/pom.xml verify` per module builds exactly what CI's
  `-pl rest-villains,rest-heroes` builds. A reactor selection (`-pl`) is
  refused with a dependency cache, and selecting only the changed modules
  would need repository state the static, deterministic command does not
  read. Running both also keeps the baseline, cross and candidate reports
  comparable.
- **No test exclusion.** The command has no `-Dtest` and no `-DskipITs`:
  Surefire runs its default includes, UI tests included, and Failsafe runs
  the `*IT` classes, `UIResourceIT` (Playwright, with the image's Chromium)
  and `VillainResourceIT`/`HeroResourceIT` included. The derived test
  exclusions ([only executed tests count](verification-repair.md#only-executed-tests-count-as-coverage))
  are now none for this manifest, so the generator and the reviewer may count
  integration tests as coverage. CI's `-Dquarkus.http.host=0.0.0.0` and
  `-Dmaven.compiler.release=25` change no test result (the POMs already set
  release 25) and are left out.
- **The datasource reaches the packaged application.**
  `@QuarkusIntegrationTest` starts the packaged application
  (`java -jar target/quarkus-app/quarkus-run.jar`) in the `prod` profile as a
  child process. That process inherits the environment of the Failsafe JVM,
  which inherits Maven's, so `verification.env` (`QUARKUS_DATASOURCE_*`,
  `QUARKUS_DEVSERVICES_ENABLED=false`, `QUARKUS_OTEL_SDK_DISABLED=true`)
  configures it with no `quarkus.test.arg-line` or other change. The
  application's `quarkus.http.test-port=0` picks a free loopback port, and
  its `%prod` `import.sql` loads the 100 rows `VillainResourceIT` counts.
  Each module's application uses its own service (villains on 5432, heroes
  on 5433), and the schema is dropped and created at each start, so the unit
  tests and the integration tests of one run do not see each other's rows.
- **One JUnit report.** Failsafe writes the same `TEST-*.xml` format as
  Surefire. A case's identity includes its suite and class, so
  `UIResourceIT.tableFilters` and the `UIResourceTests.tableFilters` it
  inherits are separate tests. The merged report holds 319 cases on
  `main`, within the 8192-case bound (`MaxTests`).
- **Deterministic.** Plain Maven lifecycle phases, no generative step.

How the decision rules read integration tests (no rule changed; pinned by
`runtime/k8s/internal/repositorytests/integration_reports_test.go`):

- **Candidate.** A failing integration test fails Failsafe's `verify` goal,
  so the run exits non-zero with the failing cases in its report:
  `candidate-failed`, repairable, with those tests in the repair feedback.
  On PR #84's head the report held 7 failing `VillainResourceIT` cases, the
  ones CI reported.
- **Cross run** (base code, candidate tests). Maven stops after a Surefire
  failure, so when the candidate's new unit tests fail on the base code (the
  usual fail-to-pass), Failsafe does not run and the integration tests are
  missing from the cross report. A missing test is neither a regression nor
  fail-to-pass evidence: the unit tests carry the evidence. A new
  integration test alone is evidence too: with the unit tests green, the
  cross run reaches Failsafe and reports it failing.
- **Baseline and regressions.** The baseline runs the whole suite, so an
  integration test that passed on the base code and no longer passes is a
  `regression`, and a base that already fails one is visible as such.
- **Flaky integration tests** (since `decide/v10`, the
  [baseline noise rule](../architecture/generic-inner-loop.md#baseline-noise-rule-decidev10-issue-1317)).
  A test that fails in the baseline, or an existing test the candidate did
  not change that fails only in the cross run, is never fail-to-pass
  evidence, so a flake cannot pass a candidate. A flake in the baseline
  alone changes no decision; one in the candidate run is still
  `candidate-failed`.
- **Already satisfied.** It needs the baseline, cross and candidate runs to
  exit zero; integration tests are just more tests there.
- **Repetition** (`repeat` > 1) runs each repetition on a fresh copy of the
  tree, against the same services; `drop-and-create` resets the schema at
  every application start, so repetitions agree unless a test is flaky
  (`uncertain`).

**Dependency cache.** The key does not include the command, so an existing
sealed cache serves the new command. Its fill (`maven-dependencies`,
`no-tests` resolution, which the verifier's automated fill uses) already
runs `-DskipTests -DskipITs verify`: that loads the Failsafe plugin with its
declared dependencies, packages the application (Quarkus augmentation and
`quarkus-maven-plugin`, `maven-jar-plugin`), resolves every test-scoped
dependency, runs `quarkus:go-offline`, and resolves the JUnit Platform
provider for every Surefire and Failsafe version in the build. The fill runs
in both the Maven image and the verification image (the `-browser` fill),
so the lifecycle plugin versions of both Maven versions are cached. No
change to the fill was needed; the local proof below filled an empty cache
with that exact step script and then ran the build offline (see below for
how its command differed from the shipped one).

**Runtime.** Locally (below) the new command took 220 seconds on `main`,
against 164 seconds for the former unit-only command (+34 %), with the same
2 CPUs and 3 GiB. `timeoutSeconds` stays at 600, which is also the schema's
maximum (30–600). A Kata VM over network storage is slower than this
measurement (the Tekton `build_test` of one module takes about 4–5 minutes
there): measure the first verification of an installation (the run pods'
start and completion times) before relying on the margin. A run the
runner's timeout kills stops the verification as `verification-timeout`, an
infrastructure stop that spends no repair
([verification repair](verification-repair.md#a-killed-run-is-an-infrastructure-stop)).
The whole budget has to fit the verification's window. Since issue #1852,
the execution command's window adds the candidate run pod's deadline to the
generation lifetime: 600 s of pulls, import wait and margin, plus `repeat` x
`timeoutSeconds`, the longest service readiness and the analysis. The window
is capped at 55 minutes (3,300 s). The verification command inherits what
is left of that window at the hand-off, at most 30 minutes (1,800 s). The
runs start only after the source fetch, the dependency cache and overlay,
and the pod creates (*prep*), and they stop 60 seconds before the
verification command expires. The time the runs get is therefore:

```text
remaining = min(1800, commandExpiry - handoff)
runs      = remaining - 60 - prep
```

The candidate run fits when its deadline (600 s plus `repeat` x
`timeoutSeconds` plus services and analysis) is at most `runs`.

When the hand-off still leaves the whole 1,800 s, the guaranteed bound is
`repeat` x `timeoutSeconds` <= 1,140 s minus prep, without services or
analysis. For example, 570 x 2 or 380 x 3 is guaranteed. `timeoutSeconds`
600 with `repeat` 2 is accepted but not guaranteed: 1,200 s of tests fit
only when the pulls and the import wait together take less than about
480 s minus prep, instead of their 540 s allowance. That usually holds with
cached images, but it is not a guarantee.

The hand-off leaves the whole 1,800 s only when the 55-minute cap does not
cut the window first. The generation lifetime is the generation budget plus
260 s of claim overhead, the toolchain start (180 s when the manifest
declares a generation toolchain) and 480 s for queueing, preparation and the
hand-off. With the largest verification budget (1,800 s), at the default
600 s generation budget without a toolchain, the window is 3,140 s, and even
a hand-off at the end of the generation lifetime (1,340 s) leaves 1,800 s.
With a toolchain the cap cuts 20 s: a hand-off at the end of the generation
lifetime leaves 1,780 s. A smaller verification budget shortens the window
by the same amount, so a hand-off at the end of the generation lifetime
leaves exactly the candidate run's deadline, which the stop margin and prep
then cut: such a run fits only when the hand-off came at least 60 s plus
prep before the end of the generation lifetime. The worst case is the
1,800 s generation budget with a toolchain. A generation that uses its whole
budget hands off at the earliest at 2,240 s, which leaves 1,060 s (1,000 s
after the stop margin, so at most 400 s of tests minus prep). A hand-off
that also uses the 480 s allowance comes at 2,720 s and leaves only 580 s,
less than the 600 s of pulls, import wait and margin, so no verification
can finish. With large generation budgets, keep the suite small, or lower
the generation budget.

Runs that do not finish in time stop as `verification-window`, a named
infrastructure stop that spends no repair. Lower `timeoutSeconds` or
`repeat` when your suite really needs the whole budget.
Under Kata the packaged application of an `@QuarkusIntegrationTest` can
take longer to report its start than Quarkus waits by default
(`quarkus.test.wait-time`, 60 seconds). The test then errors with
`IllegalStateException: Unable to determine the status of the running
process` (quarkus-super-heroes#87, rest-villains `UIResourceIT`, on the
baseline). Add `-Dquarkus.test.wait-time=180` to both Maven invocations
(Surefire and Failsafe pass Maven user properties to the forked test JVM, and
a plain number is read as seconds), or set `QUARKUS_TEST_WAIT_TIME` in
`verification.env`. A normal start takes seconds, so the wait costs time only
when the application really is slow; a run that then outlives
`timeoutSeconds` stops as `verification-timeout`. Changing the command
changes the manifest digest, so reinstall the manifest with an authority
rotation. Separate per-module exit codes are not needed: the command already
exits non-zero when either module fails, and the rules read each module's
results from the merged report.
If the runs time out, do not drop the integration tests: more CPU helps little
(4 CPUs measured 198 seconds against 220, because the run is mostly a
sequence of JVM starts and tests that wait on I/O), and the remaining
options are a faster storage class for the dependency cache and workspace,
or running the two modules' builds concurrently in the command (not
measured; it needs the memory of two Maven builds at once).

Measured on 2026-12-15 with podman (runc, not Kata) on a 16-core host: one
pod with network `none` (loopback only) per run, the two PostgreSQL
services of the manifest (same image, environment, uid and port), and the
verification image as uid 1000 with a read-only root, 2 CPUs, a 3 GiB
memory limit, the runner's clean environment plus `verification.env`, the
filled cache read-only at `/deps` and an empty `/deps-overlay`. The cache was
filled first, online, by the extracted maven step of `maven-dependencies`
(`no-tests`, flat layout) for each module, in the Maven image and then the
verification image, as the verifier's fill pipeline runs it (116, 41, 38
and 37 seconds; 636 MB).

The rows below come from the original proof script, whose Maven command was
not byte for byte the shipped one: it read a different local repository
tail (the overlay ahead of the cache) and set the tail's
`ignoreAvailability`. The shipped command (above, tail `/deps` only) was
rerun the same way afterwards and agreed: `main` exited 0 in 217 seconds,
and PR #84's head exited 1 with the same 7 `VillainResourceIT` failures
that CI reported.

| Tree | Command | Result | Duration | Peak memory (cgroup, page cache included) |
|---|---|---|---|---|
| `main` (`c70eb40`) | former, `test` | exit 0; 140 + 129 unit tests | 164 s | 2.46 GB |
| `main` (`c70eb40`) | new, `verify` | exit 0; 140 + 25 (villains), 129 + 25 (heroes); 319 cases, all pass | 220 s | 2.72 GB |
| PR #84 head (`a26cfcf`) | new, `verify` | exit 1; `VillainResourceIT` 4 failures and 3 errors (the tests and lines CI reported), rest-heroes passes; 319 cases, 7 fail | 219 s | 2.66 GB |
| `main` (`c70eb40`) | new, `verify`, 4 CPUs | exit 0; 319 cases, all pass | 198 s | 2.70 GB |

Nothing was written to the pod-local Maven head (`/tmp` held 272 KB), and the
workspace grew to 215 MB (1 GiB `emptyDir`).

**Memory headroom (#1303).** The peak column counts the page cache, which
the kernel lets grow to the limit and reclaims under pressure, so it says
little about headroom. A rerun of the shipped command on `main` on
2026-12-16, the same way, sampled the container's `memory.stat` every second:
`memory.peak` reached the full 3 GiB and the `memory.events` `max` counter
was 1, with no `oom_kill`, while the anonymous memory, which cannot be
reclaimed, peaked at 2.09 GB (65% of the limit; page cache 1.08 GB; exit 0
in 220 s, 319 cases). The 3 GiB default therefore stays, and stays
configurable per project (`verification.memory`). How to size it, and when
to raise it, is in
[bring your own repository](../bring-your-own-repository.md#memory). A run
that does exceed it stops as `verification-out-of-memory`.

### Preflight baseline measurement and sizing `timeoutSeconds`

Issue #1832. A repository's test suite grows over time and can silently
outgrow the manifest's `verification.timeoutSeconds` and `verification.cpu`
budget, causing every flow's baseline run to stop as `verification-timeout`
before any candidate can pass.

**Preflight measurement.** At install or project-configuration time (and after
major suite growth), run the manifest's exact `verification.command` once
offline on the unmodified base revision at the configured `verification.cpu`
and `verification.memory` on the reference host (same container runtime and
storage class as verification pods):

1. Record the wall-clock duration of the baseline run.
2. Compare the measured duration against `verification.timeoutSeconds` (schema
   range 30–600 s). **Warn or refuse configuration when the baseline exceeds
   70% of `timeoutSeconds`** (for example > 210 s at `timeoutSeconds: 300`, or
   > 420 s at the 600 s maximum), leaving at least 30% headroom for cluster
   load, Kata VM overhead, and candidate test additions.
3. When a verification does time out, check the stop log's `progress=<N>%`
   field (for example `run=baseline repetition=1 progress=49%`) to estimate
   the full-suite duration (`timeoutSeconds / (progress / 100)`) and size the
   manifest accordingly.
4. Because the baseline depends only on the unmodified base revision and not
   on the candidate, per-base-revision baseline caching is a complementary
   future optimization when multiple flows verify against the same base SHA.

**`context-peer` manifest guidance.** During daily release validation
(`context-peer#48`, 2026-12-27), the full `pytest` baseline suite at
`cpu: "1"`, `memory: "1Gi"`, and `timeoutSeconds: 300` reached only 49% before
the runner killed it (exit 124), implying a full-suite duration of ~610 s at
1 CPU. For `context-peer` (and similar Python/pytest repositories whose suite
exceeds 210 s at 1 CPU):

- Raise `verification.timeoutSeconds` to `600` (the schema maximum) and raise
  `verification.cpu` (for example `"2"` with `pytest -n auto` / xdist if
  installed, or faster test fixtures) until the preflight baseline measurement
  completes within **70% of `timeoutSeconds`** (≤ 420 s at `timeoutSeconds: 600`).
- Re-run the preflight baseline measurement after changing `verification.cpu`,
  `verification.memory`, or `verification.command`, and reinstall the manifest
  with an authority rotation so the new digest is signed.

The `rest-villains` example
([`examples/quarkus-super-heroes-rest-villains.project.json`](../../examples/quarkus-super-heroes-rest-villains.project.json))
stays the minimal, plain Maven image variant: without a browser it cannot
run `UIResourceTests` or `UIResourceIT`, so it does not match the fork's
required check. Use the UI-tests example's command for that repository. Its
`tekton.modules` entry passes `-DskipITs=true` because its verification runs
`test`: the generator's `build_test` then runs what verification runs. The
plain image could run the other integration tests: measured the same way,
`verify '-Dtest=!UIResourceTests,!*IT' -Dsurefire.failIfNoSpecifiedTests=false
'-Dit.test=IT*,*IT,*ITCase,!UIResourceIT' -Dfailsafe.failIfNoSpecifiedTests=false`
ran 137 unit and 22 integration test cases on `main` (exit 0, 130 s, 1.31 GB
anonymous peak) and failed PR #84's head with the 7 `VillainResourceIT`
failures. It is not shipped, because the
[test exclusion derivation](verification-repair.md#only-executed-tests-count-as-coverage)
states no `-Dtest` exclusion in a run that reaches Failsafe and does not
read `-Dit.test`, so the generator and the reviewer would no longer be told
that `UIResourceTests` and `UIResourceIT` never run. An `-Dit.test` with
exclusions only (`!UIResourceIT`) is not a shortcut: Failsafe then runs every
test class, the unit tests included.

### Optional: a toolchain for the generator

A top-level `generation.toolchain` section declares a self-contained
toolchain inside the pinned `verification.image`, so the generator can run
the repository's tests before it exports a candidate:

```json
"generation": {
  "toolchain": {"root": "/usr/local/go", "path": ["bin"]}
}
```

- `root` is an absolute, clean directory path of at most 256 bytes. It cannot
  be `/` or lie under `/workspaces`, `/tmp`, `/runner`, `/proc`, `/sys`,
  `/dev`, `/run`, `/var/run`, `/var/tmp` or `/etc`.
- `path` lists one to eight distinct, clean, relative directories under `root`
  (no `..`, no `.git`), in `PATH` order.
- The section requires `verification`: the toolchain comes from the same
  pinned image as the tests.
- A manifest without the section keeps its digest. Adding it changes the
  digest, so an existing installation must be reconfigured.

The runtime copies `root` with a bounded copier (`repository-tests
copy-toolchain`) into a volume that the generation worker mounts read-only.
The copier enforces these rules:
- It never follows symbolic links. It copies only relative links that stay
  inside the root.
- It strips setuid, setgid and sticky bits, and makes the copy read-only.
- It caps the copy at 50,000 entries, 1 GiB and a depth of 64.
- It refuses executables that are dynamically linked (an ELF file with an
  interpreter), so a toolchain built for another libc fails at copy time.
  This is a compatibility check, not a security boundary.
- The destination must not exist yet: it is a subdirectory of the volume,
  written atomically.

Only self-contained toolchains, such as Go's, qualify. The official Python
images do not: their interpreter is dynamically linked against glibc, and a
`path` directory may not contain `python3`. The Python example therefore
omits `generation.toolchain`; the generator gets the offline guidance and
the verifier still runs the repository's `unittest` suite. The offline
guidance names the manifest's `verification.command` and directory (taken
only from the reviewed manifest, never from the issue), and asks for tests in
the same framework, imports and conventions as the repository's existing
tests with no new dependency, because verification has only the image's
packages: a test that imports `pytest` fails in the Python image. Since the
generator cannot run the tests, the guidance also asks it to check every
expected value by hand and prefer small inputs with obvious results: in Python
batteries 38–40 most remaining refusals were correct code with a miscounted
expected value, most of them on one issue
([evidence](../evidence/2026-11-26-claude-cli-agent-experiment.md)). A generation toolchain (#831) or a verification repair (#837)
would catch these mechanically.

The Python example runs the suite as `python3 -I -B -m unittest discover -s . -t .`,
which writes no JUnit report, so verification repair does not run for it.
`init-manifest` proposes this command only for a repository that does not use
pytest; for one that does (pytest in `pyproject.toml`, `setup.cfg`,
`requirements.txt` or `tox.ini`, or a root `conftest.py` or `pytest.ini`) it
proposes `python3 -I -B -m pytest -p no:cacheprovider --junitxml=ai-sdlc-junit.xml`
with `junitPath`, and a `WARNING` to replace the image with one that has pytest.
With `-I` the repository root is not on `sys.path`; a root `conftest.py` or
pytest's `pythonpath` setting puts it back.
Isolated mode (`-I`) keeps the candidate's working tree off `sys.path` until
discovery starts, so a candidate's `unittest.py` or `sitecustomize.py` cannot
replace the test runner, and it ignores `PYTHON*` variables; `-B` keeps the
no-bytecode behavior. The example also denies root-level `*.py` files to candidates.
Isolation protects only the verifier: a repository CI that runs
`python -m unittest` without `-I` would import a root `unittest.py`, and its
required check would pass without running tests on every later pull request.
Use `python -I -m unittest` in the repository's CI too. A package's `load_tests` hook can still change which
tests run, as Go's `init` functions can in the Go example. Package files are
product code, so they cannot be listed in `harnessGlobs`; the independent
review is the control for that case.

An issue that needs a new top-level package is refused with `no-failing-test`.
The check that a new test fails on the old code runs the base tree plus the
candidate's test files only. Without the new package's `__init__.py`, discovery
skips the directory and the run passes. Issues inside existing packages are
not affected.

#### What the generator gets

With the section, each generation (and its repair) runs in an executor pod
with two init containers before the worker and the mailbox start:

1. `install-runner` (the mailbox image) installs the static copier into a
   small disk volume.
2. `copy-toolchain` (the pinned `verification.image`, the digest the verifier
   uses) copies `root` into a 1,280 MiB disk volume. The volume is larger
   than the copier's 1 GiB byte cap to leave room for the file-system blocks
   of up to 50,000 entries.

The worker then runs with:
- the toolchain mounted read-only at `/toolchain/root`, and `toolchain.path`
  (under that directory) before the worker image's directories on `PATH`;
- a 1 GiB disk scratch volume at `/scratch` for `TMPDIR` and
  `XDG_CACHE_HOME`, which holds the Go build cache;
- only the toolchain variables of `verification.env`: a strict allowlist of
  Go (`GO…`, for example `GOFLAGS` or `GOTOOLCHAIN`), cgo (`CGO_…`) and Rust
  (`CARGO_…`, `RUST…`) names. SCC builds its children's environment from its
  own, so these variables also reach SCC's Node.js process; nothing that
  configures Node.js, OpenSSL, the C library, a shell, Python, Git, npm or the
  launcher is passed. A value that names `/workspaces` or `/scratch` is
  refused at installation: the migrator names the error. The same names are
  allowlisted for `run_shell`. Each `:`-separated entry at or under `root`
  is relocated to the copy (for example `GOROOT=/usr/local/go` becomes
  `/toolchain/root`); a value that names `root` in any other way (for example
  inside a flag) is refused at installation, and so is a value longer than
  1,024 bytes after relocation. Other variables stay verification-only;
- the test command with an absolute executable under `root` (for example
  `/usr/local/go/bin/go`) relocated the same way, in the command and the
  prompt; it too must stay within 1,024 bytes after relocation. A relative command such as `go test ./...` is unchanged, and the
  verifier always runs the manifest's own command and environment;
- 512 MiB more memory (a 1,280 MiB limit) and a 3,072 MiB ephemeral-storage
  limit, which covers the three disk volumes (1,280 + 1,024 + 128 MiB) and
  the worker's own 640 MiB (128 MiB plus the 512 MiB disk-backed workspace,
  see [Large repositories](large-repositories.md)), so the kubelet evicts the
  pod predictably if they fill. Kubernetes sets each request to its limit, so
  the scheduler reserves per pod 3,072 MiB (worker) + 128 MiB (mailbox) of
  ephemeral storage, and
  128 MiB for each init container while it runs. The executor quota does not
  bound ephemeral storage;
- a prompt that names the manifest's test command and its directory, and
  tells the generator to run it with `run_shell` and fix its change until it
  passes before it finishes.

The worker stops before running SCC if a declared `path` directory contains
`node`, `git`, `scc`, `sh`, `bash`, `env`, `bwrap`, `busybox`, `sed` or
`python3`: those would replace the worker's own programs on `PATH`.

The chart sizes the executor namespace for this pod from the same
`project.manifestJSON` the runtime mounts: `executor-bounds` grows
`limits.memory` from 4 GiB to 6 GiB (four pods with 512 MiB more each)
whenever the manifest declares `generation.toolchain`, so an upgrade can never
run a toolchain pod under the smaller quota. Requests do not change. A
RuntimeClass `podOverhead` is added on top, as before. The readiness budget,
the lifecycle claim, the pod deadline and the signed command lifetime grow
by 180 s for the image pull and the copy (see
[the timing envelope](candidate-runtime.md#timing-envelope)).

#### Stops

A toolchain the copier refuses fails the pod at init, before any model call.
The worker log names the stop:

| Stop | Cause |
| --- | --- |
| `readiness-toolchain-dynamic` | An executable is dynamically linked (for example a glibc toolchain) |
| `readiness-toolchain-link` | A symbolic link may leave the root |
| `readiness-toolchain-limit` | More than 50,000 entries, 1 GiB or depth 64 |
| `readiness-toolchain-source` | The root is missing, unreadable, behind a symbolic link, or contains a device, FIFO or socket |
| `readiness-toolchain-usage` | The root or destination is refused |
| `readiness-toolchain-destination` | The volume could not be written |
| `readiness-toolchain-memory` | The copy ran out of memory |
| `readiness-toolchain-install` | The copier could not be installed |
| `readiness-toolchain-failed` | Any other copy failure |

The runtime does not fall back to the offline guidance: fix the manifest and
reinstall.

The runtime accepts only the canonical manifest bytes the installer writes.
An installed manifest in any other form, such as keys in another letter case,
which Go's decoder would accept, stops the runtime with "project manifest is not in
canonical form". The chart likewise refuses to render a `project.manifestJSON`
that is not a JSON manifest object.

#### Rotation

Adding, changing or removing `generation.toolchain` changes the manifest
digest, which the installation policy binds. The installer refuses a
different manifest for an installed policy, so changing the toolchain of an
installed repository requires a reinstall. A new `verification.image` digest
also changes the generator's toolchain.

#### Upgrading an installation with a toolchain

The runtime re-parses the installed manifest with the current rules every
time it loads it, so a rule added after installation also applies to an
installed manifest. Two rules refuse toolchain values that earlier releases
installed:

- A toolchain variable that names `root` other than as a whole
  `:`-separated entry cannot be relocated to the copy. Examples:
  `GOFLAGS=-toolexec=/usr/local/go/x`, `CGO_CFLAGS=-I/usr/local/go/include`,
  a quoted path, a `;`-separated part or a `file://` URL (added with the
  relocation, #773).
- A toolchain variable, or an absolute test command, longer than 1,024 bytes
  once its entries under `root` are relocated to `/toolchain/root`. A short
  `root` such as `/go` grows by 12 bytes in every entry. Earlier releases
  installed such a manifest, and the executor then refused every assignment
  (#776).

No known installation has either. If one does, the upgraded runtime stops
loading its manifest, and a reinstall names the error. Remove or shorten the
value in `verification.env` (or use a relative command) and reinstall with the
corrected manifest, as for any other [toolchain change](#rotation).

### Delivery

The optional `delivery` section declares how the delivery station builds,
releases, deploys and verifies in production each merged change. It is
omitted when absent, so the canonical form and digest of a manifest without
it do not change; adding, changing or removing it changes the digest, which
the policy binds (a reinstall, as for any [rotation](#rotation)). The section
grants nothing by itself: the station runs only when the installation enables
it with `--delivery` (see [Install](#2-install)). Images older than this
section refuse a manifest that sets it, so install the manifest with it only
on images that include it, and remove it before rolling back. The same holds
for `soakSeconds` on its own: images before it (migration 0063) refuse a
manifest that sets it, and for `modules[].nodePort` and `modules[].path`:
images before them refuse a manifest that sets them.

[`examples/quarkus-super-heroes-rest-villains.project.json`](../../examples/quarkus-super-heroes-rest-villains.project.json)
declares one module:

```json
"delivery": {
  "namespace": "ai-sdlc-production",
  "registry": "registry.ai-sdlc-delivery.svc.cluster.local:5000",
  "baseImage": "registry.ai-sdlc-delivery.svc.cluster.local:5000/superheroes-jvm-base@sha256:<digest>",
  "rolloutSeconds": 300,
  "smokeSeconds": 120,
  "modules": [{"name": "rest-villains",
               "paths": ["rest-villains/src/main/java/**", "rest-villains/src/test/java/**"],
               "deployment": "rest-villains", "container": "rest-villains", "port": 8084,
               "nodePort": 30084,
               "smoke": ["/q/health/ready", "/api/villains/random"]}]
}
```

The example's base digest is a placeholder (all zeros): replace it with the
digest of the base image you pushed to the registry.

[`examples/otel-example-quarkus.project.json`](../../examples/otel-example-quarkus.project.json)
delivers a single-module repository: its `tekton.modules` entry is the root,
`"."`, and its delivery module names the image `otel-example-quarkus` and
builds the root with `"path": "."`. Its `paths` are root globs such as
`src/main/java/**`, within its `publication.allow`.

| Field | Rule |
|---|---|
| `namespace` | A DNS label: the production namespace. It must equal the installation's `--environment` (the authority policy environment) and differ from the chart's runtime namespace. It cannot be a cluster, platform or runtime namespace: `default`, `openshift`, `konflux`, `cert-manager`, `local-path-storage`, `kind-registry`, `build-service`, `integration-service`, `release-service`, any `kube-*`, `openshift-*`, `tekton-*` or `konflux-*` namespace, or one of the runtime's own (`ai-sdlc-runtime`, `ai-sdlc-ci`, `ai-sdlc-delivery`, `ai-sdlc-dependencies`, `ai-sdlc-executors`, `ai-sdlc-verifiers`, `ai-sdlc-reviewers`, `ai-sdlc-builds`, `ai-sdlc-browser`, `ai-sdlc-vuln-intake`, `ai-sdlc-platform`) |
| `registry` | `host:port` with a port from 1 to 65535 and a cluster-local host: a Service DNS name (`name.namespace.svc` or `name.namespace.svc.cluster.local`) or a private (RFC 1918) IPv4 address. Loopback, link-local (including cloud metadata), unspecified and public addresses, `localhost`, short names, a scheme, credentials, a path, a query and IPv6 literals are refused. With `--delivery` it must be the pinned delivery registry, `registry.ai-sdlc-delivery.svc.cluster.local:5000` |
| `baseImage` | The runtime base image in `registry` (it starts with `registry/`), pinned by `@sha256:` digest. Each repository path component starts and ends with a lowercase letter or digit, separated only by `.`, `_`, `__` or dashes (OCI distribution) |
| `rolloutSeconds` | How long a rollout may take: 30–1800 |
| `smokeSeconds` | How long the smoke checks may take: 10–600 |
| `soakSeconds` | Optional, 0–900 (default 0, omitted from the canonical form). After the first passing smoke round, how long every smoke round must keep passing and the module's pods must neither restart a container nor leave readiness; any failure rolls the release back (`soak-smoke-failed`, `soak-restart`, `soak-unready`). 0 certifies on the first passing round. See [soak window](delivery-controller.md#soak-window) |
| `modules` | 1–8 modules, with distinct names, distinct module directories and distinct Deployments |
| `modules[].name` | A DNS label: it names the module's image repository. Without `path` it is also the `tekton.modules` entry (the Maven module the reviewed catalog builds). A manifest with `delivery` therefore needs a `tekton` section |
| `modules[].path` | Optional (default: `name`, omitted from the canonical form): the module directory the image is built from, another `tekton.modules` key, for a module whose directory cannot be a DNS label. A single-module repository whose `pom.xml` is at the root declares `tekton.modules["."]` and `"path": "."`. It must be a relative directory without dot segments or `.`, differ from `name`, and belong to one module only. The image pipeline builds this directory and pushes the image under `name`; a dependency refresh fills it ([production-delivery.md](production-delivery.md#another-repository)) |
| `modules[].paths` | 1–16 distinct globs that select the module for a merge. Each must be within one `publication.allow` pattern: every path it matches, that pattern matches. The check is conservative: `rest-villains/src/main/java/**` is within `rest-villains/src/main/java/**` or `rest-villains/**`, while `rest-villains/**` is not within `rest-villains/src/main/java/**`, and a segment with a wildcard is within only the same segment, `*` or `**`. A glob that a `publication.deny` pattern or the always-denied repository automation (`.github/**`, `**/.gitmodules`, `**/.gitattributes`, `**/CODEOWNERS`) fully covers is refused: it could never select its module |
| `modules[].deployment`, `modules[].container` | DNS labels: the Deployment in `namespace` and the container whose image is replaced |
| `modules[].port` | The container port the smoke checks reach: 1–65535 |
| `modules[].nodePort` | Optional, 30000–32767 (the Kubernetes service node port range), distinct across modules (default 0, omitted from the canonical form). The NodePort on which the production Service exposes the module outside the cluster, for example the [production role](production-delivery.md)'s 30084 for `rest-villains`. It grants nothing and the delivery controller does not read it: with `--delivery` and `--flow-console` on kind, the installer derives the console's production link from the first module that declares one (see [production link](delivery-controller.md#production-link)) |
| `modules[].smoke` | 1–4 distinct absolute request paths of at most 256 bytes, in canonical form (no `.` or `..` segments, `//` or trailing `/`), from `A-Z a-z 0-9 . _ ~ / -`: no host, query, fragment or percent-encoding. Each must answer 200 after a rollout |

A merge delivers every module with a `paths` glob matching one of its changed
paths, or every module when none matches (for example a change to a shared
file).

## 2. Install

```bash
./install.sh local --cluster ai-sdlc-sample \
  --repository OWNER/REPO --environment ai-sdlc-production \
  --profile verification --independent-review --publication --merge \
  --github-auth gh-cli --codex-auth-file PATH \
  --project-manifest path/to/manifest.json
```

In an installation config file, the same manifest is the `projectManifest`
key, resolved relative to the config file.

The installer validates the manifest's repository (lowercase, not a
reference) and merge section before any remote effect, then:
1. compiles the manifest with the pinned migrator;
2. binds its digest into the authority policy (`projectSHA256`);
3. mounts it read-only in every component;
4. creates the additive native merge rule from the `merge` section.

**First run:** the merge rule's ID is known only after it is created. If the
manifest's `merge.rulesetID` differs, the installer stops and prints the ID.
Set `merge.rulesetID` to that value and run the same command again.

**Delivery:** `--delivery` (or `"delivery": true` in the config file)
enables the delivery station for the manifest's `delivery` section. It is off
by default, and omitting it on a later install turns the station off. Before
any tool or cluster call (plan and local), the installer refuses it without a
manifest that declares `delivery`, when `delivery.namespace` differs from
`--environment`, without `--merge` (delivery acts on merged changes) and
without `--tekton-ci` (the reviewed catalog builds the images). These checks
read only the section's presence and namespace: `plan` does not run the strict
field validation. With `--delivery`, `local` runs the pinned migrator's strict
validation (every rule above) in a network-less container after the provider
check and before the cluster is created or changed. On an existing
installation the namespace is checked again against the environment its
authority policy is bound to. The option sets the chart's `delivery.enabled`,
which refuses to render without merge, without a bound manifest whose
`delivery.namespace` equals the policy environment, or when that namespace is
the runtime namespace. The installer and the chart also refuse a
`delivery.registry` other than the pinned delivery registry
(`registry.ai-sdlc-delivery.svc.cluster.local:5000`). The option runs the
[delivery controller](delivery-controller.md); its image pin
`delivery-images.json` (`tools/install_images.py --include-delivery`) must sit
beside the image lock or be passed with `--delivery-images`. The plan and the
installation record report `deliveryStation` with the namespace. `deliveryEnabled` keeps
its meaning (autonomous issue-to-production delivery) and stays `false`.

An installation keeps the manifest it was installed with. Supplying a different
manifest is refused, and so is omitting it; rotation is a reviewed
reconfiguration.

## 3. Deliver

File an issue in the repository. No marker is needed: the installed manifest
selects verification with the repository's own tests (`repository-tests/v1`).

## The format step

A formatting gate in `verification.command` (for example Spotless's
`spotless:check`, bound to `verify`) refuses a candidate whose behaviour is
correct but whose layout is not, and that refusal spends a verification
repair. `verification.format` solves it with a tool instead of a model
attempt (issue #1512):

1. The generation ends and its workspace is exported, as before.
2. When the bound manifest declares `verification.format`, the execution
   controller runs the formatter on the exported tree in one pod in
   `ai-sdlc-verifiers` (`format-<id>`): the runner imports the tree, runs the
   formatter once and, when it changed tracked files, once more on a fresh
   copy of its output, and writes one bounded result line with the changed
   files. A second run that times out, or that a signal killed or that never
   started, reports its own timeout or cause, decided as a first run's would
   be; a second run that exits nonzero by itself judged only the formatter's
   own output, so it is `refused/not-idempotent` and the candidate is
   captured unformatted. Build output the formatter writes is never read.
3. Capture keeps the formatted tree only when all of these hold: the
   formatter exited 0 within its timeout; the second run changed nothing
   (idempotent); no tracked file was removed; every changed file is one the
   candidate itself added or changed, matches `paths` (when set), matches no
   harness glob and is allowed by `publication`; the formatted candidate is
   not the base tree and fits `maxChangedFiles`, `maxFileBytes` and
   `maxChangedBytes`. The candidate delta is then built from the formatted
   tree, so verification, the independent review and publication all see
   exactly that tree, and the published tree is the verified tree. The raw
   export stays recorded by its digest.
4. Otherwise the candidate is captured exactly as generated, never silently
   rewritten, and verification decides it as before.

The worker's capture line names the outcome, for example
`candidate-captured format=applied formatFiles=2` or
`format=refused/untouched-path`. Outcomes: `applied`, `unchanged`,
`failed` (`formatter-exit`, `formatter-timeout`, `result-invalid`),
`refused` (`not-idempotent`, `removed-file`, `truncated`, `unknown-path`,
`untouched-path`, `outside-paths`, `harness`, `publication-scope`,
`publication-limits`, `reverts-candidate`) and `skipped` (`installation`,
`time`, `dependencies-unavailable`, `external-review`, `infrastructure`,
`candidate-invalid`, `formatter-unavailable`). A repair whose only difference from the refused
candidate was formatting is refused as `repair-no-change`.

The step calls no model. It stops a run in one case only: a formatter that
ran and exited with its own nonzero verdict refused the candidate's tree,
and the capture is refused as `capture-format-failed` (issue #1831). It is
not captured unformatted and handed to verification unnoticed. An exit that
is no verdict on the candidate skips the step, and the candidate is captured
unformatted as before. The runner's own observation decides first, not the
exit code alone:

- `skipped/formatter-unavailable`: the runner found no such program on the
  reviewed `PATH` (exit 127) or could not start it, or a shell wrapper
  exited 127 ("not found") or 126 ("cannot execute");
- `skipped/infrastructure`: the runner saw a signal kill the formatter (an
  out-of-memory kill, say), or a shell wrapper exited 129 to 192 (128 plus
  a signal number).

Any other exit is the formatter's verdict, including 125, 128 or 200
exited by the command itself.

Exit 124 is a timeout only when the step's own `timeoutSeconds` expired. A
`timeout` wrapper inside the format command exits 124 on its own expiry,
which is the command's verdict and refuses the capture: bound the formatter
with `timeoutSeconds` instead. Each outcome is counted in
[`ai_sdlc_candidate_format_total`](metrics.md#candidate-format), so a
formatter that cannot run on any candidate shows there (and in the worker's
capture line) rather than passing silently. A changed file that does not parse is
normally caught earlier, by the launcher's
[syntax gate](executor-failure-diagnostics.md#syntax-invalid-exit-29), which
feeds it back to the generation. A formatter that fails on files the
candidate did not touch (for example an intentionally invalid fixture) stops
every candidate in the same way. **Upgrade note:** before this change such a
formatter was recorded as `failed/formatter-exit` and the candidate went on
unformatted; now every candidate of that repository stops as
`capture-format-failed`. Before upgrading, run the manifest's format command
on the base branch: it must exit 0. `format.paths` does not help here: it
only limits which of the formatter's changes capture accepts, and the
formatter's exit is decided before those paths are checked. Exclude the
offending files in `verification.format.command` itself (for example
`ruff format --exclude tests/fixtures`) or in the formatter's own
configuration (`extend-exclude` in `ruff.toml`), or fix them. It needs both formatter
timeouts, two minutes and its 25-second cleanup bound of the attempt's
claim before capture; a generation that used its whole budget is captured
unformatted (`skipped/time`). The pod and its ConfigMap are deleted before
capture's margin starts; a deletion that fails is retried after the
controller's later format runs. External review repairs are not
reformatted.

Installation: in verification mode, when the installed manifest declares a
formatter, the chart binds the execution controller to the
`execution-format` Role in `ai-sdlc-verifiers` (create, get and delete its
pod and settings ConfigMap, exec into the transfer sidecar, read the pod's
log, read the sealed cache claim, list network policies) and sets
`AI_SDLC_CANDIDATE_FORMAT=pods` on the worker. `candidate.formatStep:
false` opts out; the step is then `skipped/installation`. The pod counts
against the verifier namespace quota; when a verification holds it, the
create is refused and the candidate is captured unformatted
(`skipped/infrastructure`).

