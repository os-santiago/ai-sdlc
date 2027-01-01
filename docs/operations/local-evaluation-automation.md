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
  caches;
- `tools/evaluation/` (`eval_repos.py`, `seed.py`, `run_battery.py`,
  `eval_report.py`) for evaluation runs.

`./install.sh eval` drives them from one configuration file; see
[Evaluate](../evaluate.md).

Cluster work that fits Tekton stays in the [Tekton CI](tekton-ci.md) catalog.

## Playbooks

| Playbook | What it does |
| --- | --- |
| `images.yml` | Run mode (default): waits for the `containers` run of `ai_sdlc_revision` on `main`, then writes its image lock with `install_images.py` (skipped when the lock exists). Release-lock mode (`ai_sdlc_images_mode=release-lock`): uses the lock at `ai_sdlc_images_lock` as is, after checking that it and its console pin name `ai_sdlc_revision` |
| `cluster.yml` | Creates the cluster or upgrades it in place (`ai_sdlc_cluster_action=install`), or deletes and recreates it (`recreate`). Runs `./install.sh local` with `ai_sdlc_install_flags`, or `eval_repos.py install` with a per-run manifest (`ai_sdlc_eval_manifest`) |
| `allowlist.yml` | Adds the cluster's node addresses to `allowedClients` in the model service configuration, optionally prunes stale ones, and restarts the unit when the list changed |
| `caches.yml` | Restores the Tekton Maven cache and tops it up with the per-module fill (or fills an empty one), then restores or seeds and seals the verification dependency cache |
| `rearm.yml` | Removes and re-adds the intake label on chosen issues (opt-in) |
| `measure.yml` | Reads outcomes from the runtime database (read-only) and writes a JSON and a Markdown report |
| `corpus.yml` | Creates this run's repository for one corpus role with `eval_repos.py create` (or reuses the one this run recorded), then seeds the role's corpus issues with `seed.py` |
| `run.yml` | Runs `run_battery.py --corpus` over the cell's seeded issues; a finished battery report is never run again |
| `report.yml` | Runs the measure role from the cell's first attempt start, fetches the flow console's `/api/factory` and `/api/work`, and joins them with the battery report (`eval_report.py --repository`, so flows of other repositories on a shared cluster are dropped); an existing report is kept |
| `production.yml` | Production baseline of the delivery demo: the delivery registry, the runtime base image, the production node's registry mapping, and rest-villains and rest-heroes with their databases bootstrapped from `ai-sdlc-maven-image` builds ([production-delivery.md](production-delivery.md)); not part of `site.yml` |
| `site.yml` | Runs images, cluster and caches; the host allowlist (while the installer runs) and re-arm only when opted in |

## Run it

Install Ansible if needed, for example in a virtual environment:

```bash
python3 -m venv /var/tmp/ansible-venv
/var/tmp/ansible-venv/bin/pip install -r deploy/ansible/local-evaluation/requirements.txt
source /var/tmp/ansible-venv/bin/activate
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
evaluation, including `ai_sdlc_site_allowlist: true` for the host model
service of that environment. Copy it for another environment. Override
single values with `-e`, for example the cache backup paths.

The evaluation playbooks take one cell at a time (`ai_sdlc_eval_role`); the
kit writes their variables to `<output>/<role>/ansible-vars.json`:

```bash
ansible-playbook corpus.yml -e @<output>/go/ansible-vars.json
ansible-playbook run.yml -e @<output>/go/ansible-vars.json
ansible-playbook report.yml -e @<output>/go/ansible-vars.json
```

## Variables

All inputs share the `ai_sdlc_` prefix. Shared ones are in
`group_vars/all.yml`; each role documents its own in `roles/<role>/defaults/main.yml`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `ai_sdlc_cluster` | required | kind cluster name |
| `ai_sdlc_provider` | `podman` | `podman` or `docker` |
| `ai_sdlc_platform` | `kind` | Platform of the installed cluster the battery, measure and report roles act on: `kind` checks the ownership marker `<state>/<cluster>/ownership.json`; `openshift` checks the installation record `<state>/<cluster>/openshift-ownership.json` (cluster, platform, recorded context and `kube-system` UID) and binds kubectl, `run_battery.py` and `eval_report.py` to its recorded context. `cluster.yml` and the caches stay kind-only |
| `ai_sdlc_revision` | empty | Full main commit. `images.yml` requires it. Every playbook checks that the checkout is at this commit |
| `ai_sdlc_source_dir` | this checkout | Repository whose installer and tools run |
| `ai_sdlc_source_checkout`, `ai_sdlc_source_worktree` | `false`, `<work dir>/source` | Run the tools from a separate worktree detached at `ai_sdlc_revision`, so the checkout running the playbooks is never switched. Refused when the worktree has local changes |
| `ai_sdlc_state_root` | `$XDG_STATE_HOME/ai-sdlc` or `~/.local/state/ai-sdlc` | Installer state root. The cluster's state directory, kubeconfig and shared directory are always `<root>/<cluster>`, `<root>/<cluster>/kubeconfig` and `<root>/<cluster>/shared`; they are not inputs |
| `ai_sdlc_expect_no_cluster` | `false` | The caller expects no cluster of this name: an existing one is refused. An ownership record whose cluster is gone is stale; the recreate removes it after its other steps, and the installer writes a new one |
| `ai_sdlc_expected_cluster_uid` | empty | `kube-system` UID of the cluster the caller expects. Every ownership check (recreate, caches, run, report) then refuses another cluster of the same name; `./install.sh eval` sets it from its run records |
| `ai_sdlc_tool_paths` | resolved | kind and kubectl paths. Empty: `./install.sh tools`, or in check mode the installer's tool cache without downloading |
| `ai_sdlc_data_dir` | `~/.local/share/ai-sdlc-e2e` | Image locks, manifests and model upstream files |
| `ai_sdlc_images_mode` | `run` | `run` (lock a `containers` run) or `release-lock` (use the lock at `ai_sdlc_images_lock` as is) |
| `ai_sdlc_images_run_id` | looked up | `containers` run of the revision |
| `ai_sdlc_images_wait_minutes` | `120` | How long to wait for that run |
| `ai_sdlc_cluster_action` | `install` | `install` (create or upgrade in place) or `recreate` |
| `ai_sdlc_confirm_destroy` | empty | Must equal `ai_sdlc_cluster` for `recreate` |
| `ai_sdlc_delete_shared_dir` | `true` | On recreate, also delete `<state>/shared` |
| `ai_sdlc_install_flags` | `{}` | `./install.sh local` flags: `name: value`. `true` adds the bare flag, `false` omits it, a list repeats it. `--cluster` and `--provider` come from the variables above |
| `ai_sdlc_eval_manifest` | empty | Filled per-run manifest (`ai-sdlc-eval-<role>-<run id>.project.json`). The installer then runs as `eval_repos.py install --manifest <it> -- local ...`, which takes `--repository` and `--project-manifest` from it; `ai_sdlc_install_flags` must not set either |
| `ai_sdlc_install_timeout_minutes` | `60` | Installer time limit |
| `ai_sdlc_allowlist_during_install` | `false` (in `site.yml`: `ai_sdlc_site_allowlist`) | Allowlist the nodes as soon as they exist, while the installer runs |
| `ai_sdlc_maas_config` | `/etc/ai-sdlc-local-maas/config.json` | Model service configuration |
| `ai_sdlc_maas_unit`, `ai_sdlc_maas_restart` | `ai-sdlc-local-maas`, `true` | Unit restarted after a change, or when it is not active or started before the configuration's last change |
| `ai_sdlc_allowlist_backup`, `ai_sdlc_allowlist_backup_keep` | `true`, `5` | Backup copy before a change; only the newest copies are kept |
| `ai_sdlc_allowlist_keep` | `[]` | Addresses never pruned (for example the bridge gateway) |
| `ai_sdlc_allowlist_prune`, `ai_sdlc_allowlist_prune_network` | `false`, empty | Prune addresses inside this CIDR that no kind node (of any cluster), keep entry, network gateway or new address uses. Needs discovery (`ai_sdlc_allowlist_discover`, the default) |
| `ai_sdlc_cache_restore_force` | `false` | Replace a non-empty cache directory with the backup |
| `ai_sdlc_tekton_cache_owner`, `ai_sdlc_dependency_cache_owner` (and `_group`) | `65532`, `1000` | Owners of restored files: the Tekton Maven steps' user, the verification pods' user |
| `ai_sdlc_tekton_project` | empty | Tekton CI catalog the fill runs against (relative to the checkout, or absolute) |
| `ai_sdlc_tekton_fill_modules` | `[]` | Catalog modules `maven-dependencies` fills, one call each (two PipelineRuns for a `browser` module). Empty: the catalog's `supported` modules |
| `ai_sdlc_tekton_cache_backup` | empty | Copy of the Tekton cache, restored into an empty cache directory |
| `ai_sdlc_tekton_fill_after_restore` | `true` | After restoring the backup, top it up with the incremental fill (needs `ai_sdlc_tekton_project`); `false` uses the backup as is |
| `ai_sdlc_tekton_cache_fill` | `false` | Without a backup, fill an empty cache with `tekton_ci_run.py maven-dependencies` |
| `ai_sdlc_tekton_fill_resolution` | `verify` | `maven-dependencies` resolution: `verify` (runs the base head's tests, failures ignored) or `no-tests` (see [fill after a restore](#tekton-cache-fill-after-a-restore)) |
| `ai_sdlc_tekton_maven_mirror_url` | empty | Maven proxy for the fill. Leave empty with a repository manager installed: the Task then resolves through the manager and refuses a mirror URL |
| `ai_sdlc_dependency_cache` | `false` | Prepare, restore and seal `deps-<key>` |
| `ai_sdlc_dependency_cache_manifest`, `ai_sdlc_dependency_cache_source` | empty | Project manifest and a local clone of the project |
| `ai_sdlc_dependency_cache_revision` | `origin/main` of the clone | Base revision of the key |
| `ai_sdlc_dependency_cache_backup` | empty | Copy of a filled dependency cache |
| `ai_sdlc_dependency_cache_seed_from_tekton` | `false` | Without a backup, seed it from the Tekton cache's `repository/`, after the Tekton fill; refused while that cache has a pending fill or restore |
| `ai_sdlc_dependency_cache_storage_class`, `ai_sdlc_dependency_cache_access_mode` | `ai-sdlc-shared`, `ReadWriteMany` | Work claim class and access mode |
| `ai_sdlc_rearm` | `false` | Opt-in for `rearm.yml` and the re-arm step of `site.yml` |
| `ai_sdlc_rearm_repository`, `ai_sdlc_rearm_issues`, `ai_sdlc_rearm_label` | empty, `[]`, `ai-sdlc:shadow` | Issues to re-arm |
| `ai_sdlc_measure_since`, `ai_sdlc_measure_output_dir` | all (`report.yml`: the earliest `startedAt` of the cell's battery reports, all when none records one), `<work dir>/measurements` (`<cell dir>/measure` in `report.yml`) | Report window and directory |
| `ai_sdlc_eval_run_id`, `ai_sdlc_eval_role`, `ai_sdlc_eval_owner` | required, required, `os-santiago` | The cell: per-run repository `<owner>/ai-sdlc-eval-<role>-<run id>` |
| `ai_sdlc_eval_corpus_version` | `v1` | Corpus under `tools/evaluation/corpus/` of the checkout the tools run from |
| `ai_sdlc_eval_cell_dir`, `ai_sdlc_eval_repos_dir` | under `<work dir>/evaluation/<run id>/` | The cell's records (`repository.json`, `seed.jsonl`, `battery.json`, `measure/`, `report/`), and `eval_repos.py --work-dir` |
| `ai_sdlc_eval_cell`, `ai_sdlc_eval_attempts`, `ai_sdlc_eval_timeout_minutes`, `ai_sdlc_eval_settle_minutes` | required, `2`, `15`, `5` | `run_battery.py` model label and budget |
| `ai_sdlc_site_images`, `ai_sdlc_site_cluster`, `ai_sdlc_site_caches` | `true` | Stages `site.yml` runs |
| `ai_sdlc_site_allowlist` | `false` | Opt-in: allowlist the nodes in the host model service from `site.yml`. It is specific to a host that runs `ai-sdlc-local-maas` |

## Tekton cache fill after a restore

A backup of the Tekton Maven cache can predate a pipeline variant or a
module: a backup taken before the `-browser` pipelines lacks what the browser
fill adds, and every generator `build_test` on a browser module then reports
`missingDependencies` (#1009). So `caches.yml` restores the backup and then
runs the same incremental fill as on an empty cache, `tekton_ci_run.py
maven-dependencies` once per module (for a module with `"browser": true` the
plain and the `-browser` PipelineRun). On a warm cache it only downloads what
the backup lacks. It runs once per restore, not on every run: a cache that is
already filled and was not restored is left alone.

- **Order.** The Tekton cache is restored and filled before the dependency
  cache is prepared, so `ai_sdlc_dependency_cache_seed_from_tekton` seeds
  (and then seals) the filled content.
- **Preflight.** The catalog, the modules and the resolution are checked
  before the restore, so a run that cannot fill fails without changing the
  cache (and without leaving a pending fill behind).
- **Repository manager.** With one installed, the `maven-dependencies` Task
  resolves through it (the installer applies the Task in that mode); leave
  `ai_sdlc_tekton_maven_mirror_url` empty, because that mode refuses a mirror
  URL. When the URL is set, the preflight reads the Task's
  `ai-sdlc.io/ci-egress` label and refuses `repository-manager` before the
  restore. Without one, the fill goes through the dependency proxy or upstream as
  the installed Task allows.
- **Resolution.** `verify` (the default) runs the base head's tests in the
  fill, failures ignored, so artifacts that a plugin resolves lazily at test
  time are fetched too. `no-tests` is faster and runs no test, but its
  explicit test-time resolution covers surefire and the Quarkus offline set
  only (see [dependency refresh](delivery-controller.md#dependency-refresh));
  use it when the fill time matters more than that coverage.
- **Backup.** Once filled, the cache is more complete than its backup. A
  later restore of the same backup is topped up again, so refreshing the copy
  is optional. To refresh it, copy the claim directory's content (with
  `repository/`) back to `ai_sdlc_tekton_cache_backup` only after the fill
  completed (the directory holds no `.ai-sdlc-fill-pending` and no
  `.ai-sdlc-restore-incomplete`) and while no CI run uses the cache.
- **Opt-out.** `ai_sdlc_tekton_fill_after_restore: false` restores the backup
  as is (no catalog needed). If an earlier run left a top-up pending, the
  opt-out run removes the marker with a warning and seeds the dependency
  cache from the restored backup as is; set `ai_sdlc_cache_restore_force=true`
  to restore the backup again.

## Safety

- **Ownership.** Before touching a cluster, the playbooks read the installer's
  ownership record, `<state>/ownership.json` (`{cluster, provider,
  clusterUID}`). They compare it with the live `kube-system` namespace UID,
  the same check `./install.sh` makes. A cluster without a matching record is
  refused.
- **Destructive steps.** Recreating deletes the cluster and its shared
  directory, which survives `kind delete`. It runs only with
  `ai_sdlc_confirm_destroy=<cluster>`. The shared directory is always
  `<state root>/<cluster>/shared`, derived and not an input; setting it is
  refused. It is deleted only when:
  - no component of its path is a symbolic link (checked with `realpath`,
    whether or not the cluster still exists);
  - the nodes mount exactly that directory;
  - it is a real directory with an ownership record beside it.

  `rm` never crosses file systems. The recreate also refuses while an
  installer holds `<state>/ansible-install.lock` (one started by an
  interrupted playbook keeps running), and it removes the ownership record
  of a cluster that is gone, which `kind delete` leaves behind.
- **One installer at a time.** The installer runs under `flock` on
  `<state>/ansible-install.lock`, so a rerun cannot start a second one while
  an earlier run is still going. If the playbook fails while the installer
  runs (for example while waiting for the nodes), it reports the installer's
  PID, process group and the end of its log; a run refused by the lock says
  that another install holds it. The playbook never signals the installer:
  the PID file is written once the lock is held, removed when the installer
  exits, and its PID is named only while that process is still this
  cluster's installer.
- **Volume identity.** A cache directory comes from the live claim's
  `spec.volumeName`, that volume's `claimRef` and its node path, mapped onto
  the host directory the nodes mount. It is never found by glob. A directory
  left by an earlier cluster can therefore never be chosen, and a volume
  bound to another claim is refused.
- **Restoring.** Cache directories are writable by pods, and the restore runs
  as root, so it never writes through what it finds there:
  - a non-empty directory is left as is unless forced, or unless a marker
    file shows that an earlier restore stopped half way; a dependency cache
    with that marker is never sealed;
  - a forced restore first deletes the content without following links,
    and refuses when the mount table shows a mount point at or below the
    directory (`find -xdev` does not stop at a bind mount of the same file
    system);
  - `cp` replaces entries instead of opening them;
  - `chown` changes links themselves, never their targets.
- **Tekton fill.** A restore writes `.ai-sdlc-fill-pending` into the cache
  directory before copying, and the fill removes it only after every module
  filled, so a run that stops in between fills again on the next run (the
  restore itself is not repeated). A first fill without a backup uses the
  same marker. The dependency cache is never seeded from a Tekton cache that
  holds this marker or the restore marker.
- **Sealing.** The dependency cache is sealed only when it is not empty. A
  sealed cache is never prepared or restored again, but `seal` still runs to
  finish an interrupted hand-over. A seal that stopped after the hand-over
  started is resumed with `seal`, never prepared again.
- **Image locks.** `install_images.py` writes to `<images dir>.partial`,
  which is moved into place when complete. An existing set without the
  console pin, when the console is requested, is refused.
- **State root.** The installer and the tools get `XDG_STATE_HOME` from
  `ai_sdlc_state_root`, which must end in `/ai-sdlc`, so the playbooks and the
  installer read the same ownership record and kubeconfig.
- **Allowlist.** The module changes only `allowedClients`. It replaces the
  file with Ansible's `atomic_move`, which keeps the mode, owner and SELinux
  context, then syncs the directory. POSIX ACLs on the file are not carried
  over. A bounded backup copy is the default. The rest of the configuration
  is never returned or printed, because it references credential files.
  Pruning:
  - needs discovery;
  - stays inside one network;
  - always keeps the network gateway and the address of every kind node of
    any cluster.

  Stopped kind nodes hold no address; they get a new one on restart and must
  be allowlisted again. The unit restarts after a change, or when it is not
  active or started before the configuration's last change, so a failed
  restart is retried.
- **Per-run repositories.** `corpus.yml` creates `<owner>/ai-sdlc-eval-<role>-<run id>`
  and records `eval_repos.py create`'s report in the cell directory. A rerun
  reuses only a repository this run recorded. An existing repository without
  that record is refused (it may be someone else's or half-created), and so
  is a recorded one that no longer exists. Seeding is idempotent: issues are
  matched by title and label, and a conflict creates nothing.
- **Evaluation records.** `run.yml` never reruns a battery whose report has
  its summary. A partial report is kept as `battery-partial-<time>-<unique>.json` (an unreadable one as `battery-corrupt-...`, never joined)
  before the battery runs again. `report.yml` passes every partial report
  to `eval_report.py` as an extra `--battery`, which marks the joined report
  as resumed. It keeps an existing joined report. It rebuilds from saved console documents when both exist, and
  fetches again when only one does.
- **Release locks.** In release-lock mode the lock must be a regular file
  (not a symbolic link) whose image tag is `ai_sdlc_revision`. With the
  console included, `console-images.json` beside it must name the same
  revision, and so must `delivery-images.json` when `ai_sdlc_install_flags`
  enables `delivery` (`ai_sdlc_images_include_delivery`; a delivery enabled
  only through an installation config file needs that variable set). Nothing
  is downloaded or written. In run mode the images role adds
  `--include-delivery` and refuses a reused image set without that pin.
- **Outward actions.** Re-arming edits GitHub issues through the existing `gh`
  session. It runs only with `ai_sdlc_rearm=true`. The label is removed only from issues
  that carry it, and a failed removal stops the play before any label is
  added. The session status is
  checked with its output hidden.
- **Credentials.** No playbook file holds a credential. The installer reads
  credential files by path, for example `codex-auth-file` and
  `model-upstream`.
- **Check mode.** `--check` runs the read-only steps: ownership, node and
  volume discovery, and the allowlist diff. It prints the installer command
  and skips every change. It downloads nothing and does not fetch: tools
  come from the installer's cache.
- **Measurement.** The database is read in a `READ ONLY` transaction through
  `kubectl exec` and `psql` in the runtime database pod, which is rolled back
  at the end.

## Measurement report

`measure.yml` writes `report-<UTC time>.json` and `.md`. Each report holds:
- verification outcomes by state and reason;
- generator tool calls by state;
- executions by state and stop reason, and one row per execution with its
  issue (`issueNumber`, from the request payload), model calls and changes;
- review runs, publications and merges by state and reason;
- the numbers of pull requests created (published records) and merged
  (merged records).

All counts cover records created at or after `ai_sdlc_measure_since`.

`tools/evaluation/eval_report.py` joins this report with the battery reports
and the flow console's factory and work documents on `repository#issue`; see
[the evaluation tools](../../tools/evaluation/README.md#joined-evaluation-report).

## Limits and manual steps

- **Host resources.** `./install.sh local` compares the planning peak of
  the selected flags with the host's memory, CPUs and disk before any
  effect. By default it only warns; `resource-check: enforce` in
  `ai_sdlc_install_flags` makes it refuse a new cluster whose memory or disk
  the host cannot hold. Add `node-memory` to the flags to cap the sandbox
  nodes; that cap is the real protection against a host out-of-memory kill.
  A recreate deletes the old cluster before the installer runs, so the check
  sees the freed memory, but a refused recreate leaves no cluster. Run
  `./install.sh plan --resource-check enforce` with the same flags first
  (issue #1063 tracks doing that, with the running cluster credited, in the
  role before the delete). See [host resource budget](kind-node-resources.md#host-resource-budget).
- kind cannot add workers or the shared mount to an existing cluster. To
  change `workers` or `shared-storage`, recreate the cluster; the installer
  refuses the change otherwise.
- The installer runs as a background job so that the allowlist can be updated
  while it runs. If the playbook is killed, the installer keeps running; its
  log is the path printed by the playbook, and the cluster lock keeps a rerun
  from starting a second installer until it ends.
- The dependency work claim is filled from a backup or from the Tekton cache
  (after the Tekton fill).
  Filling it with a dedicated `maven-dependencies` run is the manual
  procedure in [dependency cache](dependency-cache.md#3-ai-sdlc-verification-with-a-sealed-cache).
- Model upstream files, project manifests and cache backups are prepared by
  the operator, and the playbooks only reference them.

## Tests

The `ansible` workflow runs on changes under `deploy/ansible/`. It
syntax-checks every playbook and runs `ansible-lint` (production profile).
It also runs the tests in `tests/`:
- `test_local_evaluation.py` covers:
  - the allowlist merge, backup pruning, the node and gateway discovery, the
    volume path mapping and the installer flag filter;
  - the allowlist role against a temporary file: add, unchanged rerun, the
    refusal to prune without discovery, check mode, and mode preservation;
  - the report template.
- `test_playbook_guards.py` runs the real playbooks against stub host tools
  (`tests/stub_tool.py`: podman, kind, kubectl, systemctl, gh,
  `dependency_cache_install.py`), stub evaluation tools
  (`tests/stub_eval_tool.py`), a temporary `XDG_STATE_HOME` and a fake
  installer. It covers:
  - every recreate guard: confirmation, marker, cluster UID, shared mount,
    symbolic links in the path, `--one-file-system`, check mode, the
    installer lock;
  - the cluster-name check and the derived state paths;
  - restart only when needed, mode preservation, and pruning that keeps live
    nodes and the gateway;
  - caches: shared storage required, a claim bound elsewhere, a directory
    symbolic link, restore once, forced restore over planted links, never
    sealing an empty cache, and leaving a sealed one alone;
  - the Tekton fill: after a restore and before the dependency seed (the
    seed holds what the fill added), per supported module of the catalog,
    rerun after an interrupted fill without restoring again, the seed refused
    while a fill is pending, the opt-out (also over a pending top-up), the
    catalog checked before the restore and the opt-out rerun after it, a
    mirror URL refused with a repository manager, and the first fill of an
    empty cache without a backup;
  - the re-arm opt-in, the hidden `gh` session, the `site.yml` gates, and the
    allowlist left off by default;
  - the evaluation playbooks: one repository creation and an idempotent
    reseed, the refusal of an unrecorded or vanished repository, check mode,
    one battery per cell (a partial report kept), the joined report from the
    measurement and the console (kept on rerun, rebuilt from saved
    documents), the release-lock checks, and the installer through
    `eval_repos.py install`;
  - the read-only measurement transaction.

```bash
python3 -m unittest discover -s deploy/ansible/local-evaluation/tests -v
```
