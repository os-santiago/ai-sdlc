# Dependency proxy and read-only dependency cache

Repositories whose builds download dependencies (Maven, npm) can be verified
without letting candidate code reach the network. Recurring dependency work
runs as reviewed, non-generative Tekton Tasks; candidate code only ever reads a
cache.

| Component | Where | Network |
|---|---|---|
| Dependency proxy (Maven and npm) | `ai-sdlc-dependencies`, from the chart (`--dependency-proxy`) | The only pod with egress: DNS and HTTPS to the configured upstream hosts |
| Dependency tasks (`maven-dependencies`, `npm-lock-update`) | `ai-sdlc-ci`, from the [Tekton CI](tekton-ci.md) catalog (`--tekton-ci`) | The proxy only |
| Test tasks and ai-sdlc verification pods | `ai-sdlc-ci` (tests), `ai-sdlc-verifiers` (verification) | None (deny-all; verification also `network=none` in the sandbox) |

For dependency upgrades, a [repository manager](repository-manager.md)
(`--repository-manager nexus`, or `--repository-manager-url` for an existing
Nexus or Artifactory) can sit next to the proxy in `ai-sdlc-dependencies`. It
is the single controlled egress for the trusted stages of
[epic #1035](https://github.com/os-santiago/ai-sdlc/issues/1035). With it,
`maven-dependencies` resolves through the manager only (see
[refreshing after a merge](#refreshing-after-a-merge)).

## 1. The proxy

```bash
./install.sh local ... --dependency-proxy maven,npm
```

`--dependency-proxy` takes `maven`, `npm` or `maven,npm` with `plan` and
`local`. Omitting it on a later install removes the proxy and its cache claim.
It renders the chart's `dependencyProxy` values:

| Value | Default | Meaning |
|---|---|---|
| `image` | `nginxinc/nginx-unprivileged@sha256:0c79…` | The proxy, pinned by digest |
| `clientNamespace` | `ai-sdlc-ci` | Namespace of the dependency tasks |
| `maven.upstreamHost` | `repo.maven.apache.org` | Maven requests go to `https://<host>/maven2/` |
| `maven.allowedPaths` | `[]` | Optional allowlist of repository path prefixes (`io/quarkus/`) |
| `npm.upstreamHost` | `registry.npmjs.org` | npm requests go to `https://<host>/` |
| `npm.allowedPackages` | `[]` | Optional allowlist of package names and scopes (`react`, `@types/*`) |
| `npm.audit` | `false` | Pass `npm audit` advisory requests (POST, never cached) upstream |
| `storageSize`, `storageClass`, `accessMode` | `20Gi`, `storage.storageClass` or the default class, `ReadWriteOnce` | The proxy cache claim ([storage classes](storage.md)) |

The chart creates:
- the `ai-sdlc-dependencies` namespace (restricted Pod Security) with a
  `deny-all` policy;
- the `dependency-proxy` Deployment, ConfigMap, Service and cache claim
  (`dependency-proxy-cache`);
- the `dependency-proxy` policy: ingress only from pods of `clientNamespace`
  labelled `ai-sdlc.io/ci-egress: dependency-proxy`, on the enabled ports;
  egress only to cluster DNS and to TCP 443 on public addresses.

The proxy listens on:
- `8080`: Maven, path `/maven2/`;
- `8081`: npm, path `/`.

Tasks use the Service's cluster IP, for example
`http://<cluster IP>:8080/maven2` and `http://<cluster IP>:8081/`, so they need
no DNS egress.

nginx serves only these routes:
- `GET` requests, except the two npm audit endpoints when `npm.audit` is set;
- the configured upstream host only, with certificate verification (TLS SNI
  and name check); the host is re-resolved through the cluster DNS (`resolver`
  rendered from the pod's `/etc/resolv.conf`), so the proxy starts without
  DNS and follows CDN address changes;
- released artifacts and npm tarballs, cached as immutable (ten years);
- `maven-metadata.xml` and npm packuments, cached for ten minutes; a `404`
  for one minute;
- anything else, including `/-/` npm endpoints such as `whoami`, gets `403`.

**Requests.** A request is matched, cached and forwarded by the same
normalized path (`$uri`). A query string, or a path that after decoding
leaves the conservative character set, is refused with `403`, so an encoded
separator (`%2F`) or dot segment cannot make the forwarded path differ from
the allowlisted one. A scoped npm packument (`/@scope%2fname`) is forwarded as
`/@scope/name`.

**Headers and bodies.** No client header is forwarded
(`proxy_pass_request_headers off`), and every proxying location sets only
`Host`, an empty `Authorization`, `Cookie` and `Accept-Encoding`, a fixed
`User-Agent` and, for npm, `Accept` (which is part of the packument cache
key). No request body is forwarded except to the npm audit endpoints. The
cached response is therefore the same for every client.

**Cache size.** `max_size` is nine tenths of `storageSize`, leaving room for
temporary files and the file system.

### The CI side of the contract

The Tekton CI catalog owns the `ai-sdlc-ci` namespace. Its dependency tasks
reach the proxy through this policy, which the catalog ships next to its
default deny (`runtime/k8s/deploy/tekton-ci/ci/network-policy.yaml`):

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: ai-sdlc-ci-dependency-proxy, namespace: ai-sdlc-ci}
spec:
  podSelector:
    matchLabels: {ai-sdlc.io/ci-egress: dependency-proxy}
  policyTypes: [Egress]
  egress:
    - to:
        - namespaceSelector:
            matchLabels: {kubernetes.io/metadata.name: ai-sdlc-dependencies}
          podSelector:
            matchLabels: {app.kubernetes.io/component: dependency-proxy}
      ports: [{protocol: TCP, port: 8080}, {protocol: TCP, port: 8081}]
```

The dependency tasks pass the proxy as `maven-mirror-url`
(`maven-dependencies`, `mirrorOf *`, strict checksums) or `registry-url`
(`npm-lock-update`, `--ignore-scripts`). With the proxy they carry
`ai-sdlc.io/ci-egress: dependency-proxy` instead of the public-HTTPS label.
Test tasks carry no egress label, so only the default deny applies to them.

With a repository manager installed, the installer applies
`maven-dependencies` in a third mode instead
(`tools/tekton_ci_install.py repository_manager_task`): the label
`ai-sdlc.io/ci-egress: repository-manager` instead of `fetch` (for the
in-cluster manager its pods only, with no DNS; for an external manager DNS
and its port on the `--repository-manager-egress-cidr` networks, or on public
addresses when none are given), the `ai-sdlc-maven-settings`
ConfigMap mounted read-only into the maven step, and `MAVEN_SETTINGS_FILE`
naming its `settings.xml` (`mirrorOf *` to the manager's group). In that mode
the step refuses a `maven-mirror-url` and stops with a named error when the
settings are missing. The `-browser` pipelines use the same Task. A
`resolution` parameter selects `verify` (the default: the verify lifecycle,
tests included, failures ignored) or `no-tests` (package with tests skipped,
then explicit resolution of every dependency, plugin, Quarkus offline set and
surefire test-time provider; the test phase is skipped by default, but
whatever the build binds to compile and package still runs; see
[dependency refresh](delivery-controller.md#dependency-refresh) for the
sequence and how its completeness was checked). The
committed Task bytes stay the mode without a manager, and an install without
one re-applies them (server-side apply removes the rewrite).

## 2. Offline test phase

A test run mounts the cache read-only and never writes it:

- **Maven 3.9.** Use
  `mvn -o -C -Dmaven.repo.local=/tmp/m2 -Dmaven.repo.local.tail=<cache>`.
  The tail is read-only, and new files would go to the pod-local head. In
  the measured run below nothing was written to the head (0 bytes).
- **npm.** Use `npm ci --offline --ignore-scripts --cache <cache>`. npm
  reads a read-only cache without writing to it when every package of
  `package-lock.json` has `resolved` and `integrity`. For a package without
  them, npm resolves the version from the cached registry metadata and
  writes the cache index, which a read-only cache refuses (`ENOTCACHED`;
  observed with kentcdodds/cross-env, 192 such packages). Install from a
  pod-local copy instead:
  `mkdir -p /tmp/npm-cache && cp -R <cache>/. /tmp/npm-cache/ && npm ci --offline --ignore-scripts --cache /tmp/npm-cache`.
  The sealed cache stays read-only; the copy counts against
  `verification.ephemeralStorage`. `init-manifest` proposes it when the
  lockfile needs it.

## 3. ai-sdlc verification with a sealed cache

ai-sdlc's own verifier (`repository-tests/v1`: baseline, cross and candidate
runs) can mount the same kind of cache. Add to the project manifest:

```json
"dependencies": {
  "cachePath": "/deps",
  "keyGlobs": ["**/pom.xml", ".mvn/**", "mvnw", "mvnw.cmd"]
}
```

See [`examples/quarkus-super-heroes-rest-villains.project.json`](../../examples/quarkus-super-heroes-rest-villains.project.json).

The section is omitted when absent: existing manifests keep their digest,
verifier settings and rendered pods.

**Rules:**
- `cachePath` is an absolute path. It cannot be under `/workspaces`, `/tmp`,
  `/runner`, `/etc`, `/proc`, `/sys`, `/dev`, `/run`, `/var/run`,
  `/var/tmp` or a system binary or library directory.
- `keyGlobs` lists 1–32 globs with the manifest glob syntax.
- Files matching `keyGlobs` are harness files. A candidate that changes one
  is refused (`harness-changed`), whatever `harnessGlobs` says. There is one
  exception: a `pom.xml` change limited to
  [dependency version updates](#dependency-version-updates), literal or
  through a version property. The stop line names the kind:
  `refused-harness-changed harness=dependency-key-file` or
  `harness=harness-glob`.
- `overlayPath` (optional) is where the candidate run mounts its sealed
  dependency overlay. It has the same rules as `cachePath`, and neither path
  can be the other or under it.
- **Run Maven per module.** The `maven-dependencies` task fills the cache
  from one module's directory, so the cache holds what that module's build
  resolves. A command that runs Maven from the root with a reactor selection
  (`-pl`/`--projects`, or resuming with `-rf`/`--resume-from`) makes Maven
  read every module's model, including the import BOMs of modules it never
  builds. Offline, those are missing, and every run fails in seconds, the
  baseline too. Project validation therefore refuses a manifest with
  `dependencies` whose test or analysis commands give Maven `pl`,
  `projects`, `rf` or `resume-from`, by exact option name, with one or two
  dashes (Maven accepts both for any option), and with an optional `=value`
  or a following value. The refusal names the option it found.
  Only Maven's own words count. A command's program is its first word after
  `NAME=value` assignments, redirections (`>log`, `2>&1`, or `>` and its
  target), the shell reserved words that may start a command (`if`, `then`,
  `elif`, `else`, `while`, `until`, `do`, `{`, `!` and so on), and the
  wrappers `env`, `exec`, `command`, `time`, `nice`, `nohup`, `timeout` and
  `stdbuf`, with their options and the values of the options that take one.
  Options are read the way `getopt` reads them: short clusters (`env -iu X`,
  `-uX`, `nice -n10`) and long options matched exactly or by a unique
  prefix (`env --unse X`, `timeout --sig KILL`, `env --spl` is
  `--split-string`). When that program is a Maven launcher (`mvn`, `mvnw`,
  `mvnd`), its arguments are checked. When any command runs Maven, every
  `MAVEN_ARGS=...` (or `+=`) word is checked too, wherever it is
  (`env MAVEN_ARGS=... mvn`, `export MAVEN_ARGS=...; mvn`), and so is the
  manifest's `MAVEN_ARGS`. Direct arguments are taken as they are.

  The script a shell runs (`sh -c`) or `eval` runs is split into commands at
  unquoted, unescaped separators (`;`, `&`, `|`, `(`, `)`, a newline). The
  `&` or `|` of a redirection (`2>&1`, `&>f`, `>&2`, `>|f`) stays in its
  word. A `#` that starts a word starts a comment to the end of the line,
  and quotes and escapes are handled the way the shell handles them. The
  shell's own invocation options are read like getopt clusters, up to `--`,
  `-` or the first other word: `bash -euo pipefail -c '...'` (each `o` or
  `O` takes the next word), `bash -c -e '...'`, `bash -c -- '...'`. That
  word is the script when a cluster held `c`, and otherwise a script file
  (`bash run.sh -c x` passes `-c` to the script). Each command of the
  script is read again, so a nested `sh -c` or `eval` is read too, up to 4
  scripts deep. So:
  - accepted: `sh -c "rm -rf target && mvn -o -f a/pom.xml test"`,
    `sh -c "for m in a b; do mvn -o -f $m/pom.xml test || exit 1; done"`,
    `printf '%s' mvn -pl`;
  - refused: `mvn -o -rf :b`, `mvn --pl a`, `sh -c "mvn '-Dlabel=a;b' -pl a"`,
    `sh -c "if true; then mvn -pl a; fi"`, `nice -n 10 mvn -pl a`,
    `sh -c "mvn test 2>&1 -pl a"`, `bash -euo pipefail -c "mvn -pl a"`,
    `sh -c "export MAVEN_ARGS='-pl a'; mvn test"` and
    `sh -c "sh -c 'mvn -pl a'"`.

  **A program or argument the check cannot read is refused.** With
  `dependencies`, a command is refused when its program is a shell expansion
  (`$MVN test`, `"${MVN:-mvn}" test`), when it uses `env -S`/`--split-string`
  or `xargs` (which appends its input to the command, or substitutes it
  anywhere with `-I`), when shells are nested more than 4 deep, or when a
  script has any command substitution (`$(...)`, also `$((...))`, or a
  backquote, outside single quotes), or unquoted ANSI-C or locale quoting
  (`$'...'`, `$"..."`, which rewrite their text), wherever it is, because
  its output may be the program or a selection. The refusal names the word and does not
  claim a selection was found. Name the program literally and give its
  arguments as separate words.

  It is not a shell interpreter. Known false negatives:
  - a variable used as an argument is taken as it is (`-f "$m/pom.xml"`,
    `exit $v` are fine), so a selection held in one (`mvn $OPTS`,
    `${IFS}` tricks) is not seen;
  - a selection reached through a script, function, alias or program the
    command calls: a wrapper script, `make`, `find -exec`, `parallel`,
    `sudo`, `su -c`, `busybox sh -c`, `source`/`.`;
  - a script a shell reads from its standard input or a file:
    `printf '...' | sh`, `sh <<<'...'`, a here-document, `sh script.sh`;
  - a module-local `.mvn/maven.config` (Maven reads the one at the project
    base directory it detects; the installer checks only the root one);
  - a named-descriptor redirection before the program (`{fd}>log mvn ...`,
    bash only), which is taken as the program;
  - `&>` read as POSIX `sh` (dash) reads it: dash runs `true &>log mvn -pl a`
    as `true &` in the background and then `>log mvn -pl a`, while the check
    keeps `&>log` as bash's redirection inside the one command `true ...`. The pinned
    `docker.io/library/maven` image in the example is built on Ubuntu 24.04,
    whose `/bin/sh` is dash, so `sh -c` scripts there follow dash.

  An attached value (`-plrest-villains`) is not a false negative: Maven 3.9
  rejects it as an unrecognized option, so the run fails on its own. A word
  such as `echo MAVEN_ARGS=-pl` also counts as a `MAVEN_ARGS` assignment.

  Use the per-module form instead:

  ```json
  "command": ["mvn", "-B", "-o", "-C", "-Dmaven.repo.local=/tmp/m2", "-Dmaven.repo.local.tail=/deps", "-f", "rest-villains/pom.xml", "test"]
  ```

  For several modules, run one such command per module, for example
  `["sh", "-c", "mvn -o ... -f rest-heroes/pom.xml test && mvn -o ... -f rest-villains/pom.xml test"]`,
  and fill the cache for each of those modules. `dependency_cache_install.py`
  refuses the same manifests, and also a selection in the base revision's
  `.mvn/maven.config`, which Maven reads from the root.

  Refusing was chosen over a fill that copies the command's shape: the fill
  task runs with network access, so it stays one fixed, reviewed invocation
  that never interprets the manifest's command, and the mismatch is reported
  before any cache is filled instead of as a failed verification.

**Repository ids.** A fill through the repository manager records the
mirror id `ai-sdlc-repository-manager` as the origin of every artifact
(`_remote.repositories`). Maven 3.9 checks that origin against the build's
repositories only for the local repository itself; the tail is read with
availability checks ignored (Maven's default, and `maven-build-test` passes
`-Dmaven.repo.local.tail.ignoreAvailability=true` explicitly). Checked on
2026-12-07 with the pinned image: an artifact recorded under that id built
offline when read as the tail, and was refused as "cached from a remote
repository ID that is unavailable" when the same directory was used as
`maven.repo.local`. So consumers must read caches as a tail, as every
catalog task and the example manifest do; adding
`-Dmaven.repo.local.tail.ignoreAvailability=true` to a manifest command
makes that independent of the Maven default.

**Layout.** The sealed claim's root is the Maven repository itself
(`<cachePath>/org/...`), because commands read it as
`-Dmaven.repo.local.tail=<cachePath>`. The shared Tekton CI cache keeps its
repository under `repository/` (`maven-build-test` reads
`<cache>/repository`). The fill Task's `cache-layout` parameter selects
`nested` (default, the CI cache) or `flat` (a `deps-<key>` work claim);
`dependency_cache_install.py refresh` and `tools/tekton_ci_run.py` with a
work claim pass `flat`. A cache filled with the nested layout would hold its
artifacts under `<cachePath>/repository/` and every offline verification
would miss them.

**Key.** The cache is the claim `deps-<key>` in `ai-sdlc-verifiers`. `key` is
the sha256 of this text:

```text
ai-sdlc.dependencies/v1
image <verification.image>
settings <sha256 of the canonical dependencies section>
<sha256 of the file>  <path>        (one line per key file, sorted by path)
```

The key covers the base tree only. The cross tree adds test files, and the
only key-file change a candidate can make is a dependency version update, so
all three runs read the same cache. The candidate run can also read its
overlay (see below).

**Before any pod is created,** the verifier reads (`get` only) the claim. The
claim must:
- be bound;
- carry `ai-sdlc.io/dependency-key: <key>`;
- carry the label `ai-sdlc.io/dependency-state: sealed`;
- have only the `ReadOnlyMany`, `ReadWriteMany` or `ReadWriteOnce` access
  modes (`ReadWriteOncePod` would leave two of the three concurrent runs
  pending).

Otherwise the verification stops with `dependencies-unavailable`, and with
`dependencies-key` when the key cannot be computed. With
`--dependency-cache-auto`, a missing cache is first filled and sealed
automatically within a bounded wait
([automated refresh and seal](#automated-refresh-and-seal)). Every run attaches the
claim read-only and mounts it read-only in the `tests` container only. The
chart grants the verifier `persistentvolumeclaims: get` in
`ai-sdlc-verifiers` only when the manifest declares the section.

**Filling and sealing a cache.** For each new base revision whose key files
changed:

With a repository manager, `refresh` does all three steps in one command
(see [refreshing after a merge](#refreshing-after-a-merge)). By hand:

```bash
# 1. Name the cache and create the empty work claim in ai-sdlc-ci.
python3 tools/dependency_cache_install.py prepare --context kind-ai-sdlc \
  --project-manifest manifest.json --source ./clone --revision <base SHA> --size 8Gi
# 2. Run maven-dependencies on <base SHA> with the work claim as its
#    writable maven-cache workspace (catalog admission admits a deps-<key>
#    claim for maven-dependencies, for administrators only), the parameter
#    cache-layout=flat (the claim root IS the Maven repository, as the
#    manifest's -Dmaven.repo.local.tail=<cachePath> reads it; the default
#    nested layout writes repository/ for the shared CI cache), once for
#    each module the verification command builds (-f <module>/pom.xml).
#    Without a repository manager, pass the proxy as maven-mirror-url. With
#    one installed, omit maven-mirror-url: the Task resolves through the
#    manager's settings and refuses a mirror URL.
# 3. Hand the filled volume over to the verifier namespace.
python3 tools/dependency_cache_install.py seal --context kind-ai-sdlc \
  --project-manifest manifest.json --source ./clone --revision <base SHA>
```

The work claim `deps-<key>` is separate from the Tekton CI catalog's
per-repository Maven cache (`ai-sdlc-ci-maven-cache-<first 16 hex digits of
sha256(owner/name)>`). That cache stays in `ai-sdlc-ci` for Tekton test tasks
and is never handed over: a sealed `deps-<key>` volume is keyed to one base
revision's dependency files and becomes read-only in the verifier namespace.

`key` prints the claim name without a cluster. The tool reads key files from
`git archive` of the given revision in a local clone (with LF line endings
and no local `autocrlf`), never from a working tree. The runtime reads the
forge's archive of the same revision, which git archive also produces, so
`.gitattributes` `export-ignore`, `export-subst` and end-of-line rules apply
the same way on both sides. If `seal` and the runtime still disagree (for
example a forge-specific `export-subst` value in a key file), the verifier
stops with `dependencies-unavailable`; compare `key` with the claim names.

**Access mode.** `prepare --access-mode` takes `ReadWriteOnce` (default) or
`ReadWriteMany`. A ReadWriteOnce volume can be attached to one node only: the
three concurrent verification runs then work only on a single-node cluster or
with node-local storage whose volume affinity schedules every run on that
node (for example local-path). On a multi-node cluster with network block
storage they fail with Multi-Attach errors; use a ReadWriteMany class (NFS,
CephFS, a cloud file service).

On a kind cluster created with `--workers --shared-storage`, use `prepare
--storage-class ai-sdlc-shared --access-mode ReadWriteMany`: the sealed
volume has no node affinity, and the verification runs of one request can
run on different workers (see
[shared storage](kind-node-resources.md#worker-nodes)).

On a local kind cluster created with `--workers` (see
[kind node resources](kind-node-resources.md#worker-nodes)), local-path
volumes stay ReadWriteOnce and node-bound. The Tekton fill runs on the CI
worker (Tekton's default pod template), local-path gives the volume a node
affinity for that worker, and the sealed claim keeps it. Every verification
run that mounts the cache is therefore scheduled onto that one worker: the three
concurrent runs of a verification (baseline, cross, candidate) share it, and
the worker's kubelet `maxPods` keeps them within its pid limit; extra pods wait
until one ends. `seal` refuses a volume bound to a node that the
`ai-sdlc-offline` RuntimeClass cannot schedule onto (for example a fill that
ran on the control-plane), because every verification of that key would stay
pending.

`seal` works as follows:
- It refuses a claim with another key, and one that a running pod still uses.
  It also refuses a claim that finished pods still reference, naming them,
  because PVC protection would keep the work claim deleting until they are
  gone. Delete them first; for a Tekton run, delete its PipelineRun.
- It retains the volume, deletes the work claim, rebinds the volume
  (`claimRef`) to `ai-sdlc-verifiers/deps-<key>`, and creates that claim
  already labelled `sealed`. After the claim binds it checks the key, the
  label and the volume, and restores the volume's original reclaim policy.
- It records the key and the original policy on the volume before deleting
  the work claim, so a rerun resumes after any interruption (including after
  the `claimRef` patch or a bind timeout).
- It is idempotent once sealed.
- It patches a PersistentVolume, so it needs a cluster-admin kubeconfig.

Nothing in `ai-sdlc-verifiers` can write to a sealed volume. Delete old
`deps-*` claims there when their base revision is gone.

## Refreshing after a merge

Epic #1035 step 4 ([#1041](https://github.com/os-santiago/ai-sdlc/issues/1041)).
A merge that changes dependency key files (a dependency version update, for
example) leaves two caches behind: the shared Tekton CI cache that
`maven-image` and `build_test` read offline, and the verifier's sealed
`deps-<key>` cache, whose key changes with the key files, so verification
stops with `dependencies-unavailable`. Both are refreshed through the
repository manager only; the verifier cache automatically with
`--dependency-cache-auto` ([automated refresh and
seal](#automated-refresh-and-seal)).

### The Tekton CI cache: automated

With a repository manager and `--delivery`, the delivery controller refills
the repository's CI cache at the merge commit before it builds the image of
a merge whose verified changed paths touch the key files, waits for it, and
journals it. See
[dependency refresh](delivery-controller.md#dependency-refresh). Without the
delivery controller, run
`python3 tools/tekton_ci_run.py maven-dependencies --project <catalog> --module <m> --resolution no-tests --wait 3600`
on the new base head (such a fill carries no fill chain identity, so it
never triggers the readiness re-check after a fill; see
[repository readiness](repository-readiness.md#waiting-for-the-ci-cache-fill));
with a repository manager installed it resolves
through the manager (pass no `--maven-mirror-url`). The refresh covers
delivery modules only; fill `tekton.modules` entries that only `build_test`
builds the same way.

When the local evaluation playbooks restore the Tekton CI cache from a
backup, they top it up with this fill before seeding the verifier cache from
it, through the repository manager when one is installed
([fill after a restore](local-evaluation-automation.md#tekton-cache-fill-after-a-restore)).
The seed copies the Tekton cache as it is, so it runs only after that fill
completed; sealing is final.

An incomplete Tekton CI cache after an install, a restore or a merge that
added a dependency shows as the [repository readiness](repository-readiness.md)
cause `cache-incomplete`: the intake holds eligible issues instead of
spending generations on builds that cannot resolve their dependencies. After
the fill, re-check with `/component recheck-readiness` (or wait for the next
base revision).

### The verifier cache: one operator command

```bash
python3 tools/dependency_cache_install.py refresh --context kind-ai-sdlc \
  --project-manifest manifest.json --source ./clone \
  --project runtime/k8s/deploy/tekton-ci/projects/quarkus-super-heroes.json \
  [--module rest-villains ...] [--size 8Gi] [--storage-class ...] [--access-mode ...] [--wait 3600]
```

It:

1. reads the current base-branch head from the catalog (anonymous
   `git ls-remote`) and refuses any other `--revision`, because the fill runs
   that revision's build with network access to the manager;
2. computes the key from `git archive` of that revision in the clone, and
   refuses before any effect unless the installed `maven-dependencies` Task
   carries the `repository-manager` egress label;
3. renders every fill before any effect (an unknown or pending catalog
   module stops it), then creates the work claim `deps-<key>` in
   `ai-sdlc-ci` (`prepare`);
4. runs, per module (default: the manifest's `tekton.modules`), the
   `maven-dependencies` fill with the work claim as its cache, and the
   `-browser` fill too for a browser module, with `cache-layout=flat` so the
   artifacts land at the claim root (`org/`, `io/`, ...), which is what the
   manifest's `-Dmaven.repo.local.tail=<cachePath>` reads; each fill is waited for
   (`--wait`, cancelled when exceeded), must pass (Maven exit 0 at the
   requested commit), and is deleted with its pods (foreground cascade) so
   the hand-over is not blocked; a passed module is recorded on the work
   claim (`ai-sdlc.io/dependency-filled`);
5. seals (`seal`).

It is idempotent and resumable: a sealed key ends at once (the seal only
checks the claim), a volume an interrupted seal already retained goes
straight to `seal`, and modules recorded as filled are skipped. Each fill has
a deterministic name (`deps-fill-<key prefix>-<module digest>-<p|b>`), so a
rerun after the command died adopts the fill it left (same pipeline,
revision and claim) instead of starting a second writer, and deletes a
leftover of another revision first. A fill that exceeds `--wait` is
cancelled and deleted with its pods; the command reports a refused
cancellation, and a deletion it cannot confirm, by name instead of claiming
success. A failed fill seals nothing.

### Automated refresh and seal

Issue [#1057](https://github.com/os-santiago/ai-sdlc/issues/1057). Without
it, every merge that changes key files blocks verification of all later
issues (`dependencies-unavailable`) until an operator runs `refresh`. With it,
the verifier fills and seals the missing cache itself and waits for it:

```bash
./install.sh local ... --profile verification --project-manifest manifest.json \
  --tekton-ci --repository-manager nexus --repository-manager-accept-terms \
  --dependency-cache-auto [--dependency-cache-auto-size 8Gi] [--dependency-cache-auto-wait 1200]
```

It requires the verification profile, a manifest with
`verification.dependencies` and 1 to 8 `tekton.modules` (the modules the
fill covers), the Tekton CI catalog and a repository manager whose egress is
pinned: the in-cluster manager, or `--repository-manager-url` together with
`--repository-manager-egress-cidr` (the same rule as the delivery
controller's [dependency refresh](delivery-controller.md#dependency-refresh)).
An external manager's reader credential is accepted: the installed
`maven-dependencies` Task reads it from its Secret. `--dependency-cache-auto-size`
takes 1Gi to 999Gi, `--dependency-cache-auto-wait` 60 to 3600 seconds. Off,
the chart renders exactly as before. It can be combined with
`--dependency-overlay`.

**Turning it off.** Omitting `--dependency-cache-auto` on a later install
removes what the chart added (the cache sealer account, its RBAC, its
admission policies and the verifier's settings, and the verifier's Role in
`ai-sdlc-ci` and the API egress policy unless `--dependency-overlay` keeps
them). Sealed caches stay and keep serving verifications; `filling` work
claims and finished cache runs stay until you remove them.

#### Warm at install

Issue [#1184](https://github.com/os-santiago/ai-sdlc/issues/1184). The first
fill of a target is a strict chain of tasks (checkout, then one or two fills
per module, then the seal). On the live OpenShift beta it took longer than
the first verification's wait. That verification stopped with
`dependencies-unavailable`, and only a later run used the sealed cache. On
kind, the Ansible role seeds the cache at install time
(`ai_sdlc_dependency_cache_seed_from_tekton`). `--dependency-cache-warm-seconds`
does the same on any platform, after the rest of `./install.sh local` has
completed:

```bash
./install.sh local ... --dependency-cache-auto \
  --dependency-cache-warm-seconds 1800 [--dependency-cache-warm-required]
```

1. The installer fetches the head of the manifest's base branch: one commit,
   anonymously, into a temporary directory. The fetch ignores the
   operator's global and system git configuration (no `insteadOf` and no
   `http.extraHeader`), credential helpers and askpass programs, never
   prompts, and allows https only. Its time counts within the warm
   seconds. It computes the commit's dependency key from the archive's key
   files, exactly as `dependency_cache_install.py key` does.
2. If `ai-sdlc-verifiers` already holds the sealed `deps-<key>`, it reports
   `sealed` and requests nothing.
3. Otherwise it creates the run that the verifier would request
   (`podtransport.DependencyCacheRun`): `ai-sdlc-maven-dependency-cache`,
   with the manifest's `tekton.modules` in name order and the installation's
   claim settings. A shared golden file
   (`runtime/k8s/internal/podtransport/testdata/dependency-cache-run.json`)
   keeps the Python and Go renderings identical. The installer then waits
   for the seal, polling every 10 seconds. As in the verifier, it requests a
   run whose task failed again (reason `Failed`), up to three runs, after
   30 and then 60 seconds, as long as the wait has time left. A run that
   succeeded without sealing gave way to an older, unfinished run of the
   same key, which alone can seal the cache. The wait continues while that
   run is unfinished. Every kubectl request is bounded (30 seconds on the
   API server, 60 seconds as a process).
4. Then, with its own wait (`--dependency-cache-warm-ci-seconds`, 0-3600,
   default 3600), it fills the repository's **Tekton CI
   cache** (`ai-sdlc-ci/ai-sdlc-ci-maven-cache-<digest>`) at the same
   revision (issue [#1192](https://github.com/os-santiago/ai-sdlc/issues/1192)).
   Generator `build_test` tool runs and `maven-image` read that claim
   offline, not `deps-<key>`. On kind the Ansible role restores or fills it
   (`ai_sdlc_tekton_cache_backup`, `ai_sdlc_tekton_cache_fill`). Before this
   step, nothing filled it on OpenShift, so every `build_test` of a fresh
   installation stopped with missing managed versions (`missingDependencies`,
   `Non-resolvable import POM`). For each `tekton.modules` entry, in name
   order, it creates the reviewed `ai-sdlc-maven-dependencies` run that
   `tools/tekton_ci_run.py maven-dependencies --resolution no-tests` renders.
   For a browser module it then creates the `-browser` run. The mirror URL
   stays empty, so the installed Task's repository-manager settings apply.
   It runs these one after the other. Before each run it waits for any
   unfinished `maven-dependencies` run bound to the same claim (an
   operator's fill, the delivery controller's refresh), so two Maven
   processes never write the cache at once. An earlier run of the same
   pipeline, repository, revision and module **into that claim** is reused:
   if it succeeded, nothing new is created, and if it is still running, the
   step waits for it. So a rerun does not fill the cache again. A run into
   another claim (a verifier `deps-<key>` work claim) is never reused. A
   success older than the claim (a claim deleted and recreated since) is
   never reused either. A run that fails does not stop the other modules.
   When the wait ends, nothing is cancelled, and the step stops waiting: it
   requests every remaining run at once. The CI namespace's one-pod fetch
   quota then runs their pods one at a time. Nothing is done without the CI
   cache claim (`--tekton-ci`). On kind, passing the warm flags also fills
   the CI cache, overlapping the Ansible role's fill. Reuse avoids a second
   fill when the role ran `tekton_ci_run.py` at the same revision, but not
   after a restore from a backup, which leaves no run to reuse.

The report's `dependencyCacheWarm` entry, in `installation.json` and on
stdout, has a `state` and one line on stderr:

| state | meaning |
| --- | --- |
| `sealed` | the cache is sealed (already, or by the runs listed in `runs`) |
| `warming` | the wait ended first. The run is **not** cancelled: it keeps running under its own one-hour bound and seals the cache for the first verification. The note names the PipelineRun and says "warming continues in background" |
| `unknown` | the run gave way to an older run of the key that was still running when the wait ended. That run may seal the cache; otherwise the first verification requests a new fill |
| `failed` | the runs failed (including an older run the warm run gave way to, which ended without sealing), the request was refused, or kubectl failed. The first verification requests a new fill |
| `skipped` | the base revision or its key could not be computed (for example a private repository, which the anonymous fetch cannot read, or a command that selects Maven reactor projects) |

`dependencyCacheWarm.ciCache` reports step 4, with a second stderr line
(`Tekton CI cache fill: <state>`). Its `state` is one of:

- `filled`: its `runs` succeeded, and the `reused` earlier runs had succeeded.
- `pending`: the wait ended. `pending` lists the runs still running or
  queued.
- `failed`: `failed` lists the runs, or `reason` gives the refusal or the
  kubectl error.
- `skipped`: there is no CI cache claim.

`runSeconds` maps each run this install waited for and saw succeed to its
duration in seconds (Tekton `startTime` to `completionTime`), with a fixed
`runSecondsHint` (#1194). Each run is a `verify -DskipTests` build plus
`quarkus:go-offline` against a cold cache, so it measures the nodes and
storage, not a generator `build_test`: that also runs the tests and their
service sidecars. Use it to choose `--generation-tool-seconds`
([generator tools](candidate-runtime.md#generator-tools)). Nothing is changed
automatically, and changing the tool window of an existing installation
requires a reinstallation.

When the state is not `filled`, **rerun the install**. The rerun reuses
the runs that succeeded and waits for the ones still running. You can also
run the manual fill command that the note gives. The entry is
absent when the base revision could not be read. `--dependency-cache-warm-required`
applies to the seal only.

Only `--dependency-cache-warm-required` turns a state other than `sealed`
into a failed install, and only after the installation is recorded. The
option is off by default for `./install.sh local`, which keeps kind's
Ansible seed as is. `./install.sh openshift up` turns it on by default with
`install.dependencyCacheAuto` (`install.dependencyCacheWarm`,
[openshift.md](openshift.md#quick-start-one-command)). The wait takes 60 to
3600 seconds: past one hour, Tekton has already stopped the run. The run is
created by the installing identity. The CI admission policy admits it only
through its administrator exemption: `system:masters` or
`kubeadm:cluster-admins` on kind, and on OpenShift `system:cluster-admins`
or the administrator Group (`admins.group`, which up creates and joins).
An identity outside those groups is refused. The warm fill then reports
`failed` with the admission message, and the install continues. The run resolves dependencies through
the repository manager, like the verifier's runs, and its cache sealer uses
the same claim policy.

#### Flow

```text
verifier (ai-sdlc-runtime)               ai-sdlc-ci                                       ai-sdlc-verifiers
  no sealed deps-<key>  --create PipelineRun--> prepare (cache sealer)  creates deps-<key> (filling)
  for the base key                              checkout (runner)       the pinned base revision
  waits (bounded) for the claim                 fill-<n> (runner)       maven-dependencies, no-tests, flat --> repository manager
                                                seal (cache sealer)     moves the volume -------------> deps-<key> (sealed)
  mounts it read-only in every run <------------------------------------------------------------ the sealed claim
```

1. **Trigger.** `dependencyCache` finds no sealed, bound `deps-<key>` for
   the base tree's key (the check above). Instead of stopping at once, the
   verifier, under current authority (the verification fence), creates one
   PipelineRun `deps-cache-<first 32 digits of the key>-<6 random hexadecimal
   digits>` of the catalog pipeline `ai-sdlc-maven-dependency-cache`. The run
   is not a verification effect: it writes nothing the verification owns, and
   its cache serves every later verification of the key.
2. **Inputs.** The key, the repository, the revision and the modules. The
   revision is the verification's pinned source revision: the base-branch
   head the signed verification command names (observed at readiness), the
   same commit the base tree and the key come from. The candidate is a delta
   the verifier applies on top of it, never a commit the fill could check
   out, so candidate code never runs with network access. The modules are the
   manifest's `tekton.modules` in name order, each with its reviewed services,
   Maven arguments and browser flag, at most 8 (the pipeline's module slots);
   with more, nothing is requested and the stop stays.
3. **prepare** (the shared `dependency-overlay-claim` Task with kind
   `cache`, as `ai-sdlc-ci-cache-sealer`) creates the work claim `deps-<key>`
   in `ai-sdlc-ci`, labelled `filling` and annotated with the key, with the
   installation's size, access mode and class, or reuses a `filling` work
   claim of the key (a failed earlier attempt, or an operator's `prepare`)
   with the same settings; a `Terminating` one is waited for, bounded, as
   [for overlays](#releasing-the-work-claim). When the sealed cache exists
   already it ends as `sealed`. While an older unfinished cache run of the key exists it ends as
   `busy` (one writer per key, oldest wins, as for overlays). In both cases
   every later task is skipped and the run succeeds; the verifier keeps
   waiting for the claim.
4. **checkout and fills** (as the token-free runner): `source-checkout`
   fetches the revision into a fresh claim, then, one module at a time,
   `maven-dependencies` fills the work claim with `resolution=no-tests`,
   `cache-layout=flat` (the claim root is the Maven repository, which
   `-Dmaven.repo.local.tail=<cachePath>` reads), no mirror URL (the installed
   Task resolves through the repository manager only) and
   `require-success=true`, so a Maven failure fails the task and seal never
   runs. A browser module gets a second fill in the pinned browser image, as
   `refresh` does. Unused module slots, and the browser fill of a module
   without browser tests, are skipped.
5. **seal** (as the cache sealer) checks the work claim (bound, its key,
   `filling`) and its volume (bound to that claim's UID, dynamically
   provisioned, no `ReadWriteOncePod`), moves the volume's claim reference to
   `ai-sdlc-verifiers/deps-<key>` with a JSON patch whose first operation
   tests the work claim's UID, creates that claim already labelled `sealed`
   (class from the volume, the installation's mode and size), waits for it
   to bind, then releases and deletes the work claim (the fill pods, as
   [for overlays](#releasing-the-work-claim)). It resumes after any
   interruption and is idempotent, as for overlays. Unlike `seal`, it does not change the
   volume's reclaim policy (admission admits only the claim reference move),
   so the sealed volume keeps its class's policy (`Delete` for local-path),
   and it cannot check node placement (it has no node read access); the fill
   runs under Tekton's default pod template on the CI worker, as the
   overlays do.
6. **Wait.** The verifier polls every 5 seconds, renewing its verification
   claim, until the claim is sealed (the verification continues with it),
   the run failed or no longer exists, or the wait ends. A run that yielded
   as `busy` does not end the wait. The wait is
   `--dependency-cache-auto-wait` (default 1200 seconds), and never so long
   that the runs' own deadline plus two minutes would outlive the command.
   On a failure or timeout the verification stops with
   `dependencies-unavailable`, as before. A run that outlasts the wait (its
   own bound is 3600 seconds) keeps going and seals for the next
   verification; that one finds the cache sealed, or yields to the run in
   progress and waits for it.
7. **Retry and recovery** (issue #1178). Nothing records a failed fill: no
   database row, ConfigMap or claim annotation blocks a later one, and every
   verification that finds the cache unsealed requests a fresh run. Within
   one verification a run whose task failed (Tekton reason `Failed`: a
   checkout, repository manager or Maven failure) is requested again after
   30 seconds, then 60 seconds, at most 3 runs, and only while the wait
   still covers the pause; each request passes the verification fence
   first. The run's state cannot tell a transient task failure (DNS, an
   unreachable manager) from a deterministic one (an unresolvable artifact),
   so the attempt bound limits the latter. A run that Tekton refused before
   any task (a missing pipeline or task, a validation, parameter or
   workspace failure), timed out, was cancelled or no longer exists is not
   retried, and a refused request (admission) ends the wait. When the
   command leaves no time to wait (the execution stage used most of its
   validity), the verifier still requests one run without waiting for it,
   so the next verification of the key finds the cache sealed or in
   progress, instead of no fill being requested at all. The verifier logs
   each decision (stage `dependency-cache-fill`, with the key, the run, the
   attempt and the budget): requested, requested but not awaited, refused,
   stopped by the fence, retried, not retried, retries exhausted, no time
   for a retry, sealed, wait ended.

   Failed fill runs stay in `ai-sdlc-ci` until something removes them; their
   checkout claims (`volumeClaimTemplate`) go with them, and the work claim
   `deps-<key>` is reused by the next run. The next successful seal collects
   finished cache runs older than an hour. On OpenShift, the OpenShift
   Pipelines pruner also bounds them (TektonConfig `spec.pruner`, by default
   the newest 100 PipelineRuns per namespace, daily). Upstream Tekton on kind
   has no pruner: the next successful seal collects them, or remove a failed
   run by name (`kubectl -n ai-sdlc-ci delete pipelinerun
   deps-cache-<...>`).

The verifier waits for the base cache before it resolves a candidate
overlay; both waits share the command's remaining time.

#### Trust and least privilege

`seal` rebinds a PersistentVolume from the work claim in `ai-sdlc-ci` to
`ai-sdlc-verifiers`. PersistentVolumes are cluster-scoped and RBAC cannot
narrow `persistentvolumes: patch` by name (volume names are generated), so
the automation follows the overlay sealer's pattern: a dedicated identity
whose writes admission bounds.

- **Only the cache sealer writes base caches automatically.**
  `ai-sdlc-ci-cache-sealer` (ServiceAccount in `ai-sdlc-ci`, no token by
  default) is a separate identity from the overlay sealer, so each sealer's
  policies stay scoped to its own claim names. Only the cache pipeline's
  prepare and seal tasks may run as it, with a token (catalog admission).
  Those tasks mount no workspace and run no Maven or repository code. The
  fills run as the token-free runner, never with the sealer's token.
- **RBAC (chart, `templates/dependency-cache.yaml` and
  `templates/dependency-ci-access.yaml`):**

  | Identity | Where | Verbs |
  |---|---|---|
  | `ai-sdlc-ci-cache-sealer` | cluster | `persistentvolumes`: `get`, `patch` |
  | `ai-sdlc-ci-cache-sealer` | `ai-sdlc-ci` | `persistentvolumeclaims`: `get`, `list`, `create`, `delete`; `pipelineruns`: `list`, `delete`; `pods`: `list`, `delete` |
  | `ai-sdlc-ci-cache-sealer` | `ai-sdlc-verifiers` | `persistentvolumeclaims`: `get`, `list`, `create`, `delete` |
  | `ai-sdlc-verification-controller` | `ai-sdlc-ci` | `pipelineruns`: `create`, `get` (shared with overlays) |

  No identity gains `update`, `get` or `create` on pods, ConfigMaps, Secrets
  or network policies; the pod verbs serve only
  [releasing the work claim](#releasing-the-work-claim), bounded by
  `ai-sdlc-ci-cache-sealer-pods`. The verifier's Role in `ai-sdlc-verifiers`
  is unchanged (it reads claims).
- **Admission (`files/dependency-cache-policies.yaml`,
  `files/dependency-verifier-policies.yaml`):**
  - `ai-sdlc-verifier-pipelineruns`: the verifier creates only the runs of
    the dependency pipelines the installation enables (overlay, cache or
    both). Each pipeline's own policy now matches only its runs.
  - `ai-sdlc-verifier-dependency-cache-runs`: the verifier's cache runs are
    named from their key and take exactly the key, a revision, the
    manifest's repository, the installation's size, class and access mode,
    and exactly the manifest's modules in name order with their reviewed
    services, Maven arguments and browser flag (the chart renders them from
    the manifest); a fresh source claim and its own key's work claim; the
    cache sealer on prepare and seal only, with nothing else overridden.
  - `ai-sdlc-ci-cache-sealer-claims`: the sealer creates only `deps-<64 hex>`
    claims annotated with their key, without a data source or selector, with
    the installation's size and access mode and a non-empty class; in
    `ai-sdlc-ci` labelled `filling` and dynamically provisioned, in
    `ai-sdlc-verifiers` labelled `sealed` and naming a dynamically provisioned
    volume (`pvc-<UID>`). It never updates a claim and deletes only
    `deps-<64 hex>` claims: never an overlay, the Tekton CI cache or a source
    claim.
  - `ai-sdlc-ci-cache-sealer-volumes`: a volume update applies only to a
    dynamically provisioned volume (`pvc-<UID>` with the
    `pv.kubernetes.io/provisioned-by` annotation) and only moves the claim
    reference from `ai-sdlc-ci/deps-<key>` to the same name in
    `ai-sdlc-verifiers`, without a UID; every other spec field and the
    metadata stay unchanged.
  - `ai-sdlc-ci-cache-sealer-runs`: it deletes only finished cache runs.
  - `ai-sdlc-ci-cache-sealer-pods`: it deletes only finished (`Succeeded`
    or `Failed`) pods of the cache pipeline's `fill-<1-8>` and
    `fill-<1-8>-browser` tasks that mount a `deps-<64 hex>` claim.
  - The catalog's `ai-sdlc-ci-pipelineruns` checks, for everyone: only
    cluster administrators and the verifier may run the cache pipeline; a
    full commit SHA, the key and, as the only writable cache, that key's work
    claim `deps-<key>`; the cache sealer only on its prepare and seal tasks,
    and the overlay sealer never there; no run-chosen step image.
  These rules are evaluated with CEL, including mutations of every pinned
  field, in `internal/podtransport/dependency_cache_cel_test.go`; they have
  not yet been exercised on a live API server.
- **What the fill runs.** The no-tests resolution builds the base revision's
  compile and package phases, which can run repository code (build plugins
  and extensions, Quarkus augmentation), with egress to the repository
  manager only. That is reviewed code that entered the base branch, the same
  trust the delivery controller's refresh gives a merged revision. Admission
  cannot check that the revision is the base head (it cannot read GitHub);
  the verifier, which computed the key from that revision's tree, names it.
- **Network.** The fills reach only the repository manager (the installed
  Task's `repository-manager` egress label), the checkout reaches GitHub
  (`fetch`), and prepare and seal reach only the API server
  (`ai-sdlc-ci-kube-api`). The verifier namespace keeps its deny-all policy.

#### Collection

After each seal, the cache sealer deletes, at most 32 objects per run, each
with its listed UID as a precondition:

- sealed caches in `ai-sdlc-verifiers` beyond the 4 newest (the one just
  sealed always counts and is kept) or older than 7 days, other than the one
  just sealed. Every other key is superseded: the key changes with the key
  files and the verification image. Caches sealed by `seal` count too;
- `filling` work claims in `ai-sdlc-ci` older than 7 days;
- finished cache runs completed more than an hour ago.

A cache in use by a running verification pod stays until the pod ends
(claim protection). A collected key that a verification still needs (an
older base) is filled again on demand.

#### Deployment impact

In place: re-run the same `./install.sh local` command with
`--dependency-cache-auto` added. The installer applies the Tekton catalog
(the new pipeline, the `require-success` parameter of `maven-dependencies`
and `maven-build-test`, the `kind` parameter of `dependency-overlay-claim`
and the admission rules) before the chart, and the chart adds the cache
sealer account, its RBAC, the admission policies and the verifier's
settings, which restarts the verifier pod (its environment changes). No
cluster recreation and no data migration. Existing sealed caches are used as
they are. The catalog changes are compatible with running pipelines: the new
parameters default to the previous behaviour.

#### Not yet automated

- Pre-warming after a merge: the delivery controller refreshes the Tekton
  CI cache after a dependency merge, but the base cache is filled when the
  first verification of the new key needs it (that verification waits). Only
  the install-time key is warmed ([Warm at install](#warm-at-install)).
- A manifest with more than 8 `tekton.modules` keeps the operator `refresh`.

## Dependency version updates

A candidate that only moves declared dependencies to other releases, or drops
a pinned version so the managed (BOM) version applies, is accepted by the
verifier (issue #1036). Since `decide/v4` (issue #1073), the same is true
when the dependency reads its version from a property
(`<version>${openapi-generator-server.version}</version>`) and the candidate
changes only that property's value in `<properties>`. The property must be
named as a version (`foo.version`, `fooVersion`) and read only by dependency
versions of that POM. No other file of the tree may read it, except a
sibling POM that defines its own value. The POM's parent chain must resolve
inside the tree, and no ancestor may mention the property: a parent from the
repository (such as `spring-boot-starter-parent`) refuses property updates,
so bump a literal `<version>` there instead. The exact grammar is
in
[dependency version updates](../architecture/generic-inner-loop.md#dependency-version-updates)
and [property version updates](../architecture/generic-inner-loop.md#property-version-updates).

A **platform version move** (issue #1499) is accepted too: one property, such
as `quarkus.version`, that only a BOM import and the build plugins of the
BOM's group read (`quarkus-bom` and `quarkus-maven-plugin`), moves to a
literal release, and nothing else in the POM changes. For this shape only, a
`.version` name in a plugin parameter namespace (`quarkus.`, `kotlin.`,
`jacoco.`, ...) qualifies; Maven's own namespaces never do. The plugin is
recorded with the BOM, so the reviewer sees both, and the overlay resolves
the candidate's dependencies under the new BOM (step 4 below). Moving only the BOM import's `<version>`
to a literal is still accepted, but it leaves the plugin on the old platform
and a Quarkus build fails, so upgrade the property. The grammar is in
[platform version moves](../architecture/generic-inner-loop.md#platform-version-moves).
Any other change to a key file is still refused as `harness-changed`. The
stop line then reads
`refused-harness-changed harness=dependency-key-file`. The refused change
adds no coordinates to the overlay (other, accepted version updates of the
same candidate still do). So an offline Maven excerpt for its release
(`Cannot access central in offline mode`) is a consequence of the refusal,
not its cause. To use it:

- `publication.allow` must include the POMs, for example
  `rest-villains/pom.xml` (or `**/pom.xml`). Otherwise verification refuses
  the candidate earlier as `out-of-publication-scope`, as it did before.
- The manifest must not list the POM in `harnessGlobs`.

Such a candidate still needs a test that fails on the base code. A routine
upgrade has none, so it ends `no-test-change` (or `no-failing-test`) even
when everything passes. An installation can opt in to the
[dependency maintenance rule](../architecture/generic-inner-loop.md#dependency-maintenance)
with `--verification-dependency-maintenance`. It requires the verification
profile and `--independent-review`, is off by default, and omitting it on a
later install disables it. With it, a candidate that changes no test file and
whose every other change upgrades a dependency to a strictly newer release
passes with the reason `dependency-maintenance`, when its sealed overlay was
mounted and the existing, unchanged suite passes on the base code and on the
candidate. Downgrades and removed versions do not qualify. The reviewer and
the pull request body are told it passed in that mode. The policy is the
operator's: the manifest cannot enable it, and turning it off invalidates
maintenance passes not yet published or merged.

The verifier still mounts the base revision's cache, keyed by the base tree.
A new release that is not in it has to come from a **candidate overlay**:

- **Interface (for the trusted resolution stage, epic #1035 step 2).** Set
  `dependencies.overlayPath`, for example `/deps-overlay`, and name it as a
  second tail in the command:
  `-Dmaven.repo.local.tail=/deps,/deps-overlay`. Each tail entry must be a
  local repository root. The overlay is written at its claim's root, so
  `/deps-overlay` is right as it is. A base cache filled by
  `maven-dependencies` holds its repository under `repository/`
  (`-Dmaven.repo.local=$CACHE/repository`): either seal a cache whose root is
  the repository, or name `/deps/repository` in the tail
  (`-Dmaven.repo.local.tail=/deps/repository,/deps-overlay`). The overlay for a candidate
  is the claim `deps-overlay-<overlay key>` in `ai-sdlc-verifiers`, where
  `overlay key` is the sha256 of:

  ```text
  ai-sdlc.dependency-overlay/v1
  base <dependency key of the base tree>
  candidate <dependency key of the candidate tree>
  ```

  `tools/dependency_cache_install.py` provides `overlay_key` and
  `overlay_claim_name`. The claim must be bound, carry
  `ai-sdlc.io/dependency-key: <overlay key>` and the label
  `ai-sdlc.io/dependency-state: sealed`, and use the same access modes. Its
  root is a Maven local repository with the releases the update needs. The
  [trusted resolution stage](#candidate-overlays) (`--dependency-overlay`)
  fills and seals it from the version changes' coordinates, never from the
  candidate's POM or code, and accepts only releases.
- **With an overlay,** the candidate run attaches the claim read-only and
  mounts it read-only at `overlayPath` in the `tests` container. The
  baseline and cross runs build the base POMs and never see it.
- **Without one** (no `overlayPath`, no sealed claim, or a claim the verifier
  cannot read), an empty, read-only directory is mounted at `overlayPath`.
  Nothing stops: the candidate runs offline with the base cache only. A
  release that is missing from it fails the run. Since `decide/v6`, a run
  that fails only at dependency resolution stops with
  `candidate-dependencies-unavailable`
  ([missing-dependency rule](../architecture/generic-inner-loop.md#missing-dependency-rule-decidev6-issue-1082)).
  That is an infrastructure stop that is not repaired and can be retried
  once the overlay holds the artifact
  ([retry or close](verification-repair.md#retry-or-close-after-an-infrastructure-stop)).
  Any other failure is refused as `candidate-failed`. Both are the safe side.

The verifier only reads (`get`) the overlay claim with the permission it
already has for caches. It never creates, writes or deletes one. Candidate
code never gets network access.

## Candidate overlays

The trusted resolution stage (epic #1035 step 2, issue #1042) fills a
candidate's overlay when its accepted dependency version update needs
releases. Enable it with:

```bash
./install.sh local ... --profile verification --project-manifest manifest.json \
  --tekton-ci --repository-manager nexus --repository-manager-accept-terms \
  --dependency-overlay [--dependency-overlay-size 2Gi] [--dependency-overlay-wait 1200]
```

It requires the verification profile, a manifest with
`verification.dependencies.overlayPath`, the Tekton CI catalog and a
repository manager (in-cluster, or `--repository-manager-url` read
anonymously; a `--repository-manager-credential-file` is refused for now).
`--dependency-overlay-size` takes 1Gi to 999Gi (the canonical quantity form
the admission policy compares). Off, the chart renders exactly as before.

**Turning it off.** Omitting `--dependency-overlay` on a later install
removes what the chart added (the sealer account, its RBAC, the admission
policies, the API egress policy and the verifier's settings), so no new
overlay is resolved and none is collected. Claims the tasks created stay:
sealed `deps-overlay-*` claims in `ai-sdlc-verifiers` (the verifier still
mounts a sealed one while the manifest keeps `overlayPath`), `resolving` work
claims in `ai-sdlc-ci`, and finished overlay runs. Remove them with your own
authority when they are no longer needed:

```bash
kubectl -n ai-sdlc-verifiers get pvc -o name | grep '/deps-overlay-' | xargs -r kubectl -n ai-sdlc-verifiers delete
kubectl -n ai-sdlc-ci get pvc -o name | grep '/deps-overlay-' | xargs -r kubectl -n ai-sdlc-ci delete
kubectl -n ai-sdlc-ci delete pipelinerun -l tekton.dev/pipeline=ai-sdlc-maven-dependency-overlay
```

Their volumes follow their storage class's reclaim policy (local-path:
deleted). Never delete `deps-<key>` caches this way: they are not overlays.

### Flow

```text
verifier (ai-sdlc-runtime)            ai-sdlc-ci                                   ai-sdlc-verifiers
  decision: version changes  --create PipelineRun--> prepare (sealer)  creates deps-overlay-<key> (resolving)
  coordinates only                                   resolve (runner)  dependency:get per coordinate --> repository manager
                                                                       (+ Quarkus deployment artifacts)
  waits (bounded) for the claim                      seal (sealer)     moves the volume -------------> deps-overlay-<key> (sealed)
  mounts it read-only in the candidate run <-------------------------------------------- the sealed claim
```

1. **Coordinates.** After building the trees, the verifier takes the
   dependency version changes of every `pom.xml` whose change is only a
   version update (the same computation the decision summary uses). Each
   change to a new release of a literal `groupId` and `artifactId` becomes
   `groupId:artifactId:version:jar`, or `:pom` for a managed BOM import
   (`project.DependencyOverlayArtifacts`); the plugin of a platform version
   move is a `:jar` line. A removed version needs nothing:
   the managed version applies, and the base cache resolved it. A coordinate
   that is a property reference cannot be resolved without the POM, so it is
   left out (its release, missing offline, fails the candidate run). At most
   32 distinct coordinates, sorted, joined by newlines. With more than 32,
   no overlay is requested at all (not the first 32): the candidate runs with
   the base cache only, and a missing release fails it offline
   (`candidate-failed`). An update that large is not a version update anyway
   (the verifier bounds those to 32 changes).
   When exactly one changed `pom.xml` moves a BOM import or a platform
   plugin (`project.OverlayNeedsPOM`), the request also carries that
   candidate POM's BOM imports and project dependencies as coordinates,
   `platform-dependencies` (`project.PlatformDependencies`): one
   `bom:g:a:version` or `dep:g:a:type:classifier:scope:version` line each
   (classifier and version `-` for none), every value literal or a
   once-defined literal property, release versions only, 1-256 lines, at
   most 64 KiB. The POM itself never leaves the verifier. Two such POMs, a
   system scope, an unresolved property or a snapshot carry no list, and the
   overlay holds only the coordinates (the safe side).
2. **Request.** When the overlay claim for the candidate's key is not sealed
   yet, the verifier, under current authority (the verification fence),
   creates one PipelineRun `deps-overlay-<first 32 digits of the key>-<6 random
   hexadecimal digits>` of `ai-sdlc-maven-dependency-overlay`, with the key,
   the coordinates and the installation's claim settings. The run is not a
   verification effect: it writes nothing the verification owns, and its
   overlay serves every later verification of the same base and candidate
   key files.
3. **prepare** (`dependency-overlay-claim`, as `ai-sdlc-ci-overlay-sealer`)
   creates the work claim `deps-overlay-<key>` in `ai-sdlc-ci`, labelled
   `resolving` and annotated with the key, or reuses it after a failed
   attempt of the same key. A work claim of the key that is still being
   deleted (`Terminating`) is waited for, bounded, never reused (see
   [Releasing the work claim](#releasing-the-work-claim)).
   When the sealed overlay exists already it ends as `sealed`. While an older
   unfinished overlay run of the same key exists (by creation time, then
   name, so of overlapping runs the oldest always proceeds) it ends as `busy`
   (one writer per key) without creating anything. That prepare is a short
   fetch pod that ends at once: it never holds the slot the older run's
   resolve pod needs (the CI fetch quota admits one pod at a time). In both
   cases resolve and seal are skipped (`when` on prepare's `state` result)
   and the run succeeds, so the verifier keeps waiting for the claim the
   older run seals. The verifier can only read its own run (no list
   permission in `ai-sdlc-ci`), so if the older run fails, it notices only
   when its wait ends and the candidate runs without an overlay (the safe
   side); a later verification requests a new run. It refuses to reuse a work claim whose size, access
   mode or class differ from the installation's (it names the claim to
   delete). A run's name must be `deps-overlay-<first 32 digits of the
   key>-<suffix>`, also for a run an administrator starts by hand.
4. **resolve** (`maven-dependency-overlay`, as the token-free runner,
   egress label `ai-sdlc.io/ci-egress: repository-manager`) waits for the
   network policy, checks the coordinates again, and runs, in an empty
   directory, for each one:

   ```bash
   mvn -B -ntp -C -s <ai-sdlc-maven-settings>/settings.xml -Dmaven.repo.local=<work claim> \
     org.apache.maven.plugins:maven-dependency-plugin:3.8.1:get -Dartifact=<g:a:v:packaging> -Dtransitive=true
   ```

   The image is the catalog's pinned Maven image. Maven reads no project, so
   no POM, `.mvn` directory, extension or repository plugin is involved;
   `dependency:get` downloads and never runs what it downloads. The claim's
   root becomes the local repository: the closure of the coordinates, their
   parent POMs and the pinned plugin's own artifacts (a few MB), plus the
   marker `.ai-sdlc-overlay` (key, coordinates and the deployment artifacts
   below, each on a `deployment-artifact <g:a:v:jar>` line). It is not a difference
   with the base cache: that cache is a sealed volume in another namespace
   that the task cannot read, and a duplicate release is harmless. Any
   failure fails the task, so seal never runs.

   **Quarkus extensions** ([#1080](https://github.com/os-santiago/ai-sdlc/issues/1080)).
   A Quarkus extension has a deployment artifact that no POM depends on:
   the runtime jar names it in `META-INF/quarkus-extension.properties`
   (`deployment-artifact=io.quarkiverse.openapi.generator\:quarkus-openapi-generator-server-deployment\:2.25.0`),
   and the Quarkus bootstrap resolves it, with its closure, during
   `quarkus:generate-code` and `build`. Without it in the overlay, the
   offline candidate fails with `Failed to collect dependencies of
   ...-deployment:jar:<version>`. So, after the requested coordinates, the
   step reads that one entry from each requested jar with a small JDK
   program the task writes itself (`java QuarkusExtension.java <jar>`): it
   opens the exact entry name (`ZipFile.getEntry`; `jar xf` would also
   extract entries the name is a prefix of), reads at most 64 KiB of it into
   memory, parses it with `java.util.Properties` as the Quarkus bootstrap
   does (every separator and escape, the last of a repeated key) and prints
   `deployment-artifact`. Nothing from the jar is extracted or run. The step
   resolves the value as `groupId:artifactId:version:jar` with the same
   command. The value must pass the requested coordinates' release grammar
   (no SNAPSHOT, range, property, option or line break); anything else, an
   entry over 64 KiB or a jar that is not a readable zip fails the task
   before Maven sees it, so seal never runs. A deployment artifact already
   requested or already added is resolved once.
   That is at most one more coordinate per requested one, through the same
   repository manager, into the same claim. A deployment artifact depends on
   the deployment artifacts of the extensions its runtime jar depends on, so
   its closure covers those. The result summary counts them
   (`deploymentArtifacts`). Only requested jars are read: an extension that
   only a BOM update moves is not (see the limits below), and Quarkus
   `conditional-dependencies` are not resolved. The base cache does not
   have this gap: its fill (`maven-dependencies`, `no-tests` or `verify`)
   builds the trusted base revision, whose Quarkus augmentation resolves the
   deployment artifacts, and runs `quarkus:go-offline` when the POM declares
   the Quarkus plugin.

   **BOM and platform moves** ([#1499](https://github.com/os-santiago/ai-sdlc/issues/1499)).
   A new BOM release moves versions no coordinate names: every dependency it
   manages and the deployment artifacts of the extensions it moves. With
   `platform-dependencies`, after the coordinates (the platform plugin
   release among them is only downloaded), the step checks the list against
   the grammar before any Maven call. It then writes its own minimal POMs,
   each alone in a new empty directory: a `pom`-packaged project with the
   BOM imports and dependencies only (no build section, plugin, extension,
   profile, parent or repository). It runs only the pinned
   `maven-dependency-plugin` on them:

   - `dependency:resolve` and `dependency:list` of the candidate's
     dependencies under the new BOMs;
   - the JDK program above reads, from every resolved jar, the
     `deployment-artifact` and `conditional-dependencies` of its
     `META-INF/quarkus-extension.properties`. Values must pass the release
     grammar (a conditional dependency written in another form is skipped);
   - `dependency:resolve` of those deployment artifacts and conditional
     dependencies under the same BOMs, then once more for the deployment
     artifacts of the conditional dependencies (at most three rounds, 512
     artifacts);
   - `dependency:get` of each BOM's `<artifactId>-quarkus-platform-properties`
     (type `properties`) when the BOM's POM manages it, which the Quarkus
     bootstrap reads;
   - `dependency:get` of the JUnit Platform launcher for the resolved engine,
     which surefire fetches at test time.

   The marker records `platform-dependencies <count>` and each
   `platform-deployment-artifact`, and the summary counts both. No code the
   candidate selects runs in this networked step: the candidate's POM, build
   extensions and plugin goals (`quarkus:go-offline` included) never run
   here, only in the offline verification sandbox. Residuals, all on the safe
   side (a missing artifact fails the candidate offline): non-import
   `dependencyManagement` versions, exclusions and profiles are not carried;
   the manifest's Maven arguments and `.mvn` are not applied; conditional
   dependencies of conditional dependencies are not followed; artifacts that
   only the platform plugin's own execution would discover are not fetched.

5. **seal** (as the sealer) checks the work claim (bound, its key,
   `resolving`) and its volume (bound to that claim's UID, no
   `ReadWriteOncePod`). It moves the volume's claim reference to
   `ai-sdlc-verifiers/deps-overlay-<key>` with a JSON patch whose first
   operation tests the work claim's UID, creates that claim already labelled
   `sealed` and bound to the volume (class, modes and size copied from it),
   waits for it to bind, then releases and deletes the work claim (see
   [Releasing the work claim](#releasing-the-work-claim)). A rerun resumes after the move (the
   work claim may then read `Lost`; the volume's claim reference identifies
   the move) or after the claim was created, and is idempotent once sealed. It then collects old objects (below).
6. **Wait.** The verifier polls every 5 seconds for the sealed claim,
   renewing its verification claim. It stops when the claim is sealed, when
   the run failed or no longer exists, or when the wait ends. A run that
   succeeded without sealing (it yielded as `busy`) does not end the wait.
   The wait is the configured `--dependency-overlay-wait` (default 1200
   seconds, at most 1800: one run is bounded to 900 seconds, plus its wait
   for the CI fetch pod), and never
   so long that the runs' own deadline plus two minutes would outlive the
   command. Without a sealed overlay the candidate runs without one: a
   release missing from the base cache fails offline, and the candidate run
   stops with `candidate-dependencies-unavailable` or is refused as
   `candidate-failed` (see above). That is the safe side; no stop is added
   before the runs.

### Trust and least privilege

- **Only the resolver writes overlays.** `ai-sdlc-ci-overlay-sealer`
  (ServiceAccount in `ai-sdlc-ci`, no token by default) is the only identity
  that can create overlay claims, and only the overlay pipeline's prepare and
  seal tasks may run as it, with a token (catalog admission). Those tasks
  mount no workspace and run no Maven or repository code: their inputs are
  the key and the claim settings.
- **RBAC (chart, `templates/dependency-overlay.yaml`):**

  | Identity | Where | Verbs |
  |---|---|---|
  | `ai-sdlc-ci-overlay-sealer` | cluster | `persistentvolumes`: `get`, `patch` |
  | `ai-sdlc-ci-overlay-sealer` | `ai-sdlc-ci` | `persistentvolumeclaims`: `get`, `list`, `create`, `delete`; `pipelineruns`: `list`, `delete`; `pods`: `list`, `delete` |
  | `ai-sdlc-ci-overlay-sealer` | `ai-sdlc-verifiers` | `persistentvolumeclaims`: `get`, `list`, `create`, `delete` |
  | `ai-sdlc-verification-controller` | `ai-sdlc-ci` | `pipelineruns`: `create`, `get` |

  No identity gains `update`, `get` or `create` on pods, ConfigMaps, Secrets
  or network policies; the pod verbs serve only
  [releasing the work claim](#releasing-the-work-claim), bounded by
  `ai-sdlc-ci-overlay-sealer-pods`. The verifier's Role in
  `ai-sdlc-verifiers` is unchanged (it still only reads claims).
- **Admission (`files/dependency-overlay-policies.yaml`).** RBAC cannot bound
  names or contents, so ValidatingAdmissionPolicies do:
  - `ai-sdlc-verifier-dependency-overlay-runs`: the verifier's overlay runs
    (`ai-sdlc-verifier-pipelineruns` admits only the enabled dependency
    pipelines' runs from it) are named from their key, with exactly the key, the
    coordinates and the installation's size, class and access mode, its own
    key's work claim and the `ai-sdlc-maven-settings` ConfigMap, and the
    sealer account on prepare and seal only, with nothing else overridden.
  - `ai-sdlc-ci-overlay-sealer-claims`: the sealer creates only
    `deps-overlay-<key>` claims annotated with their key, without a data
    source or selector, always with the installation's size and access mode
    and a non-empty class (the configured one; with none configured, the
    default class the API server assigns, which admission cannot tell from
    an explicit one). In `ai-sdlc-ci` the claim is labelled `resolving` and
    dynamically provisioned (no volume name). In `ai-sdlc-verifiers` it is
    labelled `sealed` and names a dynamically provisioned volume
    (`pvc-<UID>`), never an arbitrary one. It never updates a claim,
    and deletes only `deps-overlay-*` claims (never a `deps-<key>` cache).
  - `ai-sdlc-ci-overlay-sealer-volumes`: a volume update applies only to a
    dynamically provisioned volume (`pvc-<UID>` with the
    `pv.kubernetes.io/provisioned-by` annotation) and only moves the claim
    reference from `ai-sdlc-ci/deps-overlay-<key>` to the same name in
    `ai-sdlc-verifiers`, without a UID; every other spec field and the
    metadata stay unchanged. So the sealer cannot capture a cache, a source
    checkout or any other volume.
  - `ai-sdlc-ci-overlay-sealer-runs`: it deletes only finished overlay runs.
  - `ai-sdlc-ci-overlay-sealer-pods`: it deletes only finished (`Succeeded`
    or `Failed`) pods of the overlay pipeline's `resolve` task that mount a
    `deps-overlay-<64 hex>` claim: never a running pod, a sealer or checkout
    pod, or another pipeline's pod.
  - The catalog's `ai-sdlc-ci-pipelineruns` checks, for everyone: only
    cluster administrators and the verifier may run the overlay pipeline; the
    key, its own work claim and 1-32 release coordinates (the grammar of
    `project.ValidOverlayArtifactsParam`); at most one
    `platform-dependencies`, counted over every occurrence, each occurrence
    valid (the grammar of `project.ValidPlatformDependenciesParam`); the
    sealer account only on its
    prepare and seal tasks. The chart's
    `ai-sdlc-verifier-dependency-overlay-runs` admits the verifier's runs with
    exactly the five parameters, or six with `platform-dependencies`.
- **Network.** With the in-cluster manager, resolve reaches only the manager
  pods on TCP 8081 (the catalog's `ai-sdlc-ci-repository-manager` policy),
  with no DNS. With `--repository-manager-url`, the installer's
  `ai-sdlc-ci-repository-manager-external` policy applies instead: cluster DNS
  and the manager URL's port on the `--repository-manager-egress-cidr`
  networks (by default any public address). NetworkPolicy cannot match a host
  name, so narrow those networks to the manager's addresses; the settings
  file only names the manager, and the task passes no other repository. prepare and seal (label
  `ai-sdlc.io/ci-egress: kube-api`) reach only the API server addresses
  (`ai-sdlc-ci-kube-api`, rendered from `candidate.apiServerCIDRs`). The
  verifier namespace keeps its single deny-all policy.
- **Validated inputs only.** The coordinates come from the dependency
  version changes the verifier itself computed between the base and the
  candidate POMs, each of which is only a version update, and are checked
  three times (verifier, admission, task). A candidate cannot name a
  repository, a plugin, a file or an option. The dependency list of a BOM or
  platform move holds coordinates only, checked by the verifier, admission
  and the task with the same grammar; the task writes the POMs it resolves
  itself, so nothing of the candidate's build runs online.
- **Read-only use.** The candidate run attaches the sealed claim read-only
  and mounts it read-only; baseline and cross runs never see it. Nothing in
  `ai-sdlc-verifiers` can write a sealed volume.
- **Limits.** A BOM update resolves the candidate's dependencies under the
  new BOM (the dependency list above) only when one changed POM moves a BOM
  and its list can be built; otherwise it
  resolves the BOM's POM, not every version it manages, and a managed
  version that moved and is missing from the base cache fails the candidate
  offline. For a literal dependency update, a `dependencyManagement` version
  in the candidate project can select a transitive version other than the
  one `dependency:get` resolved from the artifact's own POM; if that version
  is not in the base cache either, the candidate fails offline. Both fail on
  the safe side.

### Collection

After each seal, the sealer deletes, at most 32 objects per run, each with
its listed UID as a precondition (a newer object of the same name is left
alone):

- sealed overlays in `ai-sdlc-verifiers` beyond the 16 newest (the one just
  sealed always counts and is kept) or older than 7 days;
- work claims in `ai-sdlc-ci` labelled `resolving` older than 7 days (failed
  attempts nobody retried);
- finished overlay runs completed more than an hour ago (with their
  TaskRuns and remaining pods).

An overlay in use by a running candidate pod stays until the pod ends
(Kubernetes claim protection). A collected overlay is resolved again by the
next verification that needs it.

### Releasing the work claim

Kubernetes claim protection (the `kubernetes.io/pvc-protection` finalizer)
keeps a deleted claim while any pod names it in its volumes, including a
finished (`Completed`) pod. After seal moved the volume, the run's finished
resolve pod (cache: fill pods) still named the work claim, so the deleted
work claim stayed `Terminating` until the run was collected, more than an
hour later (70 to 79 minutes in two live runs,
[#1066](https://github.com/os-santiago/ai-sdlc/issues/1066)), and a new
fill of the same key could not prepare a claim of that name.

So seal, after the sealed claim bound and before deleting the work claim,
lists the pipeline's pods (label `tekton.dev/pipeline`, in pages of 20
following `metadata.continue`, at most 2000 pods) and deletes each
finished pod of its claim-mounting tasks that names the work claim, with the
pod's UID as a precondition. Only pods: the TaskRuns keep their status and
results (the verifier reads the run, never pod logs), and deleting a TaskRun
of the still running PipelineRun could make Tekton run it again.

The resolve (fill) pod logs disappear at seal: `kubectl logs` and the
Tekton dashboard can no longer show them once seal ran. The TaskRun status
and results stay (each step's exit code and termination reason, and the
fill's result), until the run is collected an hour later. To keep a fill's
log for an investigation, read it while the run is still before its seal
task (for example `kubectl -n ai-sdlc-ci logs -f <fill pod> --all-containers`).

A claim-mounting pod may still be running when seal starts. Tekton starts
seal once the fill's steps ended, but stops the pod's service sidecars
(the browser fills' browser and database) only afterwards, so the pod reads
`Running` for up to about half a minute and then `Failed` or `Succeeded`
(live 2026-12-08: steps ended 12:04:31, seal started 12:04:32, the
`fill-2-browser` pod turned `Failed` at 12:05:03). The admission policy only
admits deleting finished pods, so seal treats such a pod of its pipeline's
claim-mounting tasks that names the work claim as pending: it lists again
every 3 seconds, for at most 90 seconds, and deletes the pod (with its UID
precondition) once it finished. A pod still running after 90 seconds is
left alone and logged (`Still running after 90 seconds, left for a later
prepare: <pod>`); seal still seals and deletes the work claim, which then
goes when that pod ends and the next prepare of the key releases it (see
below), or when the run is collected. Seal waits at most 120 seconds for the
sealed claim to bind and these 90 seconds, well within the pipeline timeouts
(15 minutes for an overlay run, 60 for a cache run).

The release is best effort: where the pod verbs are refused (HTTP 403, for
example a catalog applied before the chart that grants them), or the pod
listing fails (another HTTP status, a lost connection or an unreadable
response), seal still seals, logs the failure, and the work claim goes when
the run is collected, as before. A pod deletion that fails is logged and the
other pods are still released.

prepare, when it finds its key's work claim `Terminating` (a work claim left
by a seal from before this change, or one whose release was refused),
releases the finished pods that name it the same way. When the sealed claim
of the key exists it then ends as `sealed` at once (nothing needs the work
claim). Otherwise it polls every 2 seconds for up to 300 seconds until the
claim is gone, releasing again on every poll (a pod that finished meanwhile
goes at once), and creates a fresh one. A claim still held after that (a pod that is not finished names it)
fails prepare with `the work claim deps-...-<key> is still being deleted
after 300 seconds: a pod still references it`, never by reusing a claim that
is being deleted. A later run of the key prepares again.

RBAC cannot select pods by label, so the sealers' `pods: list` reads every
pod in `ai-sdlc-ci` (specs and status; no Secret data, which pods only
reference); `pods: delete` is bounded by the `-pods` admission policies
above, evaluated with CEL in
`internal/podtransport/dependency_overlay_cel_test.go` and
`dependency_cache_cel_test.go`.

### Storage

The work claim is `ReadWriteOnce` on the default class, or the shared
`ReadWriteMany` class `ai-sdlc-shared` on a kind cluster created with
`--workers --shared-storage`, with `--dependency-overlay-size` (default
2Gi). The node placement rules of [caches](#3-ai-sdlc-verification-with-a-sealed-cache)
apply: with node-local ReadWriteOnce storage, the resolve pod's node binds the
volume, and Tekton's default pod template places CI pods on the CI worker
with the base cache.

### Deployment impact

In place: re-run the same `./install.sh local` command with
`--dependency-overlay` added. The installer applies the Tekton catalog (with
the two new Tasks, the pipeline and the admission rules) before the chart,
and the chart adds the sealer account, its RBAC, the admission policies and
the verifier's settings, which restarts the verifier pod (its environment
changes). No cluster recreation and no data migration. A verifier image that
predates this change ignores the setting and keeps the read-only overlay
check.

Releasing the work claim (#1066) on an installation that already runs
overlays or cache automation: re-run the same `./install.sh local` command.
It updates the `dependency-overlay-claim` Task and adds the sealers'
`pods: list, delete` rule and the `ai-sdlc-ci-overlay-sealer-pods` and
`ai-sdlc-ci-cache-sealer-pods` admission policies. No verifier or data
change. Between the catalog and the chart update, a seal that cannot delete
the pods logs HTTP 403 and seals as before. A work claim already stuck
`Terminating` is released by the next run of its key (its prepare releases
the finished pods, whether or not the key is sealed), or by hand:
`kubectl -n ai-sdlc-ci delete pod -l tekton.dev/pipelineRun=<run>` for the
finished run that names it.

## Measurements (os-santiago/quarkus-super-heroes, rest-villains)

Image `maven:3.9-eclipse-temurin-25` (Maven 3.9.16). Kind and podman, 2026-11-27:

| Step | Result |
|---|---|
| Fill an empty cache through the proxy only (direct egress refused) | 554 MB; `mvn test -Dmaven.test.failure.ignore=true` resolves the Surefire JUnit Platform provider. `test -Dtest=NoSuchTest` and `dependency:go-offline` do not |
| Sealed hand-over to `ai-sdlc-verifiers` | Bound, `sealed`; a write from the test pod is refused |
| Offline test run, read-only tail, PostgreSQL sidecar, deny-all | 75 tests, 1 error (the Playwright UI test downloads a browser; see [browser UI tests](project-manifest-installation.md#optional-browser-ui-tests-playwright)), 0 bytes written to the local repository |
| npm (ui-super-heroes webui, 1397 packages) | `npm ci --offline --ignore-scripts` from a read-only cache, then `react-scripts test`: 35/35 passed with no network |
| npm lockfile update through the proxy | `npm update <pkg> --package-lock-only --ignore-scripts` exits 0 and writes no `node_modules` |

Integration tests offline (podman, 2026-12-15, both modules of `main`
`c70eb40`): an empty flat cache filled by the extracted maven step of
`maven-dependencies` (`no-tests`), in the Maven image and then the
verification image as the verifier's fill pipeline runs it, held everything
`mvn -o ... -f <module>/pom.xml verify` needs: Failsafe and its JUnit
Platform provider, the packaged Quarkus application, and the
`@QuarkusIntegrationTest` launcher (140 + 25 and 129 + 25 tests passed, 0
bytes written to the local repository). An existing sealed cache therefore
serves a manifest that moves from `test` to `verify`; the key does not
include the command. See
[required CI tests](project-manifest-installation.md#run-the-tests-of-the-required-ci-check-integration-tests).

## Security analysis

- **Candidate code never has network.** Verification pods are still
  `network=none` (sandbox RuntimeClass) in a namespace with exactly one
  deny-all policy, checked before every effect. Test tasks match only the
  CI default deny.
- **Only reviewed base code runs with network, and only towards the proxy.**
  The proxy is not the open internet, but it is not a data diode either:
  code that runs in a dependency task can still encode data in request paths
  (one GET per artifact-shaped path, which the upstream logs), within the
  path allowlist when one is set. Bodies, query strings and client headers
  are not forwarded. This is why only reviewed base code runs there.
  - A cache fill runs the base revision's build. The Tekton run tool accepts a
    warm run only on the current base-branch head; its default `verify`
    resolution runs the module's tests. The delivery controller's refresh,
    and `dependency_cache_install.py refresh`, use the `no-tests` resolution:
    the test phase is skipped by default (a POM can override it), and
    whatever the merged build binds to compile and package runs, which can
    include repository code (build plugins and extensions such as exec,
    antrun or Quinoa, Quarkus augmentation, reactor-built annotation
    processors). It runs outside the sandbox (the sandbox runtime class has
    no network) with egress to the repository manager only, write access to
    the cache and, when configured, the external reader credential in its
    environment. The boundary is that POMs are key files: a candidate can
    only bump release versions of declared dependencies in them. The controller fills only
    the merge commit of a merged record it verified again at claim time,
    with the module's reviewed services and Maven arguments (its admission
    policy pins them and the `no-tests` mode).
  - Key files are harness, so a candidate that changes the build or
    dependency definition is refused before its cache could matter. The one
    exception, a dependency version update, adds no code to verification
    (candidate runs stay offline on read-only volumes). Once merged, though,
    the new releases are fetched through the manager by the refresh, and a
    new release of a dependency that acts at build time (an annotation
    processor, a Quarkus extension's deployment artifact) runs in that fill.
    Only releases (the manager refuses snapshots) of artifacts the base
    already declares can be selected, after verification and review.
- **The cache cannot be poisoned by a candidate.**
  - ai-sdlc runs attach the sealed claim read-only and mount it read-only.
  - Maven writes to a pod-local head, and npm reads the cache only.
  - A sealed volume is never writable from the namespace that holds it.
- **One audited egress point.**
  - The proxy is the namespace's only pod with egress, to DNS and public
    HTTPS.
  - nginx sends requests only to the configured hosts, with TLS
    verification. A request cannot choose the host.
  - Methods are limited to `GET`, and optional allowlists narrow the paths.
- **Integrity.**
  - npm verifies every tarball against the lockfile's `integrity` hash, which
    the reviewed lockfile pins.
  - Maven's strict checksums (`-C`) compare each file with the `.sha1` or
    `.sha512` file served by the same upstream through the same proxy. That
    detects corruption in transit or in the cache, not a malicious upstream,
    and nothing pins Maven artifacts the way a lockfile does.
  - Cached artifacts are immutable, so a later upstream change is not
    served.
  - The proxy does not verify checksums or PGP signatures itself; neither do
    Maven or npm verify signatures by default.
- **No credentials anywhere.** The proxy uses anonymous upstream access.
  The dependency tasks and the seal tool use no tokens. `seal` (and
  `refresh`) needs an administrator's kubeconfig, used locally. One
  exception: with an external repository manager and a reader credential
  (accepted only together with `--repository-manager-egress-cidr`), the
  repository-manager mode of `maven-dependencies` sets that read-only
  credential in the maven step's environment from its Secret. Anything the
  build runs can read it: in the `no-tests` resolution what is bound to
  compile and package (which can include repository code), and in the
  `verify` resolution (operator fills) the tests too. The step's egress reaches
  only the manager's networks, and the credential can only read.
- **Disclosure.** Upstream registries see which artifacts the installation
  downloads. With `npm.audit`, the npm registry also receives the audited
  lockfile's package names and versions.

## Dependency updates (for example vulnerability fixes)

A model never hand-edits a lockfile: integrity hashes make that impossible to
review and easy to get wrong. The flow is:

1. **The trusted update step: `npm-lock-update`.** It is a Tekton Task, not
   a generator tool. The adapter starts it after generation or instead of it
   for a dependency-only issue.
   - It runs `npm update <names> --package-lock-only --ignore-scripts` or
     `npm audit fix --package-lock-only --ignore-scripts`, through the proxy
     only.
   - No package code runs, and no `node_modules` is written.
   - Its inputs from the issue are package names (and optional exact
     versions). Each name is validated against the base lockfile.
   - It publishes the bounded change and the diff digest. The adapter makes
     exactly that diff (`package.json`, `package-lock.json`) the candidate.
   - For Maven, the equivalent is a `<version>`-only change to a `pom.xml`,
     or a change to the version property that a dependency reads.
2. **Verification of such a candidate.** For Maven, this is implemented as
   described in [dependency version updates](#dependency-version-updates): a
   `pom.xml` change limited to `<version>` updates of declared dependencies,
   or to the value of a property that only those versions read, is accepted, and the new releases come from a sealed, per-candidate
   overlay ([candidate overlays](#candidate-overlays) fills it). Any other change to a key file stays
   `harness-changed`. npm key files (`package.json`, `package-lock.json`) are
   still refused as `harness-changed`. They are verified by the Tekton test
   tasks instead. A safe npm design would accept a lockfile only when it is
   byte-identical to the recorded output of the trusted update step, and
   fill a candidate-scoped cache with `npm ci --ignore-scripts`.

## Maintainer decisions

1. **nginx instead of Sonatype Nexus.** nginx (about 55 MB, 64 MiB of
   memory) serves both ecosystems with a static, reviewed configuration and
   no credentials. Nexus needs about 2–4 GiB of memory. Creating its npm
   proxy repository needs the administrator password through its REST API.
   Recent Nexus Community Edition releases also have usage limits. Nexus
   adds a UI, component search, repository health checks and per-repository
   policies. The proxy stays the minimal cache. Nexus is now available as a
   separate, optional [repository manager](repository-manager.md) for the
   dependency-upgrade stages (2 GiB, release-only policy, read-only
   consumers), and it does not replace the proxy.
2. **The hand-over needs a cluster-scoped privilege** (patching a
   PersistentVolume). `seal` and `refresh` use an administrator's
   kubeconfig; the automated form (`--dependency-cache-auto`) uses a
   dedicated sealer identity with `persistentvolumes: patch` restricted by
   admission policies, never a CI runner account (see
   [automated refresh and seal](#automated-refresh-and-seal)).
   ReadWriteMany storage, or verification moving into Tekton test tasks,
   would remove the hand-over altogether.
3. **DNS-free tasks.** Dependency tasks get the proxy's cluster IP, so they
   need no DNS egress (DNS is a covert channel). The adapter must resolve the
   Service before creating the run.
4. **`npm.audit` defaults to off,** because it discloses the dependency set
   to the registry. Enable it for `npm audit fix`.
5. **The Playwright UI test in rest-villains** downloads a browser at run
   time. Exclude it offline or use an image with the browser.

## Remaining work

- Switching `maven-dependencies`, `npm-lock-update` and `dependency-audit`
  from the `fetch` label to `ai-sdlc.io/ci-egress: dependency-proxy` when the
  proxy is installed (the catalog already ships the policy above).
- A CI cache refresh for merges made outside ai-sdlc, and pre-warming the
  verifier base cache right after a merge. The CI cache refresh of ai-sdlc
  merges is automated (delivery controller), and the verifier base cache is
  filled, sealed and collected on demand with `--dependency-cache-auto`
  ([automated refresh and seal](#automated-refresh-and-seal)), or with the
  one-command `refresh`.
- Verification of npm dependency-update candidates.
- The generator's `build_test` tool and delivery (`maven-image`) read only
  the base cache: a dependency update's new releases reach them after the
  base refresh (the delivery controller's, before `maven-image`). Mounting the
  candidate's overlay as an extra read-only tail in `build_test` is a
  follow-up.
- The overlay stage reads an external repository manager anonymously; an
  authenticated external manager is a follow-up.
- An npm shared cache claim for Tekton test tasks, filled by
  `npm ci --ignore-scripts` on the base revision.
