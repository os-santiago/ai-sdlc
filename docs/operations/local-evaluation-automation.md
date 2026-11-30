# Local evaluation automation

The local evaluation environment is a kind cluster installed by
`./install.sh local`, a host model service (`ai-sdlc-local-maas`, a systemd
unit) that allowlists the kind node addresses, and caches kept in host
directories. `deploy/ansible/local-evaluation/` runs its lifecycle as Ansible
playbooks with recorded inputs. Operators, and the coordinating agent, run a
playbook instead of supervising each step.

The playbooks run on the host only. They call the existing tools and never
reimplement them:
- `./install.sh` for tools, clusters and upgrades;
- `tools/install_images.py` for the image lock;
- `tools/dependency_cache_install.py` and `tools/tekton_ci_run.py` for the
  caches.

Cluster work that fits Tekton stays in the [Tekton CI](tekton-ci.md) catalog.

## Playbooks

| Playbook | What it does |
| --- | --- |
| `images.yml` | Waits for the `containers` run of `ai_sdlc_revision` on `main`, then writes its image lock with `install_images.py` (skipped when the lock exists) |
| `cluster.yml` | Creates the cluster or upgrades it in place (`ai_sdlc_cluster_action=install`), or deletes and recreates it (`recreate`). Runs `./install.sh local` with `ai_sdlc_install_flags` |
| `allowlist.yml` | Adds the cluster's node addresses to `allowedClients` in the model service configuration, optionally prunes stale ones, and restarts the unit when the list changed |
| `caches.yml` | Restores or fills the Tekton Maven cache, then restores and seals the verification dependency cache |
| `rearm.yml` | Removes and re-adds the intake label on chosen issues (opt-in) |
| `measure.yml` | Reads outcomes from the runtime database (read-only) and writes a JSON and a Markdown report |
| `site.yml` | Runs images, cluster (allowlisting while it installs), caches and, when opted in, re-arm |

## Run it

Install Ansible if needed, for example in a virtual environment:

```bash
python3 -m venv /var/tmp/ansible-venv
/var/tmp/ansible-venv/bin/pip install -r deploy/ansible/local-evaluation/requirements.txt
```

Run the playbooks from the playbook directory, so its `ansible.cfg` applies.
That file sets the localhost inventory, the modules and the filters.

```bash
cd deploy/ansible/local-evaluation
# Preview: no cluster, file or GitHub change.
ansible-playbook site.yml -e @examples/quarkus.yml -e ai_sdlc_revision=<main SHA> --check
# Upgrade in place at a main revision, with the allowlist and the caches.
ansible-playbook site.yml -e @examples/quarkus.yml -e ai_sdlc_revision=<main SHA>
# Recreate (deletes the cluster and its shared directory first).
ansible-playbook site.yml -e @examples/quarkus.yml -e ai_sdlc_revision=<main SHA> \
  -e ai_sdlc_cluster_action=recreate -e ai_sdlc_confirm_destroy=ai-sdlc-quarkus
# Re-arm the issues, then measure after the evaluation window.
ansible-playbook rearm.yml -e @examples/quarkus.yml -e ai_sdlc_rearm=true
ansible-playbook measure.yml -e @examples/quarkus.yml -e ai_sdlc_measure_since=2026-11-30T00:00:00Z
```

`examples/quarkus.yml` records the flag set of the quarkus-super-heroes
evaluation. Copy it for another environment. Override single values with
`-e`, for example the cache backup paths.

## Variables

All inputs share the `ai_sdlc_` prefix. Shared ones are in
`group_vars/all.yml`; each role documents its own in `roles/<role>/defaults/main.yml`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `ai_sdlc_cluster` | required | kind cluster name |
| `ai_sdlc_provider` | `podman` | `podman` or `docker` |
| `ai_sdlc_revision` | empty | Full main commit. `images.yml` requires it. Every playbook checks that the checkout is at this commit |
| `ai_sdlc_source_dir` | this checkout | Checkout whose installer and tools run |
| `ai_sdlc_source_checkout` | `false` | Fetch, then detach the checkout at `ai_sdlc_revision`. Refused when there are local changes |
| `ai_sdlc_data_dir` | `~/.local/share/ai-sdlc-e2e` | Image locks, manifests and model upstream files |
| `ai_sdlc_images_run_id` | looked up | `containers` run of the revision |
| `ai_sdlc_images_wait_minutes` | `120` | How long to wait for that run |
| `ai_sdlc_cluster_action` | `install` | `install` (create or upgrade in place) or `recreate` |
| `ai_sdlc_confirm_destroy` | empty | Must equal `ai_sdlc_cluster` for `recreate` |
| `ai_sdlc_delete_shared_dir` | `true` | On recreate, also delete `<state>/shared` |
| `ai_sdlc_install_flags` | `{}` | `./install.sh local` flags: `name: value`. `true` adds the bare flag, `false` omits it, a list repeats it. `--cluster` and `--provider` come from the variables above |
| `ai_sdlc_install_timeout_minutes` | `60` | Installer time limit |
| `ai_sdlc_allowlist_during_install` | `false` (`true` in `site.yml`) | Allowlist the nodes as soon as they exist, while the installer runs |
| `ai_sdlc_maas_config` | `/etc/ai-sdlc-local-maas/config.json` | Model service configuration |
| `ai_sdlc_maas_unit`, `ai_sdlc_maas_restart` | `ai-sdlc-local-maas`, `true` | Unit restarted after a change |
| `ai_sdlc_allowlist_keep` | `[]` | Addresses never pruned (for example the bridge gateway) |
| `ai_sdlc_allowlist_prune`, `ai_sdlc_allowlist_prune_network` | `false`, empty | Prune addresses inside this CIDR that no running kind node (of any cluster), keep entry or new address uses |
| `ai_sdlc_tekton_cache_backup` | empty | Copy of the Tekton cache, restored into an empty cache directory |
| `ai_sdlc_tekton_cache_fill`, `ai_sdlc_tekton_project` | `false`, empty | Without a backup, fill the cache with `tekton_ci_run.py maven-dependencies` and this catalog |
| `ai_sdlc_dependency_cache` | `false` | Prepare, restore and seal `deps-<key>` |
| `ai_sdlc_dependency_cache_manifest`, `ai_sdlc_dependency_cache_source` | empty | Project manifest and a local clone of the project |
| `ai_sdlc_dependency_cache_revision` | `origin/main` of the clone | Base revision of the key |
| `ai_sdlc_dependency_cache_backup` | empty | Copy of a filled dependency cache |
| `ai_sdlc_dependency_cache_seed_from_tekton` | `false` | Without a backup, seed it from the Tekton cache's `repository/` |
| `ai_sdlc_dependency_cache_storage_class`, `ai_sdlc_dependency_cache_access_mode` | `ai-sdlc-shared`, `ReadWriteMany` | Work claim class and access mode |
| `ai_sdlc_rearm` | `false` | Opt-in for `rearm.yml` and the re-arm step of `site.yml` |
| `ai_sdlc_rearm_repository`, `ai_sdlc_rearm_issues`, `ai_sdlc_rearm_label` | empty, `[]`, `ai-sdlc:shadow` | Issues to re-arm |
| `ai_sdlc_measure_since`, `ai_sdlc_measure_output_dir` | all, `<work dir>/measurements` | Report window and directory |
| `ai_sdlc_site_images`, `ai_sdlc_site_cluster`, `ai_sdlc_site_allowlist`, `ai_sdlc_site_caches` | `true` | Stages `site.yml` runs |

## Safety

- **Ownership.** Before touching a cluster, the playbooks read the installer's
  ownership record, `<state>/ownership.json` (`{cluster, provider,
  clusterUID}`). They compare it with the live `kube-system` namespace UID,
  the same check `./install.sh` makes. A cluster without a matching record is
  refused.
- **Destructive steps.** Recreating deletes the cluster and its shared
  directory, which survives `kind delete`. It runs only with
  `ai_sdlc_confirm_destroy=<cluster>`. The shared directory is deleted only
  when the nodes mount exactly `<state>/shared`, the path is a real directory
  and not a symbolic link, and the cluster has an ownership record. `rm` never
  crosses file systems.
- **Volume identity.** A cache directory comes from the live claim's
  `spec.volumeName`, that volume's `claimRef` and its node path, mapped onto
  the host directory the nodes mount. It is never found by glob. A directory
  left by an earlier cluster can therefore never be chosen, and a volume
  bound to another claim is refused.
- **Sealing.** The dependency cache is sealed only when it is not empty, and
  a sealed cache is left as is. A seal that stopped after the hand-over
  started is resumed with `seal`, never prepared again.
- **Allowlist.** The module changes only `allowedClients`. It replaces the
  file atomically and keeps its mode and owner. A backup copy is the default.
  The rest of the configuration is never returned or printed, because it
  references credential files. Pruning stays inside one network, and the unit
  restarts only after a change.
- **Outward actions.** Re-arming edits GitHub issues through the existing `gh`
  session. It runs only with `ai_sdlc_rearm=true`. The session status is
  checked with its output hidden.
- **Credentials.** No playbook file holds a credential. The installer reads
  credential files by path, for example `codex-auth-file` and
  `model-upstream`.
- **Check mode.** `--check` runs the read-only steps: ownership, node and
  volume discovery, and the allowlist diff. It prints the installer command
  and skips every change.
- **Measurement.** The database is read in a `READ ONLY` transaction through
  `kubectl exec` and `psql` in the runtime database pod, which is rolled back
  at the end.

## Measurement report

`measure.yml` writes `report-<UTC time>.json` and `.md`. Each report holds:
- verification outcomes by state and reason;
- generator tool calls by state;
- executions by state and stop reason, and one row per execution with its
  model calls and changes;
- review runs, publications and merges by state and reason;
- the numbers of pull requests created (published records) and merged
  (merged records).

All counts cover records created at or after `ai_sdlc_measure_since`.

## Limits and manual steps

- kind cannot add workers or the shared mount to an existing cluster. To
  change `workers` or `shared-storage`, recreate the cluster; the installer
  refuses the change otherwise.
- The installer runs as a background job so that the allowlist can be updated
  while it runs. If the playbook is interrupted, the installer keeps running;
  its log is the path printed by the playbook.
- The dependency work claim is filled from a backup or from the Tekton cache.
  Filling it with a dedicated `maven-dependencies` run is the manual
  procedure in [dependency cache](dependency-cache.md#3-ai-sdlc-verification-with-a-sealed-cache).
- Model upstream files, project manifests and cache backups are prepared by
  the operator, and the playbooks only reference them.

## Tests

The `ansible` workflow runs on changes under `deploy/ansible/`. It
syntax-checks every playbook and runs `ansible-lint` (production profile).
It also runs `tests/test_local_evaluation.py`, which covers:
- the allowlist merge, the node discovery, the volume path mapping and the
  installer flag filter;
- the allowlist role against a temporary file: add, unchanged rerun, scoped
  prune, check mode;
- the report template.

```bash
python3 -m unittest discover -s deploy/ansible/local-evaluation/tests -v
```
