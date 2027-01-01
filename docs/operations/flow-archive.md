# Flow archive

Each installation keeps its [flow events](flow-console.md#event-contract-ai-sdlcflow-eventv3)
only for its retained window, and installations are short-lived: rotated
clusters and reinstalled single-node clusters take their flow history with
them. The flow archive keeps that history on the operator's machine, so runs
can be compared across installations and releases. It answers questions like
these:

- what goes well and what the delivered flows have in common;
- what goes wrong, and how often;
- whether a fix moved a failure class from one release to the next.

`tools/flow_archive.py` uses only the Python standard library. It makes no
model calls and never files issues. It works in three steps:

1. **collect** stores contract-valid events in an append-only SQLite file;
2. **materialize** classifies the archived flows with the flow console's own code;
3. **report** writes a deterministic cross-run report.

## What it stores

The archive is one SQLite file with these tables:

| Table | Contents |
|---|---|
| `installations` | Label, opaque cluster label, target repository, release, recorded console options, first and last collection |
| `ingests` | One row per collection: source kind (`file`, `stdin` or `url`), format, SHA-256 and size of the input, release, time, and line counts (skipped, accepted, revisions, duplicates, conflicts, refused by reason, snapshot gap) |
| `revisions` | Later contents of an event that the console revises in place under the same id (see below), each with the ingest that collected it |
| `events` | Every contract field of each event, keyed by (installation, event id), in its v3 form, with the version it was recorded in and the ingest that first stored it |
| `flows` | One row per flow, derived by `materialize`: outcome, category, station, cause, trigger, attempts, repaired and first pass, path, deciding event, first and last time, lead time, no-change cause, model calls, generative and automated time, self-reported tokens, release, and the console's full flow object |
| `materializations` | What each installation's flows were derived from: event and revision counts and newest rows, replays, read time, SHA-256 of the documents |

`events`, `revisions` and `ingests` are append-only. SQLite triggers refuse
`UPDATE` and `DELETE` on all three. `flows` is derived data and is rebuilt
per installation.

Events carry no source code, prompts, model output, issue text or
credentials, because the event contract forbids them. The archive adds only
the labels you pass on the command line.

**Labels must not identify people or hosts.** Use opaque names, for example
`beta-2026-12-a`, never a hostname, an API URL or a user name. An
installation or cluster label that reads as a host is refused: a dotted
name ending in a top-level-domain-like part (`beta.example.com`,
`console.cluster.local`, an IDN `xn--` one), with or without a trailing dot
(`example.com.`), or an IPv4 address. A release is a version or revision: one
that reads as a host or address, with or without a port (`192.168.4.24`,
`api.x.example.com:6443`), or an IPv6 address (`2001:db8::1`), is refused. A
dotted release that starts with a digit, or with `v` and a digit
(`1.0.0-alpha.beta`), is a version.

## Collect

`collect` takes one input:

- `--file PATH`: a snapshot or recording file;
- `--file -`: the same, from standard input;
- `--url`: the address of a flow console you have already port-forwarded.

It accepts JSON lines (a recording or a committed fixture, including v1 and v2
recordings) and an `ai-sdlc.flow-snapshot` document (`/api/snapshot`).
`--format auto` (the default) tells them apart.

```bash
# Backfill from a recording or a committed fixture.
python3 tools/flow_archive.py --db ~/flow-archive/archive.db collect \
  --installation fixture-reopened --release v0.1.0 \
  --file runtime/k8s/components/flow-console/fixtures/reopened-issue.jsonl

# From standard input.
python3 tools/flow_archive.py --db ~/flow-archive/archive.db collect \
  --installation fixture-reopened --file - < recording.jsonl
```

Collection is idempotent:

- an event already stored is a counted duplicate, and nothing changes;
- a new content of an event that the console itself revises under the same
  id is a counted revision, appended without changing the stored content.
  Only the console's own changes count, with the exact kind changes its
  derivation makes:

  | Event | Kind changes |
  |---|---|
  | Intake hold (`intake/held`), refreshed while held | waiting or completed to waiting or completed (a release completes it; the hold row is reused, so a later hold makes it waiting again) |
  | Stranded publication (`merge/stranded`), refreshed when its reason changes | blocked to blocked |
  | Verification `verdict`, revised by the first complete read | failed to failed, failed to stopped-safely, stopped-safely to stopped-safely |
  | Review `verdict`, revised by the first complete read | failed to failed |

  The identity fields (component, repository, issue, work item, attempt,
  stage, step) must not change. `materialize` and `export` use the newest
  content;
- any other different event under a stored id is refused as a `conflict`,
  and the stored event is kept;
- every refused line is counted by reason in the ingest record and in the
  command's JSON summary, never silently dropped.

Each `collect` is one transaction. A refused line does not stop it: the
valid lines are stored, and running the same input again counts them as
duplicates. A crash, or a refusal of the whole input (for example
`input-too-large` or a cluster label change), stores nothing from that
input, and running it again ingests the whole input.

### What is refused

| Reason | Line |
|---|---|
| `oversized-line` | Longer than 4,095 bytes (`flowevent.MaxLineBytes` with its newline) |
| `encoding`, `malformed`, `not-object`, `duplicate-key` | Not UTF-8, not one JSON object, or a key that appears twice |
| `unknown-field` | A field outside the contract; keys are matched exactly, including their case |
| `version`, `id`, `time`, `stage`, `component`, `kind`, `work` | Outside the contract. This includes a stage the line's version does not have, a component that does not own the stage, a work class other than the one `flowevent.Classify` gives, and a time whose UTC form falls before 2000 (the archive replays the UTC form, which `flowevent.Decode` checks again) |
| `repository`, `issue`, `work-item`, `no-lane`, `attempt`, `step`, `diagnostic`, `duration`, `latency` | Outside the contract's patterns and ranges, including `null`, an empty string or zero where the schema requires a value |
| `attributes`, `attribute-key`, `attribute-value` | More than eight attributes, a key the line's version does not have, or a value that is not a short name |
| `future-time` | More than `--max-future-skew` seconds (default 3600) after the collection time |
| `time-range` | Later than 2262, which a 64-bit nanosecond time cannot hold |
| `conflict` | A different event under an id this installation already stores |

The rules combine the [schema](../../spec/flow-event.schema.json) and
`flowevent.Decode`. Where they differ, the stricter rule applies, so the
archive never stores an event the console would refuse. A test checks this
against `flowevent.Decode` itself.

An input larger than `--max-bytes` (default 64 MiB) is refused whole, before
anything is written.

### From a live installation, read-only

Collection only reads the console's `/api/snapshot`, the same read-only
endpoint the page uses. It needs no credentials and nothing in the cluster
changes. Reach the console as described in
[Reach it](flow-console.md#reach-it), then collect:

```bash
(
  kubectl -n ai-sdlc-runtime port-forward svc/ai-sdlc-flow-console 8080:8091 >/dev/null &
  forward=$!
  trap 'kill "$forward" 2>/dev/null' EXIT
  # Wait until the forward answers, and stop if it exits first.
  for _ in $(seq 1 30); do
    kill -0 "$forward" 2>/dev/null || { echo 'port-forward exited' >&2; exit 1; }
    curl -fsS -o /dev/null http://127.0.0.1:8080/readyz && break
    sleep 1
  done
  kill -0 "$forward" 2>/dev/null || { echo 'port-forward exited' >&2; exit 1; }
  python3 tools/flow_archive.py --db ~/flow-archive/archive.db collect \
    --installation beta-2026-12-a --cluster c-7f3a --release "$(git rev-parse --short=12 HEAD)" \
    --repository example/app --url http://127.0.0.1:8080
)
```

If the forward never answers, `collect` still fails cleanly with
`url-unreachable` and writes nothing.

The fetch has these limits:

- only `http` and `https` are accepted, with no user information, query or
  fragment;
- no redirect is followed, to any host;
- proxy environment variables are ignored;
- `--timeout` (default 60 s) bounds the whole collection, including name
  resolution, the connection and the TLS handshake. At the deadline the
  connection is shut down, so slow headers or a stalled read cannot outlast
  it;
- `--max-bytes` bounds the total size and `--max-pages` (default 200) the
  number of pages.

A snapshot whose `gap` is set means the console evicted events while this
collection was paging through them: the console sets `gap` only when a request
carries a cursor, and each collection starts without one and keeps no cursor
from earlier collections. Events evicted between two collections are not
detected, so `gap` = 0 does not prove the archive is complete. Collect often
enough that the events produced between two runs fit within the console's
`-capacity` and `-window` (see [Periodic collection](#periodic-collection-example-not-installed)).

### Console options

Two console settings change how flows are classified: `-stale-wait` (which
open waits are stale) and `-outer-loop` (whether the progress bars count the
delivery milestones after merged). The snapshot does not carry them, so pass
the values the installation's console runs with:

```bash
python3 tools/flow_archive.py --db ~/flow-archive/archive.db collect \
  --installation beta-2026-12-a --stale-wait 10m --outer-loop true --url http://127.0.0.1:8080
```

They are recorded once per installation. A later collection without them
keeps the recorded ones, and one with other values is refused
(`installation-options`). `materialize` replays with them. A stale wait the
console itself refuses (under `1m`, for example `30s`, or an empty value) is
refused at collection (`stale-wait-invalid`), so a recorded value never
makes `materialize` fail.

To correct a recorded option, collect with `--replace-options` and the new
value (no events are needed):

```bash
python3 tools/flow_archive.py --db ~/flow-archive/archive.db collect \
  --installation beta-2026-12-a --stale-wait 15m --replace-options --file /dev/null
```

The output names the replaced values (`optionsReplaced`). The installation is
then stale, and `report` refuses it until it is materialized again with the new
options.
An option never recorded uses the console default (stale wait 10m, no outer
loop), and the report says so for each installation. Recording an option
after a `materialize` makes that installation stale until it is
materialized again.

The release you pass is recorded on each ingest. A flow's release is the one
recorded when its deciding event was first collected. Collect again after
each upgrade, with the new release, so the per-release figures stay right.

## Materialize

```bash
python3 tools/flow_archive.py --db ~/flow-archive/archive.db materialize
```

Outcomes, categories and causes are not re-implemented here. For each
installation, `materialize` does the following:

1. It writes the archived events to a private temporary file (the same
   window that `export` prints).
2. It replays them through the flow console's fixture mode,
   `flow-console -fixture F -fixture-documents`
   ([Development and demo mode](flow-console.md#development-and-demo-mode)).
   That mode writes exactly what the console serves at `/api/factory` and
   `/api/work`, read at the installation's newest event.
3. It stores the console's flows.

The replay reads each installation at its newest archived event, not at the
wall clock, so a flow still open at that time is in progress in the archive
even if it later timed out. The report lists each installation's read time
and console options.

A test compares the stored flows with the `/api/factory` that a running
console serves for the same fixture.

By default the replay runs `go run ./components/flow-console/cmd` from this
checkout, which needs a local Go toolchain at least as new as
`runtime/k8s/go.mod` requires. The replay sets `GOFLAGS=-mod=readonly`,
`GOWORK=off` and `GOTOOLCHAIN=local` whatever your environment says, so it
never rewrites `go.mod` or `go.sum`, never builds through a parent
`go.work`, and never downloads a toolchain. `--flow-console PATH` uses a binary
you have already built, for example with
`(cd runtime/k8s && go build -o ~/bin/flow-console ./components/flow-console/cmd)`,
written outside the repository. Both outputs of the replay are read from
pipes while it runs, so neither can grow past its bound (256 MiB), and
`--timeout` (default 900 s) bounds each replay. A replay that passes either
bound is stopped with its whole process group, including the console that
`go run` starts.

An installation larger than one console window (50,000 events or 1,000 flows)
is replayed in lane-disjoint chunks, all read at the same time. The replay's
output is checked:

- a lane that was not exported, or appears twice, refuses;
- a truncated flow list refuses;
- a malformed document refuses.

In each case the previous flows are kept. Each installation is its own
transaction: without `--installation`, a refused installation is reported
in the summary and the others still materialize, and the command exits 1.

## Report

```bash
python3 tools/flow_archive.py --db ~/flow-archive/archive.db report --output flow-report.md
python3 tools/flow_archive.py --db ~/flow-archive/archive.db report --format json --output flow-report.json
```

The report covers every installation and release:

- **Outcomes:** flows, delivered, failed and in progress, with the success
  rate and the first-pass rate. These use the console's definitions:
  delivered over terminal flows, and delivered without a repair over
  terminal flows. Figures are given overall, per installation and per
  release.
- **Stage lead times:** p50 and p90 (nearest rank, as on the console)
  between consecutive reached milestones of each flow's progress bar, plus
  the delivery lead time.
- **Top failure causes:** failed flows grouped by category, station and
  cause, with counts, shares and example flows (installation, lane and the
  id of the deciding event).
- **What delivered flows share:** features more common among delivered
  flows than among failed ones (attempts, repair, path, repository,
  installation, release). This is an association to investigate, not a cause.
- **Per-release deltas:** for each failure class, the count and rate per
  release, and the change from the previous release. Releases are ordered by
  the first collection that brought an event deciding one of their flows: a
  collection that brought nothing decisive does not place its release, so a
  release redeployed after a rollback sorts where its flows were decided.
  `(unrecorded)` is listed last with its counts, but has no change and is
  never compared with a release.
- **Improvement candidates:** the most frequent failure groups (at least two
  flows), failure classes whose rate rose in the latest recorded release
  (compared with the recorded release before it), and the
  slowest stage transition (at least three flows). Each candidate comes
  with its evidence and examples. Turning a candidate into an issue is a
  person's decision.

The report is a pure function of the database: the same file gives the same
bytes, and it contains no generation time. It reads one snapshot of the
archive, so a collection running at the same time waits for it. It refuses
(`report-stale`) while any installation has events or revisions that the
last `materialize` did not cover. `--exclude-stale` leaves those
installations out instead and names them in the report. Flows whose deciding
event was collected without a release are grouped as `(unrecorded)`, a label
no release can have. The output file is written to a temporary file and
renamed, with mode 0600.

## Export

```bash
python3 tools/flow_archive.py --db ~/flow-archive/archive.db export --installation beta-2026-12-a > window.jsonl
```

This writes an installation's archived events as v3 JSON lines, which you
can replay in the flow console (`-fixture window.jsonl`) or ingest into
another archive.

## File safety

The database is created with mode 0600. A missing parent directory is
created with mode 0700. The tool refuses to use the database in these
cases:

- the file is not a regular file (for example, a symlink);
- the file is not owned by you;
- the file has any group or other permission bit;
- the parent directory is world-writable.

Only `collect` creates the schema, and only in a new or empty file. Any
other file must already be a flow archive of this schema (schema 2, which
added the recorded console options; a schema 1 archive is refused too, so
collect again into a new file): otherwise it is
refused (`database-schema`) through a read-only check, before any setting
such as the journal mode is made, whatever the command.
`report` and `export` open the archive read-only, so they can run on a
backup copy.

One write can come before that check: if a crash left a hot journal (an
interrupted collection whose changes had reached the file), SQLite rolls it
back first, restoring the last committed state. Any command does this, the
read-only ones too, as any SQLite client would; the restored state's schema
is then checked as above.

Keep the archive in a private directory, for example `~/flow-archive`.

## Back up and restore

The archive is a single SQLite file. Take a consistent copy with SQLite's
online backup, which is safe while a collection runs:

```bash
umask 077
python3 -c 'import sqlite3, sys; src = sqlite3.connect(sys.argv[1]); dst = sqlite3.connect(sys.argv[2]); src.backup(dst); dst.close()' \
  ~/flow-archive/archive.db ~/flow-archive/backup-$(date -u +%Y%m%d).db
```

Check a copy with
`python3 -c 'import sqlite3, sys; print(sqlite3.connect(sys.argv[1]).execute("PRAGMA integrity_check").fetchone()[0])' FILE`,
which prints `ok`.

To restore, first make sure nothing writes to the archive: stopping a timer
does not stop a collection already running, which could otherwise write into
the restored copy. Stop both units, then check that no archive command is
left:

```bash
systemctl --user stop flow-archive.timer flow-archive.service
systemctl --user is-active flow-archive.service   # prints: inactive
pgrep -u "$USER" -a -f '[f]low_archive.py'        # prints nothing
```

Then move the old database aside together with its companion files, and
only then put the copy in place. A crash can leave a hot `archive.db-journal`
behind. SQLite would roll it back into whatever file is named `archive.db`
next, the restored copy included, and a journal records nothing that ties it
to its own database, so neither SQLite nor the tool can tell. Keep each
journal with its database:

```bash
cd ~/flow-archive
aside="replaced-$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -m 700 "$aside"
for f in archive.db archive.db-journal archive.db-wal archive.db-shm; do
  if [ -e "$f" ]; then mv "$f" "$aside/"; fi
done
install -m 0600 backup-YYYYMMDD.db archive.db
python3 /path/to/ai-sdlc/tools/flow_archive.py --db ~/flow-archive/archive.db materialize
```

The archive is append-only, so restoring a backup is
also the way to undo an ingest. `export` gives a portable JSON-lines copy of
each installation's events.

## Periodic collection (example, not installed)

The tool installs nothing. A user systemd timer can collect from a console
that a port-forward already serves on a fixed local port. The example below
is documentation only: copy and adapt it if you want it.

`~/.config/systemd/user/flow-archive.service`:

```ini
[Unit]
Description=Collect ai-sdlc flow events into the flow archive

[Service]
Type=oneshot
UMask=0077
WorkingDirectory=%h/src/ai-sdlc
ExecStart=/usr/bin/python3 tools/flow_archive.py --db %h/flow-archive/archive.db collect --installation beta-2026-12-a --url http://127.0.0.1:8080
ExecStartPost=/usr/bin/python3 tools/flow_archive.py --db %h/flow-archive/archive.db materialize
```

`~/.config/systemd/user/flow-archive.timer`:

```ini
[Unit]
Description=Collect ai-sdlc flow events every 30 minutes

[Timer]
OnBootSec=5min
OnUnitActiveSec=30min
Persistent=true

[Install]
WantedBy=timers.target
```

Enable it with `systemctl --user enable --now flow-archive.timer`. The
console keeps events within its window (`-window`, 24 hours by default) and
up to its capacity (`-capacity`, 50000 events by default), whichever evicts
first: a burst larger than the capacity evicts events even inside the window.
So collect more often than the window, and often enough that the events
produced between two collections, bursts included, fit in the capacity.
`gap` marks only an eviction during one collection's own paging; an eviction
between two collections is not detected, so a missed or late tick can lose
events silently. A failed collection writes nothing and is retried at the next
tick.

## Limits

- Factory-side events (pull requests, audits, rework rounds) and an
  in-cluster exporter are not covered yet (issue #1773 follow-ups).
- The validator is stricter than `flowevent.Decode` in a few cases that the
  schema forbids, or that the console never writes:
  - keys in another case;
  - zero, empty or `null` values;
  - times with more than nine fraction digits or a `+24:00` offset.

  Such lines are refused and counted.
- Tokens come from the engine's self-report (`/api/factory` `engine` blocks)
  and are never a decision input.
