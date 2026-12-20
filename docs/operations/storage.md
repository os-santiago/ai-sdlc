# Storage classes and access modes

Every PersistentVolumeClaim the platform creates uses the cluster's default
StorageClass unless you select another one. Each claim's access mode is
chosen for the pods that mount it. With no storage option, a kind
installation renders and applies exactly as before.

This page lists every claim and the setting that selects its class. It then
describes what changes when the cluster offers no ReadWriteMany class.

## The claims

| Claim | Created by | Mounted by | Access mode | Class |
|---|---|---|---|---|
| `ai-sdlc-postgres` `data` (StatefulSet claim template) | chart, `postgres.local` | the one PostgreSQL pod | `postgres.local.accessMode`, default ReadWriteOnce | `postgres.local.storageClass`, else `storage.storageClass` |
| CloudNativePG `Cluster` storage | chart, `postgres.cloudNativePG` | the operator's instances | set by the operator | `postgres.cloudNativePG.storageClass`, else `storage.storageClass` |
| `dependency-proxy-cache` | chart, `dependencyProxy` | the one proxy pod | `dependencyProxy.accessMode`, default ReadWriteOnce | `dependencyProxy.storageClass`, else `storage.storageClass` |
| `repository-manager-data` | chart, `repositoryManager` | the one Nexus pod | `repositoryManager.accessMode`, default ReadWriteOnce | `repositoryManager.storageClass`, else `storage.storageClass` |
| `<release>-backup` | chart, `backup` (unless `backup.storage.existingClaim` is set) | the backup CronJob's pod | `backup.storage.accessMode`, default ReadWriteOnce | `backup.storage.storageClass`, else `storage.storageClass` |
| `deps-<key>` dependency cache work claims | the verifier's cache runs (`dependencyCacheAuto`) | the fill run, then many verification pods (read-only) | `dependencyCacheAuto.accessMode` | `dependencyCacheAuto.storageClass`, else `storage.storageClass` |
| `deps-overlay-*` overlay work claims | the verifier's overlay runs (`dependencyOverlay`) | the resolution run, then the verification pod (read-only) | `dependencyOverlay.accessMode` | `dependencyOverlay.storageClass`, else `storage.storageClass` |
| Per-run `source` workspaces (`volumeClaimTemplate`) | the controllers' Tekton runs: tool, image, refresh, dependency cache | the pods of that one run | ReadWriteOnce | `storage.storageClass`, which the chart passes to the controllers as `AI_SDLC_WORKSPACE_STORAGE_CLASS` |
| `ai-sdlc-ci-maven-cache-*` Tekton CI caches | the installer (`--tekton-ci`) | the dependency runs (write) and every CI build of the repository (read-only) | ReadWriteOnce, or ReadWriteMany with a shared class | `--shared-storage-class`, else `--storage-class`, else the default class |
| Vulnerability intake `data` workspace | the intake scheduler's runs | the pods of that one run | ReadWriteOnce | `--storage-class` |
| Per-run `source` workspaces of operator runs (`tools/tekton_ci_run.py`) | the administrator's CI runs: build-test, dependencies, npm, audit, image | the pods of that one run | ReadWriteOnce | the installed `--storage-class`, read from `ai-sdlc-config` when the run is created |
| `deps-<key>` claims from `tools/dependency_cache_install.py prepare` | the administrator | as above | `--access-mode` | `--storage-class` of that tool |
| `<database Service>-data` (`villains-db-data`, `heroes-db-data`) | the production role ([production delivery](production-delivery.md)) | the module's one PostgreSQL pod | ReadWriteOnce | `ai_sdlc_production_database_storage_class` defaults to the local-path class on kind. OpenShift up passes `storage.storageClass` (`--storage-class`) when set, otherwise the cluster default applies |

Two things are outside this page: the kind-only `zot` delivery registry, which
keeps its own Retain class, and the claims of the build runtime's local build
slots, which are node-local PersistentVolumes by design.

## Selecting classes with the installer

```bash
./install.sh local --platform openshift ... \
  --storage-class gp3-csi \
  --shared-storage-class ocs-storagecluster-cephfs
```

- `--storage-class NAME` selects the class of every claim above: the chart
  value `storage.storageClass`, the Tekton CI caches, the per-run workspaces
  and the vulnerability intake runs. Access modes are unchanged.
- `--shared-storage-class NAME` selects a ReadWriteMany class (for example
  OpenShift Data Foundation CephFS, Amazon EFS or Azure Files) for the claims
  that pods on several nodes mount: the Tekton CI caches and the dependency
  cache and overlay work claims. It is refused on kind, where
  `--workers N --shared-storage` creates the ReadWriteMany class
  `ai-sdlc-shared` ([kind node resources](kind-node-resources.md)).

Before any change the installer checks that the named classes exist: on
OpenShift in its preflight, where a named `--storage-class` replaces the
default-class requirement, and on kind with a read-only
`kubectl get storageclass`.
`plan` reports both classes under `storage`. Without the options, the plan,
the chart values and every applied object are unchanged.

The per-run source claims are created by Tekton from the run's template. The
CI admission policy normally admits no class there. With `--storage-class`,
the installer renders that one rule of the policy to admit
`storageClassName` equal to the selected class and nothing else. The
committed policy is unchanged, and Tekton CI reports the applied policy's
digest as `appliedAdmissionPolicySHA256`. When you set
`storage.storageClass` with Helm directly, apply the catalog through the
installer with the same `--storage-class`. Otherwise the CI policy refuses
the controllers' runs.

## Without a ReadWriteMany class

ReadWriteOnce is enough for most claims:

- The database, the dependency proxy, the repository manager and the backup
  each have a single writer pod. The database is a one-replica StatefulSet,
  the proxy and the manager are Deployments with `strategy: Recreate`, and
  the backup is one CronJob pod at a time. So one node at a time mounts each
  claim, and ReadWriteMany brings them nothing.
  ReadWriteOncePod is accepted where the CSI driver supports it.
- The per-run source workspaces belong to one run. Tekton's affinity
  assistant schedules that run's pods on the node where the claim is bound.

The shared claims are different. Pods on different nodes mount the same
claim, so with ReadWriteOnce:

- **Tekton CI caches.** Every CI pod that mounts a repository's cache must
  run on the node that holds it. On kind the installer pins CI to one
  worker for this reason. On OpenShift, use `--tekton-ci-node-selector` to
  keep CI on one labelled node, or provide `--shared-storage-class`. The CI
  pod quotas do not grow with the cluster.
- **Dependency cache and overlay claims.** These have a single writer: one
  fill or resolution run writes the claim, and the sealer then hands the
  volume to the verifiers' namespace. With ReadWriteOnce, every verification
  that mounts a sealed claim must run on the node the volume is bound to.
  A zonal block volume (EBS, Azure Disk, PD) also limits those pods to its
  zone. Verifications then queue behind each other instead of spreading
  over the workers.
- A ReadWriteOnce volume attached on one node and wanted on another fails
  with `Multi-Attach error` and the pod stays `ContainerCreating`. The
  sealed claims are only read, but ReadWriteOnce still permits a single
  node.

With `--shared-storage-class`, those claims are ReadWriteMany. The pods that
mount them can then run on any node that can reach the storage. The access
guarantees stay the same: candidate code mounts caches read-only (CI
admission policy), verification mounts its sealed claim read-only, and only
the trusted dependency pipelines write.

## Changing classes

A claim's class and access mode cannot change after it is created, and
neither can a StatefulSet's claim template. Choose the classes at first
install:

- A reinstall must repeat `--storage-class`. Before any change, the installer
  reads the installed class from the runtime configuration
  (`ai-sdlc-config`). It refuses to drop the class, and to switch to another
  class, instead of failing halfway through the chart upgrade. On OpenShift
  it reads the cluster every time, so a fresh local state directory (another
  workstation, a recreated `--cluster` directory) is checked too.
- A reinstall must also keep `--shared-storage-class`. Before any change, the
  Tekton CI installation compares each existing Maven cache claim with the
  desired one, and refuses a different access mode or class. That covers
  adding, dropping or switching the shared class. Its report records the
  class as `cacheStorageClass`.
- These up-front refusals are the installer's. With Helm directly, a changed
  class or access mode is refused only by the API server, so the upgrade
  fails on the immutable claims after other objects have changed.
- Changing a class means migrating the data. For the database, take a
  backup ([backup and restore](backup-and-restore.md)), install into a fresh
  namespace or cluster with the new class, and restore there.
- The Tekton CI caches and the dependency work claims are caches. To move
  them to a new class, delete them
  (`kubectl delete pvc -n ai-sdlc-ci <claim>`) and let the next run fill
  them again.
