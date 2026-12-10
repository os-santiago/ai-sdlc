# Database backup and restore

The runtime keeps its durable state in one PostgreSQL database: the intake
journal, the work queues, the execution and review records, and the
transactional outbox. The chart can back this database up on a schedule. The
backup is off by default. This page explains how to turn it on, check a
backup, restore it into a fresh installation, and test the restore.

## Names used on this page

The chart names its backup objects `<fullname>-backup`. `<fullname>` is the
chart's full name: `fullnameOverride` when set, otherwise derived from the
release name. The local installer sets `fullnameOverride: ai-sdlc` and the
namespace `ai-sdlc-runtime`, so the examples use `ai-sdlc-backup` and
`ai-sdlc-runtime`. These names hold only with `fullnameOverride: ai-sdlc`.
Find yours with:

```bash
kubectl -n <namespace> get cronjob -l app.kubernetes.io/component=backup
```

The examples also select the release's pods with
`app.kubernetes.io/instance=ai-sdlc`. Use your release name there.

## How the backup works

With `backup.enabled`, the chart renders three objects:

- A CronJob, `<fullname>-backup`. Each run calls `pg_dump --format=custom`
  and writes one file, `ai-sdlc-<UTC time>.dump`, to the backup volume, with
  a `.sha256` checksum file next to it.
- A PersistentVolumeClaim, `<fullname>-backup`, unless you name an existing
  one. Helm keeps it when you uninstall the release.
- A NetworkPolicy, `<fullname>-backup`, with `networkPolicy.enabled`. The
  backup pod accepts no traffic. It can reach only DNS and the database.

Each run is safe to interrupt:

1. It takes a lock on the volume (a `.ai-sdlc-backup.lock` directory). If
   another backup or restore holds it, the run fails and touches nothing.
   If the directory cannot be created for another reason, such as a full
   volume, the run fails with `cannot create the volume lock` and the
   error, not with a held lock. Creating the directory is not enough to own
   it: some `mkdir`
   implementations, such as uutils coreutils (the default on Ubuntu 26.04),
   report success to every run that races to create it. Each run first
   writes a random token to a file beside the lock; on a full or read-only
   volume that write fails with `cannot write the lock token to the backup
   volume` before the lock is touched. The owner is the one run whose token
   file is then hard-linked as the lock's `owner` file. A hard link is
   atomic and fails if the name exists, also on NFS (including NFSv2, where
   an exclusive create is not). The others fail with `another backup or
   restore holds the volume lock`. A claim that fails for another reason
   removes the empty lock directory and reports the error. **The backup
   volume must support hard links.** On one that does not, such as SMB/CIFS
   or some FUSE file systems, every run fails safely with `cannot take the
   volume lock: ln: …` and no backup is taken; use a volume with POSIX
   semantics (block storage, NFS). On exit, a run removes the lock only
   while the `owner` file still holds its own token, so a run that lost its
   lock never removes another run's lock. It first renames the lock to
   `.ai-sdlc-backup.removing-<random>` and then deletes that, so a run that
   takes the volume meanwhile never loses its new lock; the owner of the
   lock deletes such a directory if a killed run left one.
   The owner's token carries its own deadline: its start time plus its
   Job's `backup.activeDeadlineSeconds`. A run killed at any point after it
   owns the lock therefore leaves a lock with its deadline. No run
   outlives its deadline, so a lock five minutes past it was left by a
   killed run, and the next run removes it. A lock written by an older
   chart version keeps its deadline in a `deadline` file, which is still
   read. A lock without a readable deadline (a run killed between creating
   the directory and claiming it) is removed only when it is a day old. Runs that find a lock to remove take turns: each takes an
   exclusive `flock` on `.ai-sdlc-backup.reclaim` first, so only one of them
   can remove it and take the volume, and none removes another run's new
   lock. A run that cannot take that `flock` fails and touches nothing. On
   storage that refuses `flock`, a lock left by a killed run is never
   removed by a run; remove it by hand (see
   [A lock left by a killed run](#a-lock-left-by-a-killed-run)). On storage
   that enforces `flock` only within one node, such as NFS mounted with
   `local_lock` or `nolock`, two runs on different nodes can both take it
   and both remove the same stale lock; keep the backup volume
   `ReadWriteOnce` there.
2. It removes temporary files a killed run left behind, then writes the dump
   to a new hidden temporary file.
3. It reads the whole new file with `pg_restore --file=/dev/null`. This
   reads every data block, so a truncated or corrupt file fails and is
   deleted. (`pg_restore --list` is not enough: it reads only the table of
   contents at the start of the file.)
4. It writes the file's SHA-256 checksum, then renames the file to its final
   name. A file with the final name is always complete.
5. It deletes the oldest backups, so that only the newest
   `backup.retention` files stay. It never deletes the file it just wrote,
   even if the clock went back, and never deletes other files. A failed run
   deletes nothing.

The backup connects as the database's bootstrap owner, the same role the
schema migrator uses. It reads the owner's URL from the database Secret
(`postgres.databaseURLSecret`, or `<clusterName>-app` with CloudNativePG)
through a `secretKeyRef`. No secret value goes into Helm values. The script
moves the password from the URL into `PGPASSWORD`, so it never appears on a
command line or in the log.

The pod runs with a restricted security context: non-root, a read-only root
filesystem with an `emptyDir` for `/tmp`, all capabilities dropped, the
`RuntimeDefault` seccomp profile, and no service account token. It uses the
namespace's `default` ServiceAccount, which needs no permission. Outside
OpenShift it runs as UID and GID 70, the PostgreSQL image's `postgres` user.
With `openshift.enabled` the chart sets no UID, so the `restricted-v2` SCC
assigns one from the namespace range.

Backup files have mode `0640`: the writing user can read and write them, and
the volume's group (the pod's `fsGroup`) can read them. Other users cannot.
Group read lets a pod that runs with the same `fsGroup` but another UID, such
as the inspect pod below, read a backup without being able to change it.

## Enable the backup

Add a `backup` block to your values and upgrade the release:

```yaml
backup:
  enabled: true
  schedule: "17 2 * * *"   # daily at 02:17
  timeZone: Etc/UTC
  retention: 7             # keep the newest seven files
  storage:
    existingClaim: ""      # or the name of a claim you created
    size: 5Gi
    storageClass: ""       # empty uses storage.storageClass, else the cluster default
    accessMode: ReadWriteOnce  # see storage.md
```

Other settings, with their defaults:

| Value | Default | Meaning |
|---|---|---|
| `backup.image` | `postgres.local.image` | The `pg_dump` image. It must be pinned by digest. |
| `backup.startingDeadlineSeconds` | `600` | A run that cannot start this long after its schedule is skipped. |
| `backup.backoffLimit` | `1` | Retries of a failed run. |
| `backup.activeDeadlineSeconds` | `3600` | Deadline of one run, retries included. The chart passes it to the script as `BACKUP_LOCK_STALE_SECONDS`, and the run records it in the volume lock. |
| `backup.resources` | 50m/64Mi requested, 1 CPU/512Mi limit | Container resources. |

The CronJob uses `concurrencyPolicy: Forbid`, so it never starts a scheduled
run while one is active. `Forbid` does not cover a Job you create by hand
from the CronJob; the volume lock does.

### A lock left by a killed run

A run that is killed without running its exit handler leaves its lock: for
example a pod that was evicted, OOM-killed, or lost with its node. The Job's
retry (`backup.backoffLimit`), the next scheduled runs and a restore all fail
with `another backup or restore holds the volume lock` until that pod's
deadline plus 300 seconds: at most `backup.activeDeadlineSeconds` + 300
seconds after it started. After that, the next run removes the lock and
proceeds.

To recover sooner, first pause the schedule, so that no new run can take
the lock while you remove it, and create no Job by hand until you are done.
Then make sure no backup or restore pod is still running:

```bash
kubectl -n ai-sdlc-runtime patch cronjob ai-sdlc-backup -p '{"spec":{"suspend":true}}'
kubectl -n ai-sdlc-runtime get pods -l app.kubernetes.io/component=backup
```

When that lists no running pod, create the inspect pod below without
`readOnly` (in both places), run
`kubectl -n ai-sdlc-runtime exec ai-sdlc-backup-inspect -- rm -rf /backup/.ai-sdlc-backup.lock`,
delete the pod, and resume the schedule with `"suspend":false` (unless it was
paused before you started).

Size the volume for `retention` dumps plus one. A custom-format dump is
compressed and is usually much smaller than the database.

The volume is in the same cluster as the database. It does not protect
against losing the cluster or its storage. Copy backups somewhere else on a
schedule (see [Verify a backup](#verify-a-backup)).

### Bundled, CloudNativePG and external databases

The backup always targets the database the components use:

- **Bundled PostgreSQL** (`postgres.local.enabled`). The default image is the
  server's own image, so `pg_dump` has the same major version. The
  NetworkPolicy allows the bundled PostgreSQL pod on port 5432.
- **CloudNativePG.** The backup reads `uri` from the operator's
  `<clusterName>-app` Secret. Set `backup.image` to a PostgreSQL image with
  the cluster's major version.
- **External PostgreSQL.** The backup reads `postgres.databaseURLSecret`,
  like the migrator. Set `backup.image` to an image whose `pg_dump` major
  version is the same as the server's or newer.

With CloudNativePG or an external server, the NetworkPolicy allows
`networkPolicy.databaseEgressCIDRs` on port 5432, as for the components. Set
it to the database address. The port is fixed: the chart's policies open
only 5432, so an external server on another port is not reachable with
`networkPolicy.enabled`.

### The owner URL

The URL has the form `postgresql://<user>:<password>@<host>[:<port>]/<database>[?<parameters>]`.
The script splits it as follows:

- The password is percent-decoded (RFC 3986), so any character works when
  encoded: `/` as `%2F`, `@` as `%40`, `:` as `%3A`, `%` as `%25`, `?` as
  `%3F`, `#` as `%23`, a space as `%20`. Encoding is always safe.
- Raw `@` and `:` in the password also work.
- A raw `/`, `?` or `#` in the user name or password is refused. Each ends
  the host part (RFC 3986), so the password could land in the URL or be sent
  to the wrong host. Encode them.
- A raw `@` after the host, for example in a parameter value such as
  `application_name=a@b`, is refused for the same reason. Encode it as `%40`.
- A raw `@` in the user name is refused. libpq ends the user name at its
  first `@` and reads the rest as hosts, so the password would go to a host
  taken from the user name. Write `@` in a user name as `%40`.
- A comma-separated host list (`h1:5432,h2:5432`) passes, as for libpq and
  the components. The password goes to each host libpq tries.
- An invalid escape (such as `%2` or `%zz`) and an encoded NUL (`%00`) are
  refused.
- Query parameters pass only from an allowlist of non-secret ones:
  `sslmode`, `sslrootcert`, `sslcrl`, `sslsni`, `connect_timeout`,
  `application_name`, `target_session_attrs`, `gssencmode`,
  `channel_binding` and the `keepalives` settings. libpq decodes parameter
  names, so the script decodes and lower-cases each name before it checks
  it. Any other parameter is refused, including `password`, however it is
  spelled or encoded (for example `%70assword`). Put the password in the
  URL's user part instead.
- The user name, host, port, database and allowlisted parameter values go
  to the PostgreSQL tools as written. Encode reserved characters in the
  user name (`@` as `%40`, `:` as `%3A`, `/` as `%2F`).

A refusal names the problem but never prints any part of the URL. The
installer's and CloudNativePG's generated passwords need no encoding.

TLS: the script passes the allowlisted TLS parameters to `pg_dump`.
`sslmode=require` encrypts the connection without checking the server's
certificate. `verify-ca` and `verify-full` need a CA file, and the chart
does not mount one. Verified TLS to an external database is not covered yet
(audit gap 5.5, see [Helm chart installation](helm-chart-install.md)).

### Roles and row-level security

The tables use row-level security, and most of them force it on their owner
too. `pg_dump` and `pg_restore` turn row security off for their session, so
the backup role must be a superuser or have `BYPASSRLS`. The migrator already
requires this of the bootstrap owner. If the role lacks it, `pg_dump` fails
and no file is written. It never writes a partial dump.

## Check that backups run

```bash
kubectl -n ai-sdlc-runtime get cronjob ai-sdlc-backup
kubectl -n ai-sdlc-runtime get jobs -l app.kubernetes.io/component=backup
kubectl -n ai-sdlc-runtime logs job/<job name>
```

A successful run logs `backup: wrote <file> (<n> bytes)` and `backup: done`.
To take a backup now, start a Job from the CronJob:

```bash
kubectl -n ai-sdlc-runtime create job ai-sdlc-backup-manual --from=cronjob/ai-sdlc-backup
```

## Verify a backup

Start a short-lived pod that mounts the backup volume read-only. It uses the
CronJob's image and the claim the CronJob actually mounts, which is
`backup.storage.existingClaim` when you set one. It needs no database
access:

```bash
image="$(kubectl -n ai-sdlc-runtime get cronjob ai-sdlc-backup \
  -o jsonpath='{.spec.jobTemplate.spec.template.spec.containers[0].image}')"
claim="$(kubectl -n ai-sdlc-runtime get cronjob ai-sdlc-backup \
  -o jsonpath='{.spec.jobTemplate.spec.template.spec.volumes[?(@.name=="backup")].persistentVolumeClaim.claimName}')"
[ -n "$image" ] && [ -n "$claim" ] || echo "cannot read the CronJob's image or claim; stop here" >&2
kubectl -n ai-sdlc-runtime apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: ai-sdlc-backup-inspect
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 70        # omit the three IDs on OpenShift
    runAsGroup: 70
    fsGroup: 70
    seccompProfile: {type: RuntimeDefault}
  containers:
    - name: inspect
      image: ${image}
      command: [sleep, "3600"]
      securityContext:
        allowPrivilegeEscalation: false
        capabilities: {drop: [ALL]}
        readOnlyRootFilesystem: true
      volumeMounts: [{name: backup, mountPath: /backup, readOnly: true}]
  volumes:
    - name: backup
      persistentVolumeClaim: {claimName: ${claim}, readOnly: true}
EOF
kubectl -n ai-sdlc-runtime wait --for=condition=Ready pod/ai-sdlc-backup-inspect
```

The claim is `ReadWriteOnce`. If the pod stays pending, the volume is
attached to another node; wait for the running backup Job to finish.

List the backups, check one file's checksum, read the whole file, then list
its table of contents:

```bash
file=ai-sdlc-20261125T021700Z.dump
kubectl -n ai-sdlc-runtime exec ai-sdlc-backup-inspect -- ls -l /backup
kubectl -n ai-sdlc-runtime exec ai-sdlc-backup-inspect -- sh -c "cd /backup && sha256sum -c $file.sha256"
kubectl -n ai-sdlc-runtime exec ai-sdlc-backup-inspect -- pg_restore --file=/dev/null "/backup/$file"
kubectl -n ai-sdlc-runtime exec ai-sdlc-backup-inspect -- \
  pg_restore --list "/backup/$file" | grep -E 'TABLE DATA|POLICY|ROW SECURITY' | head
```

`pg_restore --file=/dev/null` reads every data block and fails on a truncated
or corrupt file. `pg_restore --list` reads only the table of contents, so it
passes on a file cut short; use it to see what the archive holds, not to
prove it is complete. A good archive lists one `TABLE DATA` entry per table,
plus the `ROW SECURITY` and `POLICY` entries.

Copy a backup and its checksum off the cluster, then delete the pod:

```bash
kubectl -n ai-sdlc-runtime exec ai-sdlc-backup-inspect -- cat "/backup/$file" > "$file"
kubectl -n ai-sdlc-runtime exec ai-sdlc-backup-inspect -- cat "/backup/$file.sha256" > "$file.sha256"
sha256sum -c "$file.sha256"
kubectl -n ai-sdlc-runtime delete pod ai-sdlc-backup-inspect
```

A dump holds every workflow record. Store copies with the same care as the
database.

## Restore into a fresh installation

A restore replaces every table, row, privilege and policy in the database
with the archive's contents. It runs as one transaction: it applies
completely or not at all.

Restore into the chart version that took the backup. Upgrade afterwards, as
usual; the migrator then applies the newer migrations. Restoring an archive
into a newer installation's schema, or into an older chart, is not supported.

1. **Install.** Install the same chart version with the same values, with
   `backup.enabled` set. Use the original installation's authority policy and
   identity Secrets if you still have them (see
   [What is not backed up](#what-is-not-backed-up)). Wait for the migrator Job
   to complete. It creates the schema and one login role per component.

2. **Stop the runtime.** Record each Deployment's replica count, scale every
   component to zero, and pause the backup schedule:

   ```bash
   kubectl -n ai-sdlc-runtime get deployment -l app.kubernetes.io/instance=ai-sdlc \
     -o jsonpath='{range .items[*]}{.metadata.name}={.spec.replicas}{"\n"}{end}' > replicas.txt
   kubectl -n ai-sdlc-runtime scale deployment -l app.kubernetes.io/instance=ai-sdlc --replicas=0
   kubectl -n ai-sdlc-runtime patch cronjob ai-sdlc-backup -p '{"spec":{"suspend":true}}'
   kubectl -n ai-sdlc-runtime wait --for=delete pod --timeout=300s \
     -l 'app.kubernetes.io/instance=ai-sdlc,app.kubernetes.io/component notin (postgres,migrator,backup)'
   ```

   `replicas.txt` keeps the counts the chart rendered. Some are 0 on
   purpose, for example the intake with `runtime.intakePaused` or every
   component with `runtime.paused`.

   PostgreSQL keeps running. The restore refuses to start while any component
   role (`aisdlc_*`) is still connected.

3. **Put the file on the backup volume.** Skip this step if the new
   installation uses the old backup claim (`backup.storage.existingClaim`).
   Otherwise create the inspect pod above without `readOnly` (in both places)
   and copy the file and its checksum in. Keep their names. Check the copy
   before you delete the pod:

   ```bash
   file=ai-sdlc-20261125T021700Z.dump
   kubectl -n ai-sdlc-runtime cp "$file" "ai-sdlc-backup-inspect:/backup/$file"
   kubectl -n ai-sdlc-runtime cp "$file.sha256" "ai-sdlc-backup-inspect:/backup/$file.sha256"
   if kubectl -n ai-sdlc-runtime exec ai-sdlc-backup-inspect -- sh -c "cd /backup && sha256sum -c $file.sha256"; then
     kubectl -n ai-sdlc-runtime delete pod ai-sdlc-backup-inspect
   else
     echo "the copy does not match its checksum; copy it again" >&2
   fi
   ```

   `kubectl cp` needs `tar` in the pod; the PostgreSQL image has it. Do not
   pipe the file into `kubectl exec -i ... -- sh -c "cat > ..."`: on a kind
   cluster that cut a 320691-byte backup to 196608 bytes without an error.
   If the check fails, the pod stays: repeat the two `kubectl cp` commands
   and the check.

4. **Restore.** Set `file` to the backup to restore and check it. Then create
   a Job from the CronJob with `BACKUP_MODE=restore` and `RESTORE_FILE`. The
   Job runs the same script, with the same Secret reference, security context
   and network policy. These commands are for bash:

   ```bash
   file=ai-sdlc-20261125T021700Z.dump
   if [[ "$file" =~ ^ai-sdlc-[0-9]{8}T[0-9]{6}Z\.dump$ ]]; then
     kubectl -n ai-sdlc-runtime create job ai-sdlc-restore --from=cronjob/ai-sdlc-backup \
         --dry-run=client -o yaml \
       | kubectl set env --local -f - BACKUP_MODE=restore RESTORE_FILE="$file" -o yaml \
       | kubectl -n ai-sdlc-runtime apply -f -
   else
     echo "file must name a backup, such as ai-sdlc-20261125T021700Z.dump; stop here" >&2
   fi
   ```

   The script never infers a restore. The CronJob sets `BACKUP_MODE=backup`.
   With `BACKUP_MODE=restore` and an empty or malformed `RESTORE_FILE` the
   Job fails without touching the database. With `BACKUP_MODE=backup` and a
   `RESTORE_FILE`, it also fails, and takes no backup.

   The Job takes the volume lock. When `$file.sha256` is present, it
   compares the file's SHA-256 with the first field of that file and ignores
   the file name recorded there. It reads the whole file with
   `pg_restore --file=/dev/null`,
   and checks that no component is connected. Then it runs
   `pg_restore --clean --if-exists --no-owner --single-transaction --exit-on-error`.
   On failure the transaction rolls back and the database keeps its previous
   contents.

   The Job inherits the CronJob's `activeDeadlineSeconds` and the matching
   `BACKUP_LOCK_STALE_SECONDS`. If a large restore needs more time and you
   raise the Job's `activeDeadlineSeconds`, raise `BACKUP_LOCK_STALE_SECONDS`
   to the same value: add `BACKUP_LOCK_STALE_SECONDS=<seconds>` to the
   `kubectl set env` line. Otherwise the lock records the shorter deadline,
   and a backup started after it plus 300 seconds would remove the lock
   while the restore still runs.

   Run this step and step 5 in the same shell: step 5 reads `$restored`,
   which this step sets.

   Wait until the Job completes or fails. The Job fails by itself at
   `backup.activeDeadlineSeconds`, so this loop ends. A failed read is
   retried; after six in a row (about a minute) the loop stops with
   `restored: no` and asks you to check the Job, which may still be running.
   The first read is retried the same way, and only an API answer of
   `NotFound` counts as a Job that does not exist:

   ```bash
   restored=no
   exists=unknown
   for attempt in 1 2 3 4 5 6; do
     if out="$(kubectl -n ai-sdlc-runtime get job ai-sdlc-restore -o name 2>&1)"; then
       exists=yes; break
     fi
     case "$out" in *NotFound*) exists=no; break ;; esac
     sleep 10
   done
   if [ "$exists" = yes ]; then
     errors=0
     while [ "$errors" -lt 6 ]; do
       if state="$(kubectl -n ai-sdlc-runtime get job ai-sdlc-restore \
           -o jsonpath='{range .status.conditions[?(@.status=="True")]}{.type}{" "}{end}')"; then
         errors=0
         case " $state " in
           *" Complete "*) restored=yes; break ;;
           *" Failed "*) break ;;
         esac
       else
         errors=$((errors + 1))
       fi
       sleep 10
     done
     [ "$errors" -lt 6 ] || echo "cannot read the restore Job; check it before you go on" >&2
     kubectl -n ai-sdlc-runtime logs job/ai-sdlc-restore
   elif [ "$exists" = no ]; then
     echo "the restore Job does not exist; check the create command above" >&2
   else
     echo "cannot read the restore Job; check it before you go on" >&2
   fi
   echo "restored: $restored"
   ```

   Success logs `backup: restored <file>`. If `restored` is `no`, stop here
   and keep the components at zero until a restore completes:

   - If the loop printed `cannot read the restore Job`, the restore may still
     be running. Do not delete the Job; check it with
     `kubectl -n ai-sdlc-runtime get job ai-sdlc-restore` and rerun this
     step's wait loop once the API answers again.
   - If the loop printed `the restore Job does not exist`, fix the create
     command above and run this step again.
   - If the Job failed, read the log, fix the cause, delete the Job and repeat
     this step. A deleted restore rolls back its single transaction, but a pod
     that was killed keeps the volume lock until its deadline plus 300 seconds
     (see "A lock left by a killed run" above).

5. **Start the runtime.** In the shell of step 4, and only after
   `restored: yes`: delete the Job, give each Deployment back its recorded
   replica count from `replicas.txt` (step 2), and resume the schedule:

   ```bash
   if [ "$restored" = yes ]; then
     kubectl -n ai-sdlc-runtime delete job ai-sdlc-restore
     while IFS='=' read -r name count; do
       kubectl -n ai-sdlc-runtime scale deployment "$name" --replicas="$count"
     done < replicas.txt
     kubectl -n ai-sdlc-runtime patch cronjob ai-sdlc-backup -p '{"spec":{"suspend":false}}'
   fi
   ```

   Do not scale every Deployment to 1: that would start an intake the
   values pause.

   The next backups count the restored file toward `backup.retention` like
   any other, so they may prune it. Keep the copy you restored from.

### What restore does with roles and row-level security

- **Roles.** Login roles belong to the PostgreSQL server, not to one
  database. A dump never contains them or their passwords. The new
  installation's migrator created the component roles, with the passwords in
  the new installation's Secrets. The restore keeps those roles unchanged, so
  the components connect with their current Secrets.
- **Privileges.** The archive holds each role's table and column grants.
  The restore applies them by role name, so each component gets exactly the
  access it had at backup time.
- **Row-level security.** The archive holds each table's `ENABLE` and
  `FORCE ROW LEVEL SECURITY` flags and every policy. `pg_restore` loads the
  rows first and applies the flags and policies after. The restoring role
  needs superuser or `BYPASSRLS`, as for the backup.
- **Ownership.** `--no-owner` makes the restoring role, the bootstrap owner,
  the owner of every restored object, as the migrator would.

## What is not backed up

The backup holds only the runtime database. It does not hold:

- **Forge state.** Issues, comments, branches and pull requests live on the
  forge (GitHub). The restored journal does not know about anything done on
  the forge after the backup, such as a pull request the runtime opened or
  merged.
- **Images and registry content.** Runtime images, built candidate images
  and registry contents are not backed up. Keep the image lock and use
  digest-pinned images, so a reinstall pulls the same bytes.
- **Kubernetes objects.** Secrets, ConfigMaps, Helm values, the authority
  policy and the identity Secrets are not in the dump. Keep a secured copy
  of the values and of the Secrets in the
  [Secret contract](helm-chart-secret-contract.md). A restore into an
  installation with newly generated identity Secrets was tested (see
  [Test the restore](#test-the-restore)). A restore with a new authority
  policy has not been tested.
- **In-flight pods and workspaces.** Sandbox pods, their workspaces and
  model gateway state are not backed up. Work that was running at backup
  time comes back only as its database records. How each loop recovers
  such work after a restore has not been tested.
- **Logs and metrics.**

## Test the restore

Test the backup logic without a cluster:

```bash
python3 -m unittest discover -s tools -p test_helm_chart_backup.py -v
```

These tests render the chart and run the backup script against stub
`pg_dump`, `pg_restore` and `psql` commands. They check:

- the atomic write, the checksum, the file mode and the retention;
- that a truncated archive is refused;
- the volume lock: concurrent runs, the deadline in the owner's token
  (also after the owner is killed), older locks with a `deadline` file,
  legacy locks, runs that find the same stale lock at once, a `mkdir` that
  reports success to every racing run, a lock taken by another run while
  this run removes its released lock, a run that loses its lock, a full
  volume when the token or the claim is written, and a lock directory that
  cannot be created;
- that a restore compares the file's own hash with its `.sha256` file;
- the query parameter allowlist and the explicit `BACKUP_MODE`;
- the refusal while a component is connected;
- that the password never reaches a command line or the output, for every
  URL form above.

Rehearse a real restore before you need one, at least after each chart
upgrade:

1. Install the same chart version into a scratch namespace or cluster.
2. Copy a recent production backup off the cluster, as above.
3. Follow [Restore into a fresh installation](#restore-into-a-fresh-installation)
   in the scratch installation.
4. Compare the two databases. For example, as the owner, count the rows of
   `schema_migrations` and of the queue tables in both. Then check that the
   components become ready.
5. Delete the scratch installation and its backup claim.

The script was also run outside a cluster, against the bundled PostgreSQL
image, with a table that forces row-level security:

- Three backups with retention 2 kept two files, each with a valid checksum.
- The same backup and restore worked with `/@:%?#` in the password, sent
  percent-encoded in the URL.
- A copy of a backup cut to half its size passed `pg_restore --list` and
  failed `pg_restore --file=/dev/null`. A restore of it was refused.
- A restore into a fresh database with the role pre-created was refused
  while that role was connected. After the session ended, the restore brought
  back every row, the forced row-level security, the policy and the grant.
  The role then saw only its own rows.

Observed on 2026-12-01 on two disposable single-node kind clusters (Podman),
each installed with `./install.sh local` in maintenance mode. The namespace
enforces the Kubernetes Pod Security `restricted` level, which the installer
sets:

- Backups ran on the schedule (`*/2 * * * *`, retention 2). Three scheduled
  runs each took 4 to 6 seconds and wrote a 320691-byte archive; the third
  pruned the oldest. Each file had mode `0640`, passed `sha256sum -c` and
  `pg_restore --file=/dev/null`, and listed 77 `TABLE DATA`, 228 `POLICY`
  and 61 `ROW SECURITY` entries.
- A lock with a deadline 400 seconds past was refused while another process
  held the `flock` on `.ai-sdlc-backup.reclaim`, then removed by the next
  run once it was released.
- The first cluster held 25 synthetic rows in `intake_cursors` and 37
  `schema_migrations` rows. Its backup was copied off the cluster and the
  cluster was deleted.
- A second, fresh cluster had newly generated database and identity
  Secrets. The restore followed steps 1 to 5 above in one shell. The first
  copy into the volume, piped through `kubectl exec -i`, was cut short; the
  restore Job refused it with `does not match its checksum` and the
  database was not touched. After copying with `kubectl cp`, the restore
  completed. The row counts of every table, a hash of the synthetic rows,
  the 61 tables with forced row-level security, the 228 policies, the 638
  table grants and the nine component roles matched the first cluster.
- After step 5, the six components became ready with no restart and no
  error in their logs, and connected with the new Secrets. A migrator re-run
  applied nothing. The next scheduled backup completed.
- A backup Job run with an arbitrary UID (1000680000), group 0 and that
  `fsGroup`, as OpenShift's `restricted-v2` SCC would assign, also
  completed.

OpenShift itself was not available: admission by the `restricted-v2` SCC
and OpenShift storage remain untested beyond the rendered pod spec.
