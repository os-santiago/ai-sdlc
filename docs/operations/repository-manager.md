# Repository manager

A repository manager is the single controlled egress from the cluster to
Maven Central, and the cache of everything it fetched. Trusted dependency
stages read artifacts only through it; candidate code never reaches it or any
other network. This is step 1 of
[epic #1035](https://github.com/os-santiago/ai-sdlc/issues/1035)
(dependency-upgrade remediation through a repository manager). Its first
consumer is the base-cache refresh (step 4): with a manager installed,
`maven-dependencies` resolves through it only, the delivery controller
refreshes the CI cache after a merge that changed dependency key files, and
`tools/dependency_cache_install.py refresh` fills and seals the verifier
cache ([dependency cache](dependency-cache.md#refreshing-after-a-merge)).

Two exclusive installer choices, with `plan` and `local`:

| Option | What runs | Consumers reach |
|---|---|---|
| `--repository-manager nexus --repository-manager-accept-terms` | Sonatype Nexus Repository Community Edition in `ai-sdlc-dependencies` | `http://<cluster IP>:8081/repository/maven-public/` |
| `--repository-manager-url https://.../` | nothing in the cluster: an existing Nexus or Artifactory | the given Maven group URL |

Omitting both options on a later install removes what an earlier one created:
the in-cluster manager, its data claim (the cache is lost), its admin Secret,
and the consumer contract below.

## Architecture

```text
 ai-sdlc-ci                          ai-sdlc-dependencies               internet
 trusted dependency stage  --8081--> repository-manager pod  --443-->  repo.maven.apache.org
 (label ai-sdlc.io/ci-egress:        nexus + provisioner                (the only upstream)
  repository-manager)                maven-public -> maven-central
 candidate code (build-test,  X      (deny-all otherwise)
 verification): no network
```

- **One egress point.** Only the repository manager pod may leave the
  cluster: DNS, and TCP 443 to public addresses (or to
  `--repository-manager-egress-cidr` networks). Nexus fetches only from its
  configured remote, so no consumer can choose another host.
- **Caching.** Released artifacts are stored once and never re-fetched
  (`contentMaxAge` -1). `maven-metadata.xml` and "not found" answers are
  re-checked after 60 and 10 minutes, so a newly published release becomes
  visible to the next resolution.
- **Releases only.** The `maven-central` proxy has `versionPolicy: RELEASE`
  and `layoutPolicy: STRICT`: a SNAPSHOT or malformed path is refused,
  never fetched.
- **Read-only consumers.** The `maven-public` group, whose only member is
  `maven-central`, is readable anonymously. The anonymous user holds a
  single role, `ai-sdlc-consumer`, with browse and read of `maven-public`
  and nothing else. Nobody can deploy, delete or administer without the
  admin credential, and the group and proxy repositories accept no uploads.
- **Candidate code stays offline.** Nothing in this change gives a network
  path to `maven-build-test`, verification pods or any task that runs
  candidate code. Only a pod labelled `ai-sdlc.io/ci-egress:
  repository-manager` in `ai-sdlc-ci` reaches the manager, and only trusted
  dependency stages may carry that label: the
  [candidate overlay](dependency-cache.md#candidate-overlays) resolution
  task, whose only inputs are release coordinates, and the base-revision
  cache fill `maven-dependencies` (and its `-browser` variant), which the
  installer applies with it when a manager is selected.

## The in-cluster manager

```bash
./install.sh local ... --repository-manager nexus --repository-manager-accept-terms
```

### Terms

Nexus Repository Community Edition requires accepting its end-user license
agreement and acknowledging its mandatory usage telemetry. The provisioner
accepts both through the REST API only when the operator passed
`--repository-manager-accept-terms`. Without it the installer refuses the
selection, and the provisioner refuses to accept on its own. Review the
terms first. Telemetry goes to Sonatype over HTTPS. The default egress rule
(public addresses on 443) permits it. Narrowing `--repository-manager-egress-cidr`
to the upstream's networks blocks it; check the terms before doing so.

### Objects

The chart renders these from `repositoryManager` values; the installer sets
`enabled`, `acceptTerms`, the memory values and `upstreamCIDRs`:

| Object | Purpose |
|---|---|
| Namespace `ai-sdlc-dependencies`, NetworkPolicy `deny-all` | Shared with the [dependency proxy](dependency-cache.md); exist while either is enabled |
| NetworkPolicy `repository-manager` | Ingress: only `ai-sdlc-ci` pods labelled `ai-sdlc.io/ci-egress: repository-manager`, TCP 8081. Egress: cluster DNS, and TCP 443 to public addresses or `upstreamCIDRs` |
| Deployment `repository-manager` | Nexus 3.99.0 and the `provisioner` sidecar, one replica, `Recreate` |
| Service `repository-manager` | ClusterIP, port 8081 |
| PersistentVolumeClaim `repository-manager-data` | `/nexus-data`: the embedded database and the `default` file blob store (`storageSize`, 20Gi) |
| ConfigMap `repository-manager-provision` | The provisioning script (`files/repository-manager-provision.py`) and its desired configuration; no credential |
| Secret `repository-manager-admin` (installer) | The admin password; see [Secret contract](helm-chart-secret-contract.md) |

Values (`runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/values.yaml`):

| Value | Default | Meaning |
|---|---|---|
| `image` | `sonatype/nexus3@sha256:88b5…` (3.99.0) | Nexus, pinned by index digest |
| `provisionerImage` | `python@sha256:5862…` (3.14.10-alpine3.24) | The sidecar's interpreter, pinned by index digest |
| `clientNamespace` | `ai-sdlc-ci` | Namespace whose labelled pods may connect |
| `upstreamURL` | `https://repo.maven.apache.org/maven2/` | The `maven-central` proxy remote (HTTPS, ending in `/`) |
| `upstreamCIDRs` | `[]` | IPv4 networks for TCP 443; empty means public addresses |
| `contentMaxAgeMinutes`, `metadataMaxAgeMinutes`, `negativeCacheMinutes` | `-1`, `60`, `10` | Cache ages |
| `acceptTerms` | `false` | The operator's acceptance (above) |
| `heapMiB`, `directMemoryMiB`, `memoryMiB` | `768`, `512`, `2048` | JVM heap, direct memory, and the container's memory request and limit |
| `storageSize`, `storageClass`, `accessMode` | `20Gi`, `storage.storageClass` or the default class, `ReadWriteOnce` | The data claim ([storage classes](storage.md)) |

### Image approval

Third-party images in this chart are pinned by digest in `values.yaml`, and the
schema and template refuse anything else (the same path as the dependency
proxy's nginx image and the bundled PostgreSQL image). There is no separate
allowlist: the reviewed values change is the approval. The two new pins are
the multi-architecture index digests of `sonatype/nexus3:3.99.0` and
`python:3.14.10-alpine3.24`, as published on Docker Hub on 2026-12-07. To upgrade,
replace the digest in `values.yaml` and its comment, and run the chart tests.

### Resources and budgets

Nexus runs with a fixed JVM: `-Xms768m -Xmx768m -XX:MaxDirectMemorySize=512m
-XX:ActiveProcessorCount=2`. The container requests and is limited to
2048 MiB, and up to 2 CPUs (250m requested). The sidecar is limited to
64 MiB and 200m. Measured with the pinned image, read-only root file system
and these settings on 2026-12-07: about 1.2 GB resident and 115 threads when
idle, writable about 30 seconds after start on an empty data directory.

The installer refuses before any effect:

- **Memory.** The host (`/proc/meminfo`) must have at least the minimum node
  memory (2 GiB) plus 2112 MiB. On a single-node kind cluster with
  `--node-memory`, the node cap must hold the same; with `--workers` the
  manager runs on the uncapped control plane. On `local`, before creating
  anything for it, some untainted node must have 2112 MiB of allocatable
  memory not reserved by other pods' requests (the scheduler's view).
- **Pids.** The manager counts as one service pod at the kubelet
  `podPidsLimit` (768) in the [pid budget](kind-node-resources.md): on the
  single node, or on the control plane when there are workers.

### Provisioning

The pod mounts its admin Secret, so the installer creates, before the chart:

1. the namespace, if it does not exist, with the chart's labels and this
   release's Helm ownership metadata, so Helm adopts it;
2. the Secret `repository-manager-admin` (`password`, 43 random URL-safe
   characters), with `kubectl create`, never `apply`, so the value never
   lands in an annotation. An existing Secret is kept only if it carries
   this installation's cluster UID; it is inspected by type, owner and key
   names only, never decoded.

The `provisioner` sidecar then reconciles over the pod's loopback, every ten
minutes and after every restart. Each step reads the current state and writes
only what differs:

1. **Admin password.** If the Secret's password is not active yet, it logs in
   with the first boot's generated password (`/nexus-data/admin.password`,
   mounted read-only into the sidecar) and changes it to the Secret's. Nexus
   then deletes that file. Neither password is ever printed. If neither works
   (the Secret was deleted and recreated), the sidecar says so. Restore the
   Secret, or delete the `repository-manager-data` claim to start over (the
   cache is lost).
2. **Terms:** accepted only with `acceptTerms` (above).
3. **Blob store** `default` (file).
4. **Repositories:** `maven-central` (proxy) and `maven-public` (group).
   Nexus starts with `-Dnexus.skipDefaultRepositories=true`, so these are the
   only repositories.
5. **Access:** the `ai-sdlc-consumer` role, the anonymous user's roles, and
   anonymous access enabled.

The sidecar's readiness probe checks a marker written after the first
complete pass. The pod, and so the Service, is ready only once the
configuration is in place, and `helm --wait` waits for it. A later failed
pass keeps the marker (consumers keep a configuration that was complete) and
logs the failing step as `METHOD path returned HTTP status`, never a body.

### Security model

- Nexus and the sidecar run as non-root (UID 200, or the namespace range on
  OpenShift), with a read-only root file system, no capabilities, no
  privilege escalation, `RuntimeDefault` seccomp, and no service account
  token.
- The admin Secret is mounted only into the sidecar (mode 0440). The Nexus
  container, consumers and the chart's values never see it. Inspect it only
  through the Kubernetes API with your own authority.
- The default deny and the `repository-manager` policy are the only traffic
  rules in the namespace. NetworkPolicy cannot match host names, so the
  upstream host is bound by the Nexus configuration and the 443 rule by
  address. Use `--repository-manager-egress-cidr` to pin the upstream's
  networks.
- Repository content gets no new trust from this component. The proxy
  checks transport security and layout. What a stage may do with the
  artifacts is decided by the later steps of the epic.

## An existing Nexus or Artifactory

```bash
./install.sh local ... --repository-manager-url https://nexus.example.com/repository/maven-public/ \
  [--repository-manager-credential-file reader.txt] [--repository-manager-egress-cidr 10.20.0.0/16]
```

- The URL is the Maven group (or virtual repository) consumers read:
  `https://`, a DNS name or IPv4 address, an optional port, a path ending in
  `/`, and no credentials, query or fragment.
- The optional credential file holds one `username:password` line (an
  Artifactory token can be the password). It requires
  `--repository-manager-egress-cidr`. It becomes the installer-owned
  Secret `ai-sdlc-repository-manager-credential` (`username`, `password`)
  in `ai-sdlc-ci`, replaced from the file on every install, and deleted when
  a later install omits the file. It is never printed and never written to a
  ConfigMap.
- The installer applies the NetworkPolicy
  `ai-sdlc-ci-repository-manager-external` in `ai-sdlc-ci`. Pods labelled
  `ai-sdlc.io/ci-egress: repository-manager` may use cluster DNS, and the
  URL's port on the given `--repository-manager-egress-cidr` networks
  (private networks allowed; never loopback, link-local or multicast) or, by
  default, on public addresses.
- Configure the external manager the same way: a release-only proxy of
  Maven Central behind a group, and a read-only account for ai-sdlc.
- On OpenShift, `./install.sh openshift up` takes the same choice from
  `install.repositoryManager` with `"mode": "external"`, `url`, and the
  optional `credentialFile` and `egressCIDRs`
  ([openshift.md](openshift.md#quick-start-one-command)).

## Consumer contract

After the chart and Tekton CI, the installer publishes, in `ai-sdlc-ci`:

- ConfigMap `ai-sdlc-maven-settings`:
  - `settings.xml`: a Maven settings file with one mirror,
    `ai-sdlc-repository-manager`, `mirrorOf *`, pointing at the group URL.
    With an external credential, it also has a matching `<server>` entry
    that reads `${env.AI_SDLC_REPOSITORY_MANAGER_USERNAME}` and
    `${env.AI_SDLC_REPOSITORY_MANAGER_PASSWORD}`, which the trusted stage
    sets from the credential Secret.
  - `url`: the group URL. For the in-cluster manager this is the Service's
    cluster IP, `http://<cluster IP>:8081/repository/maven-public/`, so
    consumers need no DNS egress.
  - `mode` (`nexus` or `external`), and `consumer-label`.
- The label `ai-sdlc.io/ci-egress: repository-manager`. The catalog's
  NetworkPolicy `ai-sdlc-ci-repository-manager`
  (`runtime/k8s/deploy/tekton-ci/ci/network-policy.yaml`) gives such pods the
  in-cluster manager pods on TCP 8081 as their only egress. The external
  manager has its own policy (above).

A trusted stage mounts the ConfigMap and runs
`mvn -s /path/settings.xml ...`. If `ai-sdlc-ci` does not exist yet (no
`--tekton-ci`), the installation report says the contract was not published.
The next install with Tekton CI publishes it.

**`maven-dependencies`.** The Tekton CI installer applies the Task with the
consumer label instead of `fetch`, the ConfigMap's `settings.xml` mounted
read-only at `/etc/ai-sdlc/repository-manager/` in the maven step, and
`MAVEN_SETTINGS_FILE` pointing at it. With an external credential the maven
step also reads `AI_SDLC_REPOSITORY_MANAGER_USERNAME` and `_PASSWORD` from
the credential Secret (`secretKeyRef`, optional); the installer accepts
`--repository-manager-credential-file` only together with
`--repository-manager-egress-cidr`, so a step holding the credential never
reaches every public address on the manager's port. The delivery
controller's dependency refresh likewise turns on only with the in-cluster
manager or a pinned external one. The Tekton report shows
`mavenDependencies.egress: repository-manager` and the applied Task digest.

**`maven-update`** (the deterministic Maven update, #1570) and
**`maven-dependency-disposition`** (the dependency listing for no-change
dispositions, #1732) carry the consumer label as committed and bind the
ConfigMap as their `maven-settings` workspace. They read no credential, so an
external manager that requires one cannot serve them ([Tekton CI](tekton-ci.md)).
The Task follows the selection of the install that applies Tekton CI
(`--tekton-ci`, or `--delivery`/generator tools): add or remove the
repository manager options together with `--tekton-ci`.

## Relation to the dependency proxy

The [nginx dependency proxy](dependency-cache.md) (`--dependency-proxy`) stays
as it is, and both can be installed together in the same namespace. The proxy
is a minimal static cache, 64 MiB, Maven and npm, with no credential and no
API. The repository manager adds what dependency upgrades need: release-only
policy, metadata refresh, a group consumers can treat like an enterprise
Nexus or Artifactory, and a drop-in path to the customer's own manager. The
existing proxy-based tasks keep their `dependency-proxy` label. Stages built
for the epic use the repository manager.

## Upgrades on an existing cluster

The option is additive and in place: re-run the same `./install.sh local`
command with the options added (with `--tekton-ci`, so the dependency Task
switches to the manager; with `--delivery`, the controller's dependency
refresh turns on and its Deployment rolls once). The chart creates the manager next to the
running runtime. No cluster recreation is needed. With `--node-memory` or a
memory-constrained host, the budget checks above decide whether it fits.
To remove it, re-run without the options.

## Verification

- Installer and rendering:
  `python3 -m unittest discover -s tools -p 'test_*install*.py'`
  (`test_repository_manager_install.py`), and `test_helm.py`,
  `test_helm_chart_secret_contract.py`, `test_tekton_ci_pipeline.py`.
- The provisioning script is tested against a fake of the Nexus 3.99 REST
  API: first boot, a second pass with no writes, drift correction, terms
  refusal, a lost Secret, and no password in any output.
- The dependency Task's repository-manager mode:
  `test_tekton_ci_pipeline.py` (rewrite and script) and
  `test_tekton_ci_install.py`.
- Not verified yet: a live installation in a kind cluster (provisioning
  against the real API with the terms accepted, consumer resolution through
  the cluster IP, a live fill through the manager).
