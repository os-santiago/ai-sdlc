# Scheduled PostgreSQL backup and operator-started restore
# (docs/operations/backup-and-restore.md). POSIX sh: it runs under the
# PostgreSQL image's busybox shell.
#
# Inputs (environment):
#   BACKUP_MODE                "backup" (the CronJob) or "restore" (an
#                              operator's restore Job). Required: a restore is
#                              never inferred from another variable.
#   DATABASE_URL               the bootstrap owner's postgresql:// URL, from a Secret
#   BACKUP_DIR                 the backup volume
#   BACKUP_RETENTION           how many complete backups to keep (at least 1)
#   BACKUP_LOCK_STALE_SECONDS  this run's deadline (the Job's
#                              activeDeadlineSeconds), recorded in the lock
#   RESTORE_FILE               with BACKUP_MODE=restore only: the backup file
#                              name to restore
#
# The password never reaches a command line or the log. It is split from the
# URL, percent-decoded into PGPASSWORD, and the PostgreSQL tools receive the
# URL without it, rebuilt with only allowlisted query parameters. Any URL the
# script cannot split safely is refused without being echoed.
set -eu
# Owner read-write, group read: a pod running with the volume's fsGroup can
# read a backup (for example the inspect pod in the runbook), nobody else can.
umask 027

fail() {
  echo "backup: $*" >&2
  exit 1
}

mode="${BACKUP_MODE:-}"
case "$mode" in
  backup)
    [ -z "${RESTORE_FILE:-}" ] || fail "RESTORE_FILE is set but BACKUP_MODE is backup; set BACKUP_MODE=restore to restore"
    ;;
  restore)
    [ -n "${RESTORE_FILE:-}" ] || fail "BACKUP_MODE=restore needs RESTORE_FILE"
    case "$RESTORE_FILE" in
      ai-sdlc-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]T[0-9][0-9][0-9][0-9][0-9][0-9]Z.dump) ;;
      *) fail "RESTORE_FILE must name a backup file" ;;
    esac
    ;;
  *) fail "BACKUP_MODE must be backup or restore" ;;
esac

dir="${BACKUP_DIR:?BACKUP_DIR is required}"
retention="${BACKUP_RETENTION:?BACKUP_RETENTION is required}"
stale="${BACKUP_LOCK_STALE_SECONDS:-3600}"
case "$retention" in
  '' | *[!0-9]* | 0*) fail "BACKUP_RETENTION must be a positive integer" ;;
esac
case "$stale" in
  '' | *[!0-9]* | 0*) fail "BACKUP_LOCK_STALE_SECONDS must be a positive integer" ;;
esac
[ -d "$dir" ] || fail "backup directory is missing"
[ -w "$dir" ] || fail "backup directory is not writable"

# Percent-decode $1 (RFC 3986) into $decoded. $2 names the part in errors,
# which never include the input.
decode() {
  undecoded="$1"
  decoded=""
  while [ -n "$undecoded" ]; do
    case "$undecoded" in
      %[0-9A-Fa-f][0-9A-Fa-f]*)
        hex="${undecoded#%}"
        hex="${hex%"${hex#??}"}"
        undecoded="${undecoded#%??}"
        [ "$hex" != 00 ] || fail "DATABASE_URL has an encoded NUL in its $2"
        char="$(printf "\\$(printf '%03o' "0x$hex")x")"
        decoded="$decoded${char%x}"
        ;;
      %*) fail "DATABASE_URL has an invalid percent escape in its $2" ;;
      *)
        rest_="${undecoded#?}"
        decoded="$decoded${undecoded%"$rest_"}"
        undecoded="$rest_"
        ;;
    esac
  done
  unset undecoded hex char rest_
}

# --- Split the URL. Messages below never include any part of it. ---
uri="${DATABASE_URL:?DATABASE_URL is required}"
case "$uri" in
  postgresql://* | postgres://*) ;;
  *) fail "DATABASE_URL must be a postgresql:// URL" ;;
esac
scheme="${uri%%://*}"
rest="${uri#*://}"
# The authority ends at the first "/", "?" or "#" (RFC 3986). An "@" after it
# means the user name or password holds one of those characters raw, or the
# path or query holds a raw "@": either way the split could send the password
# to the wrong host or leave it in the URL. Refuse instead.
authority="${rest%%[/?#]*}"
path="${rest#"$authority"}"
case "$path" in
  *@*) fail "DATABASE_URL has a raw '/', '?' or '#' in its user name or password, or a raw '@' after its host; percent-encode them as %2F, %3F, %23 and %40" ;;
esac
case "$authority" in
  *@*)
    userinfo="${authority%@*}"
    hostport="${authority##*@}"
    ;;
  *)
    userinfo=""
    hostport="$authority"
    ;;
esac
case "$userinfo" in
  *:*)
    user="${userinfo%%:*}"
    encoded="${userinfo#*:}"
    ;;
  *)
    user="$userinfo"
    encoded=""
    ;;
esac
# The password may hold a raw "@": the user information ends at the last
# one. The user name may not: it goes to libpq as written, and libpq ends the
# user name at its first "@" and reads the rest as hosts, so the password
# would be sent to a host taken from the user name.
case "$user" in
  *@*) fail "DATABASE_URL has a raw '@' in its user name; percent-encode it as %40" ;;
esac
# The authority was cut at the first "/", "?" or "#", so only an empty host
# remains to refuse. A comma-separated host list passes, as libpq and the
# components read it: the password goes to each host libpq tries.
[ -n "$hostport" ] || fail "DATABASE_URL has no host"

# Host, port and database, then the query. libpq decodes parameter names, so
# a name is decoded before it is checked, and only allowlisted, non-secret
# parameters are passed on. Everything else, password included, is refused.
target="$hostport$path"
location="${target%%\?*}"
query="${target#"$location"}"
query="${query#\?}"
allowed=" sslmode sslrootcert sslcrl sslsni connect_timeout application_name target_session_attrs gssencmode channel_binding keepalives keepalives_idle keepalives_interval keepalives_count "
kept=""
set -f
IFS='&'
for parameter in $query; do
  unset IFS
  [ -n "$parameter" ] || continue
  case "$parameter" in
    *=*) ;;
    *) fail "DATABASE_URL has a query parameter without a value" ;;
  esac
  decode "${parameter%%=*}" "query parameter name"
  key="$(printf '%s' "$decoded" | tr 'A-Z' 'a-z')"
  case "$key" in
    password) fail "DATABASE_URL must not carry a password query parameter" ;;
    *[!a-z_]* | '') fail "DATABASE_URL has an unsupported query parameter" ;;
  esac
  case "$allowed" in
    *" $key "*) ;;
    *) fail "DATABASE_URL has an unsupported query parameter; allowed:$allowed" ;;
  esac
  kept="$kept${kept:+&}$key=${parameter#*=}"
  IFS='&'
done
unset IFS
set +f

decode "$encoded" "password"
password="$decoded"
unset DATABASE_URL uri rest authority userinfo encoded decoded target query parameter key
if [ -n "$password" ]; then
  PGPASSWORD="$password"
  export PGPASSWORD
fi
unset password
conninfo="$scheme://${user:+$user@}$location${kept:+?$kept}"

# Reads every byte of an archive: the table of contents and every data block.
# pg_restore --list alone reads only the table of contents at the start.
archive_complete() {
  pg_restore --file=/dev/null "$1"
}

# --- One backup or restore at a time on this volume. ---
# concurrencyPolicy: Forbid does not cover a Job created by hand from the
# CronJob. The owner's token carries its own deadline (start + its Job's
# activeDeadlineSeconds), so the deadline is in the lock from the moment the
# run owns it: no kill can leave an owned lock without one. No run outlives
# its deadline, so a lock past its deadline plus a margin was left by a
# killed run. Older scripts wrote the deadline to a separate deadline file,
# which is still read. A lock without a readable deadline (from an even older
# script, or a run killed between mkdir and its claim) is reclaimed only
# after a conservative day.
#
# Reclaiming is serialised with flock(1) on a separate file, held only while
# the lock is checked and replaced: two runs that find the same stale lock
# cannot both remove it, and the loser cannot remove the winner's new lock.
# A run that cannot take the reclaim lock (another run is reclaiming, or the
# storage refuses flock) fails without touching the volume lock. The reclaim
# file is opened for writing when this run may write it (NFS emulates flock
# with POSIX locks, which need a writable descriptor for an exclusive lock),
# and read-only otherwise, so a run with another UID in the volume's group
# can still reclaim on local storage.
#
# mkdir alone does not make a run the owner: some mkdir implementations
# (uutils coreutils, the default on Ubuntu 26.04) report success to every
# run that races to create the same directory. The owner is the one run
# whose token file is then hard-linked as the lock's owner file. link(2) is
# atomic and fails if the name exists, also on NFS, and the token is written
# outside the lock first, so a full volume fails that write, visibly,
# before the lock is touched. The volume must support hard links: on one
# that does not (SMB/CIFS, some FUSE file systems) every claim fails with
# "cannot take the volume lock" and no run proceeds. Whatever ln reports,
# the owner file's content decides: a run that finds another run's token
# fails without touching the lock. The exit handler removes the lock only
# while the owner file holds this run's token, so a run that has lost its
# lock never removes another run's lock. $$ is the same in every pod, so the
# token is random.
#
# A lock is removed by renaming it to a name only this run uses, then
# removing that: rm -rf is not atomic, and a run that takes the volume while
# the files are being removed must never lose its new lock to it.
lock="$dir/.ai-sdlc-backup.lock"
margin=300
legacy=86400
now="$(date +%s)"
random="$(od -An -N8 -tx1 /dev/urandom 2> /dev/null | tr -d ' \n')"
[ "${#random}" -eq 16 ] || fail "cannot read a random lock token from /dev/urandom"
token="until-$((now + stale))-$random"
# Not a .partial name: the owner removes partial files, and a run that is
# still writing its token must not lose it. A token file outlives a run only
# if the run is killed between writing it and linking it, and holds no data.
tokenfile="$dir/.ai-sdlc-backup.owner-$random"
removing="$dir/.ai-sdlc-backup.removing-$random"
trap 'rm -f -- "$tokenfile"' EXIT
printf '%s\n' "$token" > "$tokenfile" || true
[ "$(cat "$tokenfile" 2> /dev/null)" = "$token" ] ||
  fail "cannot write the lock token to the backup volume; check that it is writable and not full"
owned() {
  [ "$(cat "$lock/owner" 2> /dev/null)" = "$token" ]
}
release() {
  rm -f -- "$tokenfile"
  if owned; then
    if mv -- "$lock" "$removing" 2> /dev/null; then
      rm -rf -- "$removing" 2> /dev/null || true
    elif owned; then
      rm -rf -- "$lock" 2> /dev/null || true
    fi
  fi
}
# Creates the lock directory. Returns 1 when it already exists, and fails
# when it cannot be created for another reason, such as a full volume: no
# lock is then held by anyone, and saying so would mislead.
make_lock() {
  mkdir_error="$(mkdir -- "$lock" 2>&1)" && return 0
  [ ! -d "$lock" ] || return 1
  # The owner may have released it between the two: try once more.
  mkdir_error="$(mkdir -- "$lock" 2>&1)" && return 0
  [ ! -d "$lock" ] || return 1
  fail "cannot create the volume lock: ${mkdir_error:-mkdir failed}"
}
if ! make_lock; then
  reclaim="$dir/.ai-sdlc-backup.reclaim"
  if [ ! -e "$reclaim" ] || [ -w "$reclaim" ]; then
    exec 9>> "$reclaim"
  else
    [ -r "$reclaim" ] || fail "cannot open the lock reclaim file"
    exec 9< "$reclaim"
  fi
  flock -n 9 || fail "another backup or restore holds the volume lock"
  owner="$(cat "$lock/owner" 2> /dev/null || true)"
  case "$owner" in
    until-[0-9]*-*)
      deadline="${owner#until-}"
      deadline="${deadline%%-*}"
      ;;
    *) deadline="$(cat "$lock/deadline" 2> /dev/null || true)" ;;
  esac
  case "$deadline" in
    '' | *[!0-9]*)
      since="$(stat -c %Y "$lock" 2> /dev/null || echo "$now")"
      deadline=$((since + legacy - margin))
      ;;
  esac
  if [ "$now" -gt $((deadline + margin)) ]; then
    echo "backup: removing a lock whose owner's deadline has passed"
    if mv -- "$lock" "$removing" 2> /dev/null; then
      # A run that takes the volume meanwhile may remove it too.
      rm -rf -- "$removing" 2> /dev/null || true
    else
      rm -rf -- "$lock"
    fi
    make_lock || fail "another backup or restore holds the volume lock"
  else
    fail "another backup or restore holds the volume lock"
  fi
  exec 9>&-
fi
claim_error="$(ln -- "$tokenfile" "$lock/owner" 2>&1)" || true
rm -f -- "$tokenfile"
if ! owned; then
  [ ! -s "$lock/owner" ] || fail "another backup or restore holds the volume lock"
  # No owner file: the claim failed for another reason, such as a full
  # volume or one without hard links. Remove the directory this run
  # created, only while it is empty.
  rmdir -- "$lock" 2> /dev/null || true
  fail "cannot take the volume lock: ${claim_error:-no owner file was created}"
fi
trap 'release' EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
# A run killed while removing a lock leaves the renamed directory behind.
for leftover in "$dir"/.ai-sdlc-backup.removing-*; do
  [ -e "$leftover" ] || continue
  rm -rf -- "$leftover" 2> /dev/null || true
done

if [ "$mode" = restore ]; then
  # Restore: replace the database's objects and rows with the archive's, in
  # one transaction. Refuse while any runtime component is still connected.
  [ -f "$dir/$RESTORE_FILE" ] || fail "$RESTORE_FILE is not on the backup volume"
  if [ -f "$dir/$RESTORE_FILE.sha256" ]; then
    # Compare the file's own hash with the sidecar's first field. The file
    # name in the sidecar is ignored: sha256sum -c would check that file.
    expected=""
    read -r expected _ < "$dir/$RESTORE_FILE.sha256" || true
    expected="$(printf '%s' "$expected" | tr 'A-F' 'a-f')"
    case "$expected" in
      *[!0-9a-f]* | '') fail "$RESTORE_FILE.sha256 is not a SHA-256 checksum file" ;;
    esac
    [ "${#expected}" -eq 64 ] || fail "$RESTORE_FILE.sha256 is not a SHA-256 checksum file"
    actual="$(sha256sum < "$dir/$RESTORE_FILE")" || fail "cannot read $RESTORE_FILE"
    [ "${actual%% *}" = "$expected" ] || fail "$RESTORE_FILE does not match its checksum"
  fi
  archive_complete "$dir/$RESTORE_FILE" || fail "$RESTORE_FILE is incomplete or unreadable"
  sessions="$(psql --no-password --no-psqlrc --tuples-only --no-align --dbname="$conninfo" \
    --command="SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND usename LIKE 'aisdlc\_%' AND pid <> pg_backend_pid()")" ||
    fail "cannot connect to the database"
  [ "$sessions" = 0 ] || fail "$sessions runtime sessions are connected; scale the components to zero first"
  echo "backup: restoring $RESTORE_FILE"
  pg_restore --clean --if-exists --no-owner --single-transaction --exit-on-error --no-password \
    --dbname="$conninfo" "$dir/$RESTORE_FILE" || fail "pg_restore failed; the transaction was rolled back"
  echo "backup: restored $RESTORE_FILE"
  exit 0
fi

# Partial files can only be left by a killed run: this run holds the lock.
for partial in "$dir"/.ai-sdlc-*.partial; do
  [ -e "$partial" ] || continue
  rm -f -- "$partial"
done

stamp="$(date -u +%Y%m%dT%H%M%SZ)"
name="ai-sdlc-$stamp.dump"
target="$dir/$name"
temporary="$dir/.$name.partial"
checksum="$dir/.$name.sha256.partial"
[ ! -e "$target" ] || fail "$name already exists"

echo "backup: dumping to $name"
if ! pg_dump --format=custom --no-password --file="$temporary" --dbname="$conninfo"; then
  rm -f -- "$temporary"
  fail "pg_dump failed; no backup was written"
fi
if ! archive_complete "$temporary"; then
  rm -f -- "$temporary"
  fail "the new archive is incomplete or unreadable; no backup was written"
fi
hash="$(sha256sum < "$temporary")"
printf '%s  %s\n' "${hash%% *}" "$name" > "$checksum"
sync "$temporary" "$checksum" 2> /dev/null || sync
mv -- "$temporary" "$target"
mv -- "$checksum" "$target.sha256"
echo "backup: wrote $name ($(wc -c < "$target" | tr -d ' ') bytes)"

# Keep this run's backup and the newest BACKUP_RETENTION - 1 others. Names
# sort by time; this run's file is never pruned, even if the clock went back.
ls -1 "$dir" | grep -E '^ai-sdlc-[0-9]{8}T[0-9]{6}Z\.dump$' | grep -vxF "$name" | sort -r | tail -n "+$retention" |
  while IFS= read -r old; do
    rm -f -- "$dir/$old" "$dir/$old.sha256"
    echo "backup: pruned $old"
  done
echo "backup: done"
