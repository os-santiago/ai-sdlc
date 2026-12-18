# kind node resources

A kind node is a container on the host, and its own cgroup limits bound
everything that runs in the cluster. The local installer (`./install.sh local`
and `./install.sh sandbox` on the kind platform) sets those limits right after
it creates the cluster and reconciles them on every later run.

## Options

| Option | Default | Effect |
| --- | --- | --- |
| `--node-pids-limit N` | 8192, or a quarter of the host's `kernel.pid_max` when that is smaller | Pid limit of every node container (2,048 to half of the host's `pid_max`). |
| `--node-memory SIZE` | off | Optional memory cap of every node that runs sandboxed pods (the single node, or each worker; a control-plane with workers stays uncapped), for example `12g` or `6144m` (at least `2g`). Memory plus swap is set to the same value, so the node cannot swap past it. |
| `--node-cpus N` | off | Optional CPU cap of every node that runs sandboxed pods (the single node, or each worker), for example `8` or `6.5` (at most the host CPU count). |
| `--tekton-ci-candidate-pods N` | 1 | Tekton CI candidate-code (`build-test`) pods that may run at once (1 to 32). Requires `--tekton-ci`. |
| `--tekton-ci-fetch-pods N` | 1 | Tekton CI fetch pods that may run at once (1 to 32). Requires `--tekton-ci`. |
| `--resource-check MODE` | `warn` | Host memory, CPU and disk preflight against the planning peak of the selected options: `warn` reports a shortfall and continues, `enforce` (opt-in) refuses a new cluster whose memory or disk the host cannot hold, `off` skips it. See [host resource budget](#host-resource-budget). |
| `--resource-margin PERCENT` | 5 | Memory kept free on top of the planning peak, in percent of the host's `MemTotal` (0 to 50). |

`./install.sh plan` validates the same options and prints the resulting
`nodeResources` and pid budget without touching a cluster. The report of
`./install.sh local` records the observed values per node under
`nodeResources`.

The pid limit is reconciled to `--node-pids-limit` when given. Without the
option it is raised to the default when lower (or unlimited), and a larger
limit set earlier is kept, like the memory and CPU caps, which are set when
requested and left as they are otherwise. Docker keeps the largest finite
value among the default, the stored limit and the live inner limit. Podman
ignores the stored limit because it can be stale. Lowering a pid limit or memory cap
requires the node's current use plus 10% to fit below the new value. The pid
limit is written on every run: podman nests the node in
`libpod-<id>.scope/container`, so the value visible inside the node is only
the inner level, and an update rewrites both. The pid budget is checked
against the smallest limit the nodes will actually have (a kept larger limit
counts) and reported as `pidBudget.nodePidsLimit`. An external ancestor
can restrict this budget without changing the node setting. For example,
a default reinstall keeps a node at 16,384 under an 8,192 parent and
budgets for 8,192. A visible cap below the requested or default limit
fails verification. The limits need a cgroup
v2 host; a cgroup v1 host is refused before any change.
`podman update` cannot remove a cap (`--memory 0` and `--cpus 0` leave it in
place), so to lift one either pass a larger value (up to the host's memory or
CPU count) or recreate the cluster.

## Host resource budget

A kind cluster shares the host kernel, and with no `--node-memory` cap
nothing bounds what it takes from the host. On 2026-12-07 a recreate of the
quarkus evaluation cluster was killed by a host out-of-memory condition in
the middle of `./install.sh local`. At that moment the kind nodes, the
in-cluster repository manager (about 2.1 GiB), full Maven dependency fills
and verification pods were all running. The installer therefore compares
the selected feature set with the host before it changes anything (issue
#1056).

**The real protection is `--node-memory`.** The preflight is a planning aid
and reads the host only once. A cap on the sandbox nodes bounds what the
cluster can take from the host at any time: pods past the cap are killed
inside the node, and host processes are left alone. The preflight's warning
suggests it whenever memory is short.

**The model.** One committed table,
[`runtime/k8s/deploy/local/resource-budget.json`](../../runtime/k8s/deploy/local/resource-budget.json),
gives a planning peak per feature. Each row records the source of its
numbers:

- `limit`: a chart or container limit;
- `quota`: a namespace quota;
- `estimate`: a planning estimate;
- `measured`: a measured value;
- `option`: an installer option.

`tools/host_resources.py` counts the rows the options select:

- **Always-on rows** are summed: the nodes, the runtime and its database,
  the Tekton controllers, the repository manager, the dependency proxy, the
  flow console and the delivery station.
- **Work stations** are not all at their peak at once, so only the largest
  one counts:
  - `verification`: one verification triple;
  - `ci`: the Tekton CI candidate and fetch pods the quotas admit, plus
    browser steps;
  - `execution`: a sandboxed generation with its independent review.

| Row | Selected by | Station | Memory | CPUs | Disk | Source |
| --- | --- | --- | --- | --- | --- | --- |
| kind control-plane node | always | always-on | 1.5 GiB | 1 | 4 GiB | estimate |
| runtime components and database | always | always-on | 3.5 GiB | 1 | 6 GiB | limit (components 3 GiB) plus 512 MiB for PostgreSQL |
| kind worker nodes | `--workers N`, per worker | always-on | 512 MiB | 0 | 4 GiB | estimate |
| Tekton Pipelines controllers | `--tekton-ci` | always-on | 512 MiB | 0.5 | 2 GiB | estimate |
| in-cluster repository manager | `--repository-manager nexus` | always-on | 2,112 MiB | 0.5 | 20 GiB | limit: the `repository_manager_install` constant, not repeated in the table (measured about 1.2 GB resident when idle) |
| dependency proxy | `--dependency-proxy` | always-on | 128 MiB | 0.25 | 20 GiB | estimate; chart storage |
| flow console | `--flow-console` | always-on | 256 MiB | 0.1 | 0 | limit |
| delivery controller and production workload | `--delivery` | always-on | 1.25 GiB | 0.5 | 4 GiB | estimate (limit 256 MiB plus 1 GiB) |
| verification runs | verification | verification | 2 GiB, or 3 x (memory + service memory) of the manifest | 1 | 4 GiB | quota |
| Tekton CI candidate pods | per `--tekton-ci-candidate-pods` | ci | 3 GiB | 0.5 | 0 | estimate (Maven step request 2 GiB, limit 6 GiB) |
| Tekton CI fetch pods | per `--tekton-ci-fetch-pods` | ci | 3 GiB | 0.5 | 0 | estimate (full dependency fill) |
| browser pipelines | manifest `tekton.modules` with `browser: true` | ci | 2 GiB | 0.5 | 4 GiB | estimate |
| sandboxed executors | candidate or verification | execution | 4 GiB (6 GiB with a manifest `generation.toolchain`) | 1 | 2 GiB | quota |
| independent reviewers | `--independent-review` | execution | 2 GiB | 0.5 | 1 GiB | quota |
| Tekton CI Maven caches | per `--tekton-ci-repository` | disk only | 0 | 0 | 10 GiB | estimate |
| dependency overlay claims | `--dependency-overlay` | disk only | 0 | 0 | `--dependency-overlay-size` | option |

The figures are for planning; none of them is a measured peak of a host.
Rows taken from the chart (quotas, limits, storage sizes) are tied to it by
`tools/test_host_resources_install.py`, so a chart change that moves them
fails the tests until the table follows. Disk sums every row, because images
and claims persist. With `--shared-storage`, the caches and overlay claims
count against the shared host directory (`<state>/shared`); otherwise they
count against the container storage. With `--node-memory`, memory on capped
nodes counts at most the caps: the single node as a whole, or each worker
(the control-plane stays uncapped). When the capped load is above the caps,
the installer prints a warning (`nodeMemoryCap.warning`) but does not
refuse, because the host stays protected.

**The check.** The installer reads the host:

- `MemAvailable` and `MemTotal` from `/proc/meminfo`;
- the CPUs the installer may run on;
- the free space of the container storage root (`podman info` `GraphRoot`
  or `docker info` `DockerRootDir`) and, with shared storage, of the state
  directory.

It finds a shortfall when:

- **Memory:** the planning peak plus the margin (`--resource-margin`, 5% of
  `MemTotal` by default) exceeds the available memory. On a reinstall, the
  memory the running cluster's node containers use now (read-only, from
  `podman stats` or `docker stats`) is added to `MemAvailable`, because the
  estimate already includes that workload. A cluster that runs within its
  plan therefore does not warn on every reinstall.
- **Disk:** for a new cluster only, a filesystem's disk estimate plus 5 GiB
  exceeds its free space. Paths on one filesystem share its free space.
- **Unreadable memory:** without a readable `/proc/meminfo` (a non-Linux
  host), the memory is reported as `not observed`.

A CPU estimate above the host's CPUs is always only a warning. Too few CPUs
slow the work down but kill nothing.

| Mode | New cluster with a memory, disk or observation shortfall | Existing cluster with a shortfall |
| --- | --- | --- |
| `warn` (default for `plan` and `local`) | Warning; the run continues | Warning |
| `enforce` (opt-in) | Refused before any effect: before the throwaway container of the delivery manifest check, any `--configure-host` change and the kind cluster | Warning only: the cluster already runs its workload |
| `off` | No host read | No host read |

The message names the largest counted contributors and the remedies that
apply:

- set `--node-memory`;
- stop other workloads on the host;
- lower `--workers` or the Tekton CI pod quotas;
- use an existing manager (`--repository-manager-url`) instead of
  `--repository-manager nexus`;
- for disk, free space or move the container storage.

`./install.sh plan` prints the estimate as `resourceBudget`: the rows with
their station, source and `counted` flag, the stations, the peak station,
the totals, the mode and the margin. It prints the comparison with the host
on standard error. The JSON stays deterministic, so plans can be compared
byte for byte. A plan reads no container runtime, so it does not check the
container storage (`diskNotObserved`). `./install.sh plan --resource-check
enforce` with the same options is a dry-run check that fails as `local
--resource-check enforce` would. The report of `./install.sh local` records
the observation and verdict under `hostResources`.

**Example numbers.**

- The quarkus evaluation flags
  (`deploy/ansible/local-evaluation/examples/quarkus.yml`) with the example
  manifest
  [`examples/quarkus-super-heroes-rest-villains.project.json`](../../examples/quarkus-super-heroes-rest-villains.project.json)
  plan 18.9 GiB of memory, 5 CPUs, 47 GiB of container storage and 10 GiB of
  shared caches. The flags select two workers and shared storage, so two
  candidate and two fetch pods. The memory is 7,040 MiB always-on plus the
  12 GiB `ci` station.
- With the shape of the manifest the operating environment uses and the
  repository manager added, the plan is 22.9 GiB. That manifest has two
  PostgreSQL services per verification run and browser CI modules, so the
  `ci` station is 14 GiB and the verification triple 12 GiB.
- The acceptance test holds that this configuration fits a 54 GiB host with
  40 GiB available.

**Calibration before enforce becomes the default.** `enforce` stays opt-in
until the planning figures are checked against measured peaks. The plan:

1. record the node containers' peak memory (`memory.peak`, or sampled
   `podman stats`) during a recreate and during a busy evaluation window on
   the quarkus environment and on a small host;
2. replace the `estimate` rows with `measured` values where they differ;
3. confirm that every installation that delivered without a host
   out-of-memory kill fits, and that the 2026-12-07 recreate would not;
4. then switch the default for `local` to `enforce` in its own change, with
   that evidence.

## Why

With the podman provider, kind creates the node container with podman's
default `pids_limit = 2048` (`containers.conf`); docker sets no limit. Three
concurrent sandboxed verification pods (baseline, cross and candidate), each
with a Maven JVM and two PostgreSQL sidecars, exhausted 2,048 and runsc failed
with `failed to create new OS thread (errno=11)` (issue #859). The kubelet
`podPidsLimit` and the systemd `DefaultTasksMax` bound pods and scopes inside
the node; neither raises the container's own limit.

## Persistence

`podman update` (and `docker update`) changes the container's stored
configuration, not only its running cgroup. Measured with kind 0.33.0 and
podman 5.8.9 on cgroup v2: after `podman update --pids-limit 8192 --memory 6g
--cpus 4` and `podman restart`, `HostConfig` and the node's
`/sys/fs/cgroup/{pids.max,memory.max,cpu.max}` still showed 8192, 6 GiB and
4 CPUs. A kind node is not restarted with the host, so after a host reboot the
next `./install.sh local` reconciles the limits anyway.

Podman 4.9 (the Ubuntu 24.04 package) is the exception: `podman update
--pids-limit` rewrites the live cgroup but `podman inspect` keeps reporting
the creation value (#1370). On Podman the stored field is treated as
metadata only. The installer chooses the node target from the inner
`pids.max` and checks the runtime scope and external ancestors using the
container's init PID from `/proc/<pid>/cgroup`. For full verification, run
on the runtime host with read access to that file and the cgroup hierarchy.
If the client cannot match the container ID or read the hierarchy (for
example on Docker Desktop or WSL2), the installer warns and checks the
inner limit and any verified visible limits. Hidden ancestors may further
restrict capacity. A child such as `init.scope` bounds only PID 1's
group and is excluded. Docker must also report the requested limit in
inspect after the update. Podman can report a stale inspect value. If the
effective limit is wrong, verification fails and the error names both the
cgroup levels and the inspect value. To keep the stored value right from the start, a new cluster is
created with a scoped containers.conf (`pids_limit`) selected through
`CONTAINERS_CONF_OVERRIDE` for the `kind create cluster` call. The installer removes
the temporary file even if creation fails. If you already set
`CONTAINERS_CONF_OVERRIDE`, the installer preserves it and warns you to set
`pids_limit` under `[containers]` in that file for creation. Existing nodes keep their original
inspect values.

## Dependent bounds

The values that depend on the node limit follow it instead of numbers sized
for 2,048:

- **systemd `DefaultTasksMax`** (per container scope; gVisor runs a whole pod
  in the scope of its first container) is `37.5%` of the node pid limit
  (`offline-runtime/systemd-tasks.conf`): 768 at 2,048 and 3,072 at 8,192.
  systemd resolves the share against the current limit, so it moves with a
  later `podman update`. The offline runtime installer refuses a node where
  that share is below the kubelet `podPidsLimit`.
- **kubelet `podPidsLimit`** stays 768 (`offline-runtime/kubelet-pods.json`).
  It is the bound of one pod (a sandboxed Maven build-test peaked at 603), not
  of the node: raising it with the node would let fewer pods exhaust the node.
  A larger node runs more pods, not larger ones.
- **The pid budget** (`runtime/k8s/deploy/local/node-resources.json`): the
  installer refuses a node limit that cannot hold

  ```text
  node baseline (1,100 at peak, measured)
  + one verification run (3 pods x 768) when the profile is candidate or verification
  + Tekton CI candidate pods x 768
  + Tekton CI fetch pods x 768
  + the in-cluster repository manager x 768, with --repository-manager nexus
  ```

  Every pod counts at the `podPidsLimit` that actually bounds it, not at a
  measured typical size. At the default of 8,192 that is 1,100 + 2,304 + 768 +
  768 = 4,940, so the candidate quota can rise to 5 with one fetch pod. At
  podman's 2,048 the verification profile is refused, which is issue #859.

The installer checks this budget against the smallest limit the nodes will
have. When a run lowers a node's limit, it counts the larger of the installed
and the requested quotas, because the installed ones stay until Tekton CI is
reapplied (and forever if `--tekton-ci` is omitted); lowering both the quotas
and the limit therefore takes two runs, quotas first. A run that keeps or
raises the limit counts the requested quotas, or the installed ones when it
omits `--tekton-ci`. `./install.sh sandbox` counts the verification run too.

No single pod can exceed its `podPidsLimit` and no scope its
`DefaultTasksMax`, both well below the node limit, so one runaway pod cannot
exhaust the node, and since the budget counts every admitted pod at that
bound, all of them together cannot either.

## Worker nodes

`./install.sh local --workers N` (0 to 4, default 0) creates the kind cluster
with N worker nodes next to the control-plane. Zero keeps the committed
single-node `kind.yaml` exactly as before. kind cannot add or remove nodes
later: a reinstall keeps the cluster's topology, refuses a different
`--workers`, and re-derives everything below from the nodes it finds.

All nodes share the host kernel, so workers do not add CPU or memory. They add
separate pid limits and cgroups, and they keep heavy sandboxed work away from
the control-plane. Evidence from the single-node cluster: an independent
review failed its 3-second authority fence (database and API reads) while a
three-pod verification with six PostgreSQL sidecars ran on the same node.

**Placement.**

- Workers are created with the label `ai-sdlc.io/node-role=sandbox` and the
  taint `ai-sdlc.io/sandbox=true:NoSchedule`, so ordinary pods stay off them.
- The installer removes kind's control-plane taint, which kind keeps once a
  cluster has workers. The runtime, its database, the API server and the
  network probes stay on the control-plane.
- `./install.sh sandbox` (and `local` with the candidate or verification
  profile) installs the offline runtime on every worker: runsc, the containerd
  handler, the systemd drop-in and the kubelet limits. It labels each prepared
  worker `ai-sdlc.io/offline-runtime=ready`. The control-plane gets none of
  these.
- The `ai-sdlc-offline` RuntimeClass gets `scheduling.nodeSelector` on that
  label plus a toleration for the taint. Every sandboxed pod (executors,
  reviewers, verification runs, Tekton build-test) therefore lands only on
  prepared workers, without chart changes.
- Tekton's default pod template (`config-defaults`) selects the one **CI
  worker** (label `ai-sdlc.io/ci-node=true`) and tolerates the taint. A
  build-test pod mounts both the run's source claim, bound by its checkout
  pod, and the repository's Maven cache. Both are node-local ReadWriteOnce
  volumes, so on different workers build-test could never schedule. Every
  Tekton pod (fetch and the sandboxed build-test) therefore runs on the CI
  worker, which is prepared like every worker. This covers runs from
  `tools/tekton_ci_run.py` and runs the runtime creates. The CI worker is the
  worker that already holds the CI caches, or the first worker when none is
  bound. A labelled CI worker keeps the label, and the installer refuses to
  move it while a PipelineRun is in progress. Caches bound on several nodes
  are refused. The CI admission policy admits exactly this nodeSelector and
  toleration in a run's template.
- Executors and reviewers are not pinned. The scheduler may place them on the
  CI worker too, where they compete with CI and verification runs for that
  worker's CPU, memory and `maxPods` slots.
- The installer verifies the runtime with the usual conformance probe and also
  runs one sandboxed pod pinned to each worker (`nodeVerification.nodes` in the
  report). `local` also runs the network-policy conformance on the workers
  (`workerNetworkPolicyVerification`).

**Measured isolation.** The test cluster had one control-plane and two
workers on a 16-CPU host. Three pods, each running four busy threads with
allocation churn, ran for 150 sequential API reads (configmaps, pods and nodes
through `kubectl proxy`) per placement:

| Load placement | Workers uncapped: p50 / p95 / max (ms) | Workers at `--node-cpus 4`: p50 / p95 / max (ms) |
| --- | --- | --- |
| none (idle) | 3.0 / 4.8 / 10.3 | 3.1 / 4.6 / 9.2 |
| workers (gVisor, through the RuntimeClass) | 4.9 / 8.1 / 11.7 | 3.0 / 5.8 / 8.2 |
| control-plane (what a single node does) | 5.8 / 11.3 / 14.3 | 7.1 / 12.7 / 20.0 |

All nodes share the host CPUs, so uncapped workers still compete with the
control-plane. With CPU caps on the workers, API latency under worker load
stays at the idle level. Use `--node-cpus` (and `--node-memory`) with
`--workers`; the control-plane stays uncapped.

**Images.** Every node pulls the pinned images from their registries by
digest when a pod first needs them. The install path loads no image archive
into a node, so a new worker needs no extra step.

**Node-local volumes.** local-path volumes are ReadWriteOnce and bound to the
node where their first pod ran, through the PersistentVolume's node affinity.

- The Tekton Maven caches and each run's source claim bind to the CI worker,
  and every later pod that mounts them is scheduled there.
- The sealed dependency cache `deps-<key>` keeps the node of its Tekton fill,
  the CI worker. The three concurrent runs of a verification (baseline, cross,
  candidate) share that claim, so all three run on the CI worker too.
- `tools/dependency_cache_install.py seal` refuses a volume bound to a node the
  RuntimeClass cannot schedule onto.
- Use ReadWriteMany storage if runs must spread across workers.

**Pid budget and quotas.** On every `local` and `sandbox` run, each worker's
kubelet `maxPods` is set to what its pid limit holds: `(limit - 400) // 768 -
1` pods at the 768 `podPidsLimit`, plus kindnet, kube-proxy and one slot for
short helper pods. At 8,192 that is 9 pods and `maxPods: 12`. It follows the
limit when the limit changes, and the scheduler enforces it, so even pods that
node-local volumes draw to one worker can never exceed that worker's pid
limit; extra pods wait.

The CI pods and the verification runs that use the sealed caches all land on
the CI worker, so one verification run (3 pods) plus the Tekton CI candidate
and fetch quotas must fit that one worker's capacity. The quotas keep their
defaults of one each and do not grow with the worker count; raise the CI
worker's capacity with `--node-pids-limit` (9 pods at 8,192, 20 at 16,384).
More workers add room for the other sandboxed pods (executors and reviewers),
separate pid and cgroup limits, and isolation of the control-plane, which
keeps its own baseline and runs no sandboxed pod.

**Shared storage (`--shared-storage`).** With node-local caches, every CI
pod and every cached verification runs on the one CI worker, so CI capacity
grows only with that worker's pid limit. `./install.sh local --workers N
--shared-storage` creates the cluster so that the caches can follow the work
to any worker:

- **Mount.** Every node, the control-plane included, mounts one host directory
  at `/var/local/ai-sdlc-shared`. The directory is `<state>/shared` (for
  example `~/.local/state/ai-sdlc/<cluster>/shared`), created with mode 0700,
  so other host users cannot read the caches. kind cannot add a mount later:
  the option applies when the cluster is created, a reinstall detects the
  mount, and asking for it on a cluster created without it is refused.
- **StorageClass.** kind's own local-path provisioner serves that directory as
  the ReadWriteMany StorageClass `ai-sdlc-shared`, through its
  `storageClassConfigs` `sharedFileSystemPath` setting. The installer adds the
  entry, lists kind's `standard` class with its node-local paths (the
  provisioner refuses classes it does not list once that setting exists),
  restarts the provisioner, and creates the class. Each claim gets its own
  subdirectory. Its PersistentVolume has no node affinity, so pods on any
  node can mount it. No NFS client or kernel module is involved; the nodes
  share the host's filesystem directly. Everything else, including the
  runtime database and each run's source claim, stays on the node-local
  `standard` class.
- **Tekton CI.** The repository Maven caches are created as ReadWriteMany
  `ai-sdlc-shared` claims. Tekton's default pod template selects every
  sandbox worker instead of one CI worker. The installer rewrites the one
  admitted run-template placement of the CI admission policy to that
  selector, so each mode admits only its own placement. The committed
  policy, used without shared storage, is unchanged. A run's pods follow its node-local source
  claim to the worker where its checkout pod ran, and every worker can mount
  the cache, so concurrent runs spread over the workers. The candidate and
  fetch quotas default to one of each per worker. The pid budget checks one
  verification run plus the quotas against all the workers together. Each
  worker must still hold one whole verification run (3 pods), because a
  sealed cache may be node-local. Each worker's kubelet `maxPods` still caps
  that worker at its own pid limit.
- **Sealed dependency caches.** Create the work claim with
  `tools/dependency_cache_install.py prepare --storage-class ai-sdlc-shared
  --access-mode ReadWriteMany`. `seal` hands the volume over unchanged, and
  the three verification pods of a request can then run on different
  workers.
- **Security.** The guarantees of the node-local layout hold:
  - Candidate code mounts caches only read-only (CI admission policy), and
    verification mounts its sealed claim read-only.
  - Only `maven-dependencies`, an administrator-only pipeline on trusted
    inputs, writes a cache.
  - Each repository's cache and each dependency key are separate claims in
    separate subdirectories. A pod can reach only the subdirectory of a claim
    it mounts, never its siblings or the shared root.
  - On the host the caches are protected only by the 0700 directory, and the
    provisioner creates claim subdirectories world-writable inside it: do not
    loosen the parent directory's mode.
  - Every run checks the mode again and repairs a loosened mode to 0700. It
    refuses a symlink, another file type or another owner.
  - Everything pods write lands in that directory as it is, including 0777
    directories and symlinks such as `hostroot -> /`. Host tools (backup,
    indexing, cleanup scripts) must not follow symlinks under it.
  - Deleting a claim deletes its subdirectory (reclaim policy Delete), except
    that a sealed cache keeps the policy `seal` restores.
- **Cleanup.** The directory, and any sealed caches still in it, survives
  `kind delete cluster`. Remove it once the cluster is gone, without
  following symlinks: `rm -rf --one-file-system
  ~/.local/state/ai-sdlc/<cluster>/shared`. `rm` never follows symlinks it
  removes. Use `sudo` when pods wrote files as root.

**Host services.** Pods reach the host through SNAT to their node's address,
so a host service that allowlists client addresses (the local model service's
`allowedClients`) must allow every node. The installer prints the addresses
(`Kind node addresses to allow ...`) and records them under
`nodeResources.nodeAddresses`. It never edits host configuration.

**Still single-node.** These tools assume `<cluster>-control-plane` and are
not on the `local` or `sandbox` path. Run them only on single-node clusters:

- The Konflux and build paths: `bootstrap_prepare.py`,
  `build_foundation_install.py`, `build_runtime_install.py`,
  `registry_node_install.py` and `verify_konflux_*`. `--workers` is refused
  with the Konflux platform.
- The browser runtime and verifier fixtures: `browser_runtime.py`,
  `browser_platform_install.py` and `verify_browser_*`.
- The disposable verification fixtures `verify_*`, which require a dedicated
  single-node cluster.
