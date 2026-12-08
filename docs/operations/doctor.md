# Installation doctor

`./install.sh doctor` inspects an existing local installation and prints one
JSON report of checks, each with a stable reason code and, when the check is
not `ok`, a remedy. It is the first slice of the read-only doctor proposed in
[#435](https://github.com/os-santiago/ai-sdlc/issues/435) (epic
[#1048](https://github.com/os-santiago/ai-sdlc/issues/1048), item A10).

```bash
./install.sh doctor --cluster ai-sdlc-quarkus
./install.sh doctor --cluster ai-sdlc-quarkus \
  --project-manifest examples/quarkus-super-heroes-rest-villains.project.json
```

The exit status is `1` when any check fails, or when the installation could
not be inspected at all (`inspected: false`, see below). Otherwise it is `0`,
so the command works as a gate in scripts and CI. Warnings never change the
exit status.

## Read-only by construction

The doctor never changes the host or the cluster, and never reads a
credential:

- Every command it runs passes a guard (`tools/install_doctor.py`,
  `readonly`). The guard admits only three kinds of command:
  - `kubectl get` with the doctor's own kubeconfig and context;
  - `kind get clusters` and `kind get nodes --name <cluster>`;
  - `docker` or `podman` `info` and `stats`.

  It refuses everything else before it runs. That includes any argument
  containing `secret` (case-insensitive), `--raw`, a second `--kubeconfig` or
  `--context`, any option that selects another server or identity, `kind get
  kubeconfig`, and a recorded container runtime other than `docker` or
  `podman`. Tests check the guard and every command a full diagnosis issues.
- It reads the pinned tools from the installer cache by digest and never
  downloads them; it uses the kubeconfig `./install.sh local` exported and
  never exports it again.
- Dependency caches are reported by claim name, label and phase only.
- Failed commands are reported as `check-error` without their command line.

It cannot advance a delivery stage and has no resume, approve or dispatch
capability.

## Report

```json
{
  "version": "ai-sdlc.doctor/v1",
  "cluster": "ai-sdlc-quarkus",
  "inspected": true,
  "healthy": true,
  "summary": {"ok": 14, "warn": 0, "fail": 0},
  "checks": [
    {"id": "nodes", "status": "ok", "reason": "nodes-ready", "detail": {"nodes": 3}, "remedy": null}
  ]
}
```

`healthy` is true only when `inspected` is true and no check failed.
`inspected` is false when the installation's platform is not one the doctor
inspects: the cluster checks are then `not-checked`, and the report is never
healthy. `status` is `ok`, `warn` or `fail`. `detail` is a string or an object for
people. Scripts should match on `id` and `reason`, which are stable.

## Checks and reason codes

The checks run in this order. When `kind-cluster` is not `ok`, the cluster
checks after it are reported as `warn` with reason `not-checked`. An
installation report that is unreadable or names another cluster fails
`installation-record`, and no later check uses it.

| Check | Reads | `ok` | `warn` | `fail` |
| --- | --- | --- | --- | --- |
| `installation-record` | `installation.json` in the installer state directory | `installation-recorded` | | `installation-record-missing`, `installation-record-invalid` |
| `host-tools` | pinned kind, helm and kubectl in the tool cache, by SHA-256 | `tools-pinned` | | `tool-missing`, `tool-digest-mismatch`, `platform-unsupported` |
| `container-runtime` | the recorded provider, `<provider> info` | `container-runtime-ready` | | `container-runtime-missing`, `container-runtime-unavailable`, `container-runtime-unrecognized` |
| `host-resources` | host memory, CPUs and disk, the node containers' memory, against the recorded planning peak | `host-resources-fit`, `host-resources-no-estimate` | `host-memory-short`, `host-disk-low`, `host-cpus-short`, `host-memory-not-observed` | |
| `kind-cluster` | `kind get clusters`, the `kube-system` UID against `ownership.json` | `cluster-owned` | `platform-not-supported` | `cluster-missing`, `kubeconfig-missing`, `cluster-unreachable`, `cluster-ownership-mismatch`, `cluster-not-inspectable` |
| `nodes` | node `Ready` conditions | `nodes-ready` | | `nodes-not-ready` |
| `runtime-workloads` | Deployments and StatefulSets in `ai-sdlc-runtime` | `runtime-workloads-available` | | `runtime-workloads-unavailable`, `runtime-not-installed` |
| `runtime-images` | the six component Deployments against the recorded image lock digests | `image-digests-match` | `image-lock-not-recorded` | `image-digest-drift` |
| `flow-console` | its Deployment and ready EndpointSlice endpoints, when installed | `console-serving`, `console-not-enabled` | | `console-missing`, `console-not-ready`, `console-no-endpoints` |
| `tekton-ci` | the Tekton controllers, hardened flags, pipelines and tasks (the same observation as `status --tekton-ci`), when installed | `tekton-ready`, `tekton-not-enabled` | | `tekton-not-ready` |
| `repository-manager` | the in-cluster Nexus Deployment and the consumer contract ConfigMap name, when configured | `repository-manager-ready`, `repository-manager-not-enabled` | | `repository-manager-missing`, `repository-manager-not-ready`, `repository-manager-contract-missing` |
| `dependency-caches` | `deps-<key>` claims in `ai-sdlc-verifiers`: name, `ai-sdlc.io/dependency-state` label and phase | `dependency-cache-sealed`, `dependency-cache-not-enabled` | `dependency-cache-unsealed`, `dependency-cache-none-sealed` | |
| `delivery` | workloads in the delivery namespace, when the delivery station is installed | `production-workloads-available`, `delivery-not-enabled` | `production-not-deployed` | `production-workloads-unavailable`, `delivery-namespace-unknown` |
| `production-url` | the console's configured production link; otherwise the installer's derivation rule ([A6](project-manifest-installation.md#delivery)) | `production-url-configured`, `production-url-not-applicable` | `production-url-derivable`, `production-url-unset`, `production-url-no-node-port`, `production-url-not-kind` | |

Any check whose read-only command fails reports `fail` with reason
`check-error`.

`host-resources` compares the host now with the planning peak `local`
recorded (see [kind node resources](kind-node-resources.md#host-resource-budget)),
crediting the memory the cluster uses now, as a reinstall does. It only warns.

`production-url-derivable` means the console was installed without a link
that the installer can now derive: rerun `./install.sh local` with the same
options to configure it. The production-url check needs `--project-manifest`
to tell a derivable link from a missing node port.

## Scope and limits

- Only kind installations are inspected. Konflux and OpenShift installations
  report `platform-not-supported` with `inspected: false`, and exit 1. Use
  `./install.sh status` for them.
- Quarantined delivery modules are not reported: they live in the runtime
  database and need an exec into the delivery controller
  (`delivery-controller list-quarantines`), which the doctor does not do.
- Not part of this slice (still open in #435): database migrations, GitHub App
  scopes, intake and model connectivity, issue-correlated status, metrics and
  support bundles.
