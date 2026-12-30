#!/usr/bin/env python3
"""Durable archive of ai-sdlc flow events and a deterministic cross-run report (issue #1773).

Installations are short-lived (rotated clusters, a reinstalled single-node
cluster), and each keeps only a bounded window of its flow events. This tool
keeps every ai-sdlc.flow-event (v1, v2 and v3; spec/flow-event.schema.json)
in an append-only SQLite file on the operator's machine, so a run's history
survives its installation. See docs/operations/flow-archive.md.

Commands (each takes --db PATH first):

  collect      store the contract-valid events of a snapshot or recording,
               from --file PATH, --file - (standard input) or --url, the
               address of a flow console the operator already port-forwarded.
               Idempotent: events are keyed by (installation, event id); an
               identical event again is a counted no-op, a different event
               under a stored id is refused as a conflict, and every refused
               line is counted by reason in the ingest record.
  materialize  derive one row per flow by replaying each installation's
               archived events through the flow console's own fixture mode
               (flow-console -fixture F -fixture-documents), which writes what
               the console serves at /api/factory and /api/work. Outcomes,
               categories and causes are therefore the console's canonical
               classification (runtime/k8s/internal/flowconsole), never a
               copy of it.
  report       write the cross-run report (markdown or JSON): success and
               first-pass rates, stage lead times, top failure causes,
               what delivered flows share, per-release deltas and
               evidence-backed improvement candidates. The same database
               gives the same bytes. It never files issues.
  export       write an installation's archived events as JSON lines (the
               window materialize replays; also a portable backup).

Standard library only. No model calls. Network access only for collect --url,
bounded in size and time, http(s) only and without following redirects.
"""
import argparse
import calendar
import contextlib
import datetime as dt
import hashlib
import http.client
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import selectors
import signal
import socket
import sqlite3
import stat
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
RUNTIME = ROOT / 'runtime/k8s'

# The event contract (spec/flow-event.schema.json and
# runtime/k8s/internal/flowevent). tools/test_flow_archive.py pins these sets
# to both sources and checks the validator against flowevent.Decode itself.
V1, V2, V3 = 'ai-sdlc.flow-event/v1', 'ai-sdlc.flow-event/v2', 'ai-sdlc.flow-event/v3'
STAGE_COMPONENT = {
    'intake': 'intake', 'admission': 'admission-controller', 'planning': 'orchestrator',
    'execution': 'worker', 'verification': 'verifier', 'review': 'verifier',
    'publication': 'release-manager', 'external-review': 'release-manager', 'merge': 'release-manager',
    'build': 'delivery-controller', 'release': 'delivery-controller', 'deploy': 'delivery-controller',
    'production-verify': 'delivery-controller',
}
STAGES = {
    V3: frozenset(STAGE_COMPONENT),
    V2: frozenset(STAGE_COMPONENT) - {'build', 'release', 'deploy', 'production-verify'},
    V1: frozenset(STAGE_COMPONENT) - {'build', 'release', 'deploy', 'production-verify', 'external-review'},
}
KINDS = frozenset(['started', 'progressed', 'completed', 'failed', 'stopped-safely', 'waiting', 'retried',
                   'quarantined', 'degraded', 'blocked'])
_ATTRIBUTES_V1 = ['phase', 'exitCode', 'reason', 'decision', 'risk', 'status', 'changes', 'modelCalls', 'sequence',
                  'inputBytes', 'outputBytes', 'responseStatus', 'cleanup', 'cleanupAttempts', 'generation',
                  'previousAttempt', 'waitedMs', 'effects', 'source', 'effect']
_ATTRIBUTES_V2 = _ATTRIBUTES_V1 + ['round', 'childAttempt', 'reply', 'repair']
_ATTRIBUTES_V3 = _ATTRIBUTES_V2 + ['module', 'revision', 'image', 'rollout', 'rollback', 'modules', 'moduleCount',
                                   'trace', 'generationEnded', 'run', 'noChange', 'noChangeCounts', 'criteria',
                                   'findings', 'engineExit', 'engineBudget', 'engineCounts', 'engineUsage',
                                   'engineTime', 'syntaxFile', 'syntaxLine', 'spent']
ATTRIBUTES = {V1: frozenset(_ATTRIBUTES_V1), V2: frozenset(_ATTRIBUTES_V2), V3: frozenset(_ATTRIBUTES_V3)}
GENERATIVE_STEPS = frozenset(['execution/model-call', 'review/model-call', 'execution/candidate'])
FIELDS = ('version', 'id', 'time', 'component', 'repository', 'issue', 'workItem', 'attempt', 'stage', 'step',
          'kind', 'work', 'diagnostic', 'durationMs', 'latencyMs', 'attributes')
MAX_ATTRIBUTES = 8
# flowevent.MaxLineBytes is the bufio.Scanner buffer: a line and its newline
# must fit in it.
MAX_LINE_BYTES = 4095
MAX_MS = 7 * 24 * 3600 * 1000

ID_RE = re.compile(r'[a-f0-9]{24}')
NAME_RE = re.compile(r'[a-z0-9][a-z0-9.-]{0,79}')
WORK_ITEM_RE = re.compile(r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}')
REPOSITORY_RE = re.compile(r'[a-z0-9][a-z0-9._-]{0,99}/[a-z0-9][a-z0-9._-]{0,99}')
VALUE_RE = re.compile(r'[A-Za-z0-9][A-Za-z0-9._:-]{0,63}')
TIME_RE = re.compile(r'([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})(?:\.([0-9]{1,9}))?'
                     r'(?:(Z)|([+-])([0-9]{2}):([0-9]{2}))')

SNAPSHOT_VERSIONS = frozenset(['ai-sdlc.flow-snapshot/v1', 'ai-sdlc.flow-snapshot/v2'])
FACTORY_VERSION = 'ai-sdlc.flow-factory/v1'
# 2: the installations' recorded console options (stale_wait, outer_loop). An
# archive of schema 1 lacks them and is refused (database-schema), never read.
SCHEMA_VERSION = 2
# One replay: flowevent.MaxFixtureSize events and flowconsole.MaxFactoryFlows
# flows; a larger installation is replayed in lane-disjoint chunks.
MAX_REPLAY_EVENTS = 50000
MAX_REPLAY_LANES = 1000
DEFAULT_MAX_BYTES = 64 << 20
DEFAULT_MAX_FUTURE_SKEW = 3600
SNAPSHOT_PAGE = 5000
MILESTONES = ['issue-received', 'admitted', 'generating', 'verified', 'reviewed', 'pr-published', 'merged',
              'built', 'released', 'deployed', 'production-verified']


class Refusal(Exception):
    """A named refusal: the tool stops before any further effect."""

    def __init__(self, reason, detail=''):
        super().__init__(reason if not detail else '%s: %s' % (reason, detail))
        self.reason = reason


# ---------------------------------------------------------------- validation

class _LineRefused(Exception):
    def __init__(self, reason):
        super().__init__(reason)
        self.reason = reason


def _pairs(pairs):
    out = {}
    for key, value in pairs:
        if key in out:
            raise _LineRefused('duplicate-key')
        out[key] = value
    return out


def _constant(name):
    raise _LineRefused('malformed')


def strict_json(text):
    """json.loads that refuses duplicate keys and NaN/Infinity, like a careful decoder."""
    return json.loads(text, object_pairs_hook=_pairs, parse_constant=_constant)


def _integer(value):
    return isinstance(value, int) and not isinstance(value, bool)


def normalize_time(value):
    """The event time as Go re-encodes it after flowevent.Decode: UTC, RFC 3339, fraction without trailing zeros.

    Raises _LineRefused('time') outside the contract (RFC 3339, year 2000 to 9999 as written and in UTC).
    """
    if not isinstance(value, str):
        raise _LineRefused('time')
    m = TIME_RE.fullmatch(value)
    if not m:
        raise _LineRefused('time')
    year, month, day, hour, minute, second = (int(m.group(i)) for i in range(1, 7))
    fraction = m.group(7) or ''
    try:
        local = dt.datetime(year, month, day, hour, minute, second)
    except ValueError:
        raise _LineRefused('time') from None
    offset = 0
    if not m.group(8):
        oh, om = int(m.group(10)), int(m.group(11))
        if oh > 23 or om > 59:
            raise _LineRefused('time')
        offset = (oh * 60 + om) * (1 if m.group(9) == '+' else -1)
    if year < 2000 or year > 9999:
        raise _LineRefused('time')
    try:
        utc = local - dt.timedelta(minutes=offset)
    except OverflowError:
        raise _LineRefused('time') from None
    # The archive replays the UTC form, which flowevent.Decode checks again.
    if utc.year < 2000 or utc.year > 9999:
        raise _LineRefused('time')
    fraction = fraction.rstrip('0')
    return utc.strftime('%Y-%m-%dT%H:%M:%S') + ('.' + fraction if fraction else '') + 'Z'


def time_ns(value):
    """Nanoseconds since the epoch of an RFC 3339 time (as Go encodes it)."""
    m = TIME_RE.fullmatch(value)
    if not m:
        raise ValueError('invalid time')
    seconds = calendar.timegm(tuple(int(m.group(i)) for i in range(1, 7)))
    if not m.group(8):
        sign = 1 if m.group(9) == '+' else -1
        seconds -= sign * (int(m.group(10)) * 3600 + int(m.group(11)) * 60)
    return seconds * 10 ** 9 + int((m.group(7) or '').ljust(9, '0'))


def validate_event(obj):
    """Return the canonical v3 form of a decoded event, or raise _LineRefused.

    The rules are the schema's and flowevent.Decode's together; where they
    differ (a zero issue or duration, null, an empty repository) the stricter
    one holds, so the archive never stores an event the console refuses.
    """
    if not isinstance(obj, dict):
        raise _LineRefused('not-object')
    for key in obj:
        if key not in FIELDS:
            raise _LineRefused('unknown-field')
    version = obj.get('version')
    if version not in (V1, V2, V3):
        raise _LineRefused('version')
    if not (isinstance(obj.get('id'), str) and ID_RE.fullmatch(obj['id'])):
        raise _LineRefused('id')
    when = normalize_time(obj.get('time'))
    stage = obj.get('stage')
    if not isinstance(stage, str) or stage not in STAGES[version]:
        raise _LineRefused('stage')
    if obj.get('component') != STAGE_COMPONENT[stage]:
        raise _LineRefused('component')
    if not isinstance(obj.get('kind'), str) or obj['kind'] not in KINDS:
        raise _LineRefused('kind')
    step = obj.get('step', '')
    if 'step' in obj and not (isinstance(step, str) and NAME_RE.fullmatch(step)):
        raise _LineRefused('step')
    work = 'generative' if stage + '/' + step in GENERATIVE_STEPS else 'automated'
    if version == V1:
        if 'work' in obj:
            raise _LineRefused('work')
    elif obj.get('work') != work or not isinstance(obj.get('work'), str):
        raise _LineRefused('work')
    if 'repository' in obj and not (isinstance(obj['repository'], str) and REPOSITORY_RE.fullmatch(obj['repository'])):
        raise _LineRefused('repository')
    if 'issue' in obj and not (_integer(obj['issue']) and 1 <= obj['issue'] <= 1 << 30):
        raise _LineRefused('issue')
    if 'workItem' in obj and not (isinstance(obj['workItem'], str) and WORK_ITEM_RE.fullmatch(obj['workItem'])):
        raise _LineRefused('work-item')
    if 'issue' not in obj and 'workItem' not in obj:
        raise _LineRefused('no-lane')
    if 'attempt' in obj and not (_integer(obj['attempt']) and 1 <= obj['attempt'] <= 1000):
        raise _LineRefused('attempt')
    if 'diagnostic' in obj and not (isinstance(obj['diagnostic'], str) and NAME_RE.fullmatch(obj['diagnostic'])):
        raise _LineRefused('diagnostic')
    for key, reason in (('durationMs', 'duration'), ('latencyMs', 'latency')):
        if key in obj and not (_integer(obj[key]) and 1 <= obj[key] <= MAX_MS):
            raise _LineRefused(reason)
    attributes = obj.get('attributes', {})
    if not isinstance(attributes, dict):
        raise _LineRefused('attributes')
    if len(attributes) > MAX_ATTRIBUTES:
        raise _LineRefused('attributes')
    for key, value in attributes.items():
        if key not in ATTRIBUTES[version]:
            raise _LineRefused('attribute-key')
        if not (isinstance(value, str) and VALUE_RE.fullmatch(value)):
            raise _LineRefused('attribute-value')
    out = {'version': V3, 'id': obj['id'], 'time': when, 'component': obj['component']}
    for key in ('repository', 'issue', 'workItem', 'attempt'):
        if key in obj:
            out[key] = obj[key]
    out['stage'] = stage
    if step:
        out['step'] = step
    out['kind'] = obj['kind']
    out['work'] = work
    for key in ('diagnostic', 'durationMs', 'latencyMs'):
        if key in obj:
            out[key] = obj[key]
    if attributes:
        out['attributes'] = {k: attributes[k] for k in sorted(attributes)}
    return out


def validate_line(raw):
    """Classify one input line: ('skip', None), ('refused', reason) or ('event', (canonical, original version))."""
    if len(raw) > MAX_LINE_BYTES:
        return 'refused', 'oversized-line'
    text = raw.strip()
    if not text or text.startswith(b'#'):
        return 'skip', None
    try:
        decoded = text.decode('utf-8')
    except UnicodeDecodeError:
        return 'refused', 'encoding'
    try:
        obj = strict_json(decoded)
    except _LineRefused as refused:
        return 'refused', refused.reason
    except (ValueError, RecursionError):
        return 'refused', 'malformed'
    try:
        return 'event', (validate_event(obj), obj.get('version'))
    except _LineRefused as refused:
        return 'refused', refused.reason


def canonical_line(event):
    return json.dumps(event, separators=(',', ':'))


def lane_of(event):
    """flowevent.Event.Lane: the issue lane when known, otherwise the work item."""
    if event.get('issue', 0) > 0:
        if event.get('repository'):
            return '%s#%d' % (event['repository'], event['issue'])
        return '#%d' % event['issue']
    return 'work-item/' + event['workItem']


# ------------------------------------------------------------------ database

SCHEMA = '''
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS installations (
  name TEXT PRIMARY KEY, cluster TEXT, repository TEXT, release TEXT,
  first_seen TEXT NOT NULL, last_seen TEXT NOT NULL, stale_wait TEXT, outer_loop INTEGER);
CREATE TABLE IF NOT EXISTS ingests (
  id INTEGER PRIMARY KEY, installation TEXT NOT NULL REFERENCES installations(name),
  source TEXT NOT NULL, format TEXT NOT NULL, sha256 TEXT NOT NULL, bytes INTEGER NOT NULL,
  release TEXT, repository TEXT, collected_at TEXT NOT NULL,
  lines INTEGER NOT NULL, skipped INTEGER NOT NULL, accepted INTEGER NOT NULL, revisions INTEGER NOT NULL,
  duplicates INTEGER NOT NULL,
  conflicts INTEGER NOT NULL, refused INTEGER NOT NULL, refusals TEXT NOT NULL, gap INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS events (
  installation TEXT NOT NULL REFERENCES installations(name), id TEXT NOT NULL,
  recorded_version TEXT NOT NULL, time TEXT NOT NULL, time_ns INTEGER NOT NULL, component TEXT NOT NULL,
  repository TEXT, issue INTEGER, work_item TEXT, attempt INTEGER, stage TEXT NOT NULL, step TEXT,
  kind TEXT NOT NULL, work TEXT NOT NULL, diagnostic TEXT, duration_ms INTEGER, latency_ms INTEGER,
  attributes TEXT, lane TEXT NOT NULL, canonical TEXT NOT NULL,
  ingest INTEGER NOT NULL REFERENCES ingests(id),
  PRIMARY KEY (installation, id));
CREATE INDEX IF NOT EXISTS events_lane ON events (installation, lane);
CREATE TABLE IF NOT EXISTS revisions (
  installation TEXT NOT NULL, id TEXT NOT NULL, time TEXT NOT NULL, time_ns INTEGER NOT NULL,
  canonical TEXT NOT NULL, ingest INTEGER NOT NULL REFERENCES ingests(id),
  FOREIGN KEY (installation, id) REFERENCES events (installation, id));
CREATE INDEX IF NOT EXISTS revisions_event ON revisions (installation, id);
CREATE TABLE IF NOT EXISTS flows (
  installation TEXT NOT NULL REFERENCES installations(name), lane TEXT NOT NULL,
  repository TEXT, issue INTEGER, outcome TEXT NOT NULL, category TEXT NOT NULL, station TEXT NOT NULL,
  cause TEXT, trigger_station TEXT, trigger_cause TEXT, state TEXT, attempts INTEGER NOT NULL,
  repaired INTEGER NOT NULL, first_pass INTEGER NOT NULL, path TEXT NOT NULL,
  decided_id TEXT NOT NULL, decided_time TEXT NOT NULL, decided_stage TEXT NOT NULL, decided_step TEXT,
  decided_kind TEXT NOT NULL, decided_diagnostic TEXT,
  first TEXT NOT NULL, last TEXT NOT NULL, lead_time_ms INTEGER, no_change TEXT,
  model_calls INTEGER, generative_ms INTEGER, automated_ms INTEGER, tokens_input INTEGER, tokens_output INTEGER,
  release TEXT, flow TEXT NOT NULL,
  PRIMARY KEY (installation, lane));
CREATE TABLE IF NOT EXISTS materializations (
  installation TEXT PRIMARY KEY REFERENCES installations(name), events INTEGER NOT NULL,
  newest_row INTEGER NOT NULL, revisions INTEGER NOT NULL, newest_revision INTEGER NOT NULL, options TEXT NOT NULL,
  replays INTEGER NOT NULL, read_at TEXT, documents_sha256 TEXT NOT NULL);
CREATE TRIGGER IF NOT EXISTS events_append_only_update BEFORE UPDATE ON events
  BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;
CREATE TRIGGER IF NOT EXISTS events_append_only_delete BEFORE DELETE ON events
  BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;
CREATE TRIGGER IF NOT EXISTS revisions_append_only_update BEFORE UPDATE ON revisions
  BEGIN SELECT RAISE(ABORT, 'revisions are append-only'); END;
CREATE TRIGGER IF NOT EXISTS revisions_append_only_delete BEFORE DELETE ON revisions
  BEGIN SELECT RAISE(ABORT, 'revisions are append-only'); END;
CREATE TRIGGER IF NOT EXISTS ingests_append_only_update BEFORE UPDATE ON ingests
  BEGIN SELECT RAISE(ABORT, 'ingests are append-only'); END;
CREATE TRIGGER IF NOT EXISTS ingests_append_only_delete BEFORE DELETE ON ingests
  BEGIN SELECT RAISE(ABORT, 'ingests are append-only'); END;
'''


def _check_parent(parent):
    try:
        info = os.stat(parent)
    except FileNotFoundError:
        raise Refusal('database-parent-missing') from None
    if not stat.S_ISDIR(info.st_mode):
        raise Refusal('database-parent-not-directory')
    if info.st_mode & stat.S_IWOTH:
        raise Refusal('database-parent-world-writable')


def _check_file(path):
    info = os.lstat(path)
    if not stat.S_ISREG(info.st_mode):
        raise Refusal('database-not-regular-file')
    if info.st_uid != os.geteuid():
        raise Refusal('database-owner')
    if info.st_mode & 0o077:
        raise Refusal('database-mode', 'expected 0600, found %04o' % stat.S_IMODE(info.st_mode))


def _schema_row(uri):
    probe = sqlite3.connect(uri, uri=True, isolation_level=None, timeout=10)
    try:
        return probe.execute("SELECT value FROM meta WHERE key = 'schema'").fetchone()
    finally:
        probe.close()


# SQLite's extended result code for a read-only connection that found a hot
# journal it cannot roll back (sqlite3.h: SQLITE_READONLY | 3 << 8).
SQLITE_READONLY_ROLLBACK = 776


def _hot_journal_refused(error, path):
    """Whether a read-only probe failed only because a hot journal needs a rollback.

    Python 3.11+ carries SQLite's extended code on the error. Older versions
    carry none: there, an operational error with a non-empty journal beside
    the file is taken as one (the rollback then runs and the schema is
    checked again, so a foreign database is still refused).
    """
    code = getattr(error, 'sqlite_errorcode', None)
    if code is not None:
        return code == SQLITE_READONLY_ROLLBACK
    if not isinstance(error, sqlite3.OperationalError):
        return False
    try:
        return os.path.getsize(str(path) + '-journal') > 0
    except OSError:
        return False


def _roll_back_hot_journal(path):
    """Let SQLite roll back a hot journal: its recovery runs on the first read."""
    conn = sqlite3.connect(str(path), isolation_level=None, timeout=10)
    try:
        conn.execute('SELECT COUNT(*) FROM sqlite_master').fetchone()
    except sqlite3.DatabaseError:
        pass
    finally:
        conn.close()


def open_db(path, create, readonly=False):
    """Open the archive. A new file is created 0600; an existing one must be ours, regular and 0600.

    The parent directory must not be world-writable (a missing one is created
    0700 when create is set). Without create, the file must already be an
    archive of this schema, and so must any non-empty file with create,
    checked read-only before anything else is set; readonly opens it
    read-only (report, export).
    """
    path = Path(path)
    parent = path.parent if str(path.parent) else Path('.')
    if create and not parent.exists():
        os.makedirs(parent, mode=0o700)
    _check_parent(parent)
    if not os.path.lexists(path):
        if not create:
            raise Refusal('database-missing')
        fd = os.open(path, os.O_RDWR | os.O_CREAT | os.O_EXCL | getattr(os, 'O_NOFOLLOW', 0), 0o600)
        try:
            os.fchmod(fd, 0o600)
        finally:
            os.close(fd)
    _check_file(path)
    if not create or os.path.getsize(path) > 0:
        # Only collect creates the schema, and only in an empty file. Any
        # other file must already be an archive of this schema, checked
        # read-only before any setting (such as the journal mode) is made,
        # so a foreign or older database is refused untouched; report and
        # export then keep to a read-only connection.
        uri = 'file:%s?mode=ro' % urllib.parse.quote(os.path.abspath(path))
        try:
            row = _schema_row(uri)
        except sqlite3.DatabaseError as error:
            row = None
            if _hot_journal_refused(error, path):
                # A crash left a hot journal: a read-only connection cannot
                # roll it back. SQLite's own recovery runs on the first read of
                # a read-write connection and restores the last committed
                # state; the schema is then checked as usual.
                _roll_back_hot_journal(path)
                try:
                    row = _schema_row(uri)
                except sqlite3.DatabaseError:
                    row = None
        if row is None or row[0] != str(SCHEMA_VERSION):
            raise Refusal('database-schema', 'not a flow archive of schema %d' % SCHEMA_VERSION)
        if readonly:
            return sqlite3.connect(uri, uri=True, isolation_level=None, timeout=10)
    conn = sqlite3.connect(str(path), isolation_level=None, timeout=10)
    conn.execute('PRAGMA journal_mode=DELETE')
    conn.execute('PRAGMA synchronous=FULL')
    conn.execute('PRAGMA foreign_keys=ON')
    if not create:
        return conn
    try:
        conn.execute('BEGIN IMMEDIATE')
        for statement in SCHEMA.split(';\n'):
            if statement.strip():
                conn.execute(statement)
        row = conn.execute("SELECT value FROM meta WHERE key = 'schema'").fetchone()
        if row is None:
            conn.execute("INSERT INTO meta (key, value) VALUES ('schema', ?)", (str(SCHEMA_VERSION),))
        elif row[0] != str(SCHEMA_VERSION):
            raise Refusal('database-schema', 'archive schema %s, tool schema %d' % (row[0], SCHEMA_VERSION))
        conn.execute('COMMIT')
    except BaseException:
        if conn.in_transaction:
            conn.execute('ROLLBACK')
        conn.close()
        raise
    return conn


# ------------------------------------------------------------------- collect

def read_bounded(stream, max_bytes):
    data = stream.read(max_bytes + 1)
    if len(data) > max_bytes:
        raise Refusal('input-too-large', 'over %d bytes' % max_bytes)
    return data


def _snapshot_version(document):
    version = document.get('version')
    return isinstance(version, str) and version in SNAPSHOT_VERSIONS


def snapshot_lines(document):
    """The events of a flow snapshot document as JSON lines, and its gap flag.

    An element that is not {cursor, event} with an event object becomes a
    line the validator refuses, so it is counted, not dropped.
    """
    events = document.get('events')
    if not isinstance(events, list):
        raise Refusal('snapshot-malformed')
    lines = []
    for element in events:
        if isinstance(element, dict) and isinstance(element.get('event'), dict):
            lines.append(json.dumps(element['event'], separators=(',', ':')).encode())
        else:
            lines.append(b'"not an event"')
    return lines, document.get('gap') is True


def parse_input(data, fmt):
    """Split an input into lines: (format, lines, gap)."""
    if fmt in ('auto', 'snapshot') and data.lstrip()[:1] == b'{':
        try:
            document = strict_json(data.decode('utf-8'))
        except (_LineRefused, ValueError, RecursionError):
            document = None
        if isinstance(document, dict) and _snapshot_version(document):
            lines, gap = snapshot_lines(document)
            return 'snapshot', lines, gap
    if fmt == 'snapshot':
        raise Refusal('snapshot-malformed')
    # Lines end at a newline only, as flowevent.Decode's scanner reads them.
    lines = data.split(b'\n')
    if lines and lines[-1] == b'':
        lines.pop()
    return 'jsonl', lines, False


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        raise Refusal('url-redirect', 'the flow console answered %d; redirects are not followed' % code)


class _Watchdog:
    """Shuts down every socket it tracks once fired, which ends any receive in progress."""

    def __init__(self, timeout):
        self.deadline = time.monotonic() + timeout
        self.fired = False
        self._sockets = []
        self._lock = threading.Lock()

    def remaining(self):
        return max(0.0, self.deadline - time.monotonic())

    def track(self, sock):
        with self._lock:
            self._sockets.append(sock)
            fired = self.fired
        if fired:
            self._shutdown(sock)

    def fire(self):
        with self._lock:
            self.fired = True
            sockets = list(self._sockets)
        for sock in sockets:
            self._shutdown(sock)

    @staticmethod
    def _shutdown(sock):
        with contextlib.suppress(OSError):
            sock.shutdown(socket.SHUT_RDWR)


def _watched_opener(watchdog):
    """An opener without proxies or redirects whose connections the watchdog can end.

    The name is resolved in a thread that is waited for only until the
    deadline, the connect and then the TLS handshake time out at it, and
    the watchdog ends any receive on the socket in use (the TLS one for
    https), so trickled bytes cannot outlast it either.
    """
    def create_connection(address, timeout=None, source_address=None, *args, **kwargs):
        host, port = address
        resolved = []

        def resolve():
            try:
                resolved.append(socket.getaddrinfo(host, port, 0, socket.SOCK_STREAM))
            except OSError as error:
                resolved.append(error)

        resolver = threading.Thread(target=resolve, daemon=True)
        resolver.start()
        resolver.join(watchdog.remaining())
        if not resolved:
            raise TimeoutError('name resolution outlasted the deadline')
        if isinstance(resolved[0], OSError):
            raise resolved[0]
        error = OSError('no address for the flow console')
        for family, kind, proto, _, sockaddr in resolved[0]:
            if watchdog.remaining() <= 0:
                raise TimeoutError('connecting outlasted the deadline')
            sock = socket.socket(family, kind, proto)
            try:
                sock.settimeout(max(0.001, watchdog.remaining()))
                if source_address:
                    sock.bind(source_address)
                sock.connect(sockaddr)
                # The TLS handshake that follows keeps this timeout, which
                # CPython applies to the whole handshake: what is left.
                sock.settimeout(max(0.01, watchdog.remaining()))
            except OSError as failed:
                error = failed
                sock.close()
                continue
            return sock
        raise error

    def watched(base):
        class Connection(base):
            def __init__(self, *args, **kwargs):
                super().__init__(*args, **kwargs)
                self._create_connection = create_connection

            def connect(self):
                super().connect()
                # TLS wraps the connected socket and takes over its
                # descriptor, so the socket every receive uses is tracked.
                watchdog.track(self.sock)
        return Connection

    class Http(urllib.request.HTTPHandler):
        def http_open(self, req):
            return self.do_open(watched(http.client.HTTPConnection), req)

    class Https(urllib.request.HTTPSHandler):
        def https_open(self, req):
            return self.do_open(watched(http.client.HTTPSConnection), req, context=self._context)

    return urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect(), Http(), Https())


def check_url(url):
    """The base address of a port-forwarded flow console: http(s), a host, no credentials, query or fragment."""
    try:
        parts = urllib.parse.urlsplit(url)
        parts.port
    except ValueError:
        raise Refusal('url-invalid') from None
    if parts.scheme not in ('http', 'https'):
        raise Refusal('url-scheme', 'only http and https')
    if not parts.hostname or '@' in parts.netloc:
        raise Refusal('url-invalid', 'a host and no user information')
    if parts.query or parts.fragment or url.endswith('?') or '#' in url:
        raise Refusal('url-invalid', 'no query or fragment')
    return urllib.parse.urlunsplit((parts.scheme, parts.netloc, parts.path.rstrip('/'), '', ''))


def fetch_snapshot(url, max_bytes, timeout, max_pages, opener=None, clock=time.monotonic):
    """Read every /api/snapshot page of a flow console: (lines, gap, sha256, bytes).

    Bounded: the cumulative bytes, the number of pages and an overall deadline
    of timeout seconds. With the default opener a watchdog shuts the
    connection down at the deadline, so neither trickled headers nor a
    receive started just before it can outlast it. No redirect is followed
    and no proxy is used.
    """
    base = check_url(url)
    watchdog = None
    if opener is None:
        watchdog = _Watchdog(timeout)
        opener = _watched_opener(watchdog)
        timer = threading.Timer(timeout, watchdog.fire)
        timer.daemon = True
        timer.start()
    try:
        return _fetch_pages(base, opener, max_bytes, timeout, max_pages, clock, watchdog)
    finally:
        if watchdog is not None:
            timer.cancel()


def _fetch_pages(base, opener, max_bytes, timeout, max_pages, clock, watchdog):
    def timed_out():
        return clock() > deadline or (watchdog is not None and (watchdog.fired or watchdog.remaining() <= 0))

    deadline = clock() + timeout
    digest, total, lines, gap, since = hashlib.sha256(), 0, [], False, None
    for _ in range(max_pages):
        query = {'limit': str(SNAPSHOT_PAGE)}
        if since is not None:
            query['since'] = str(since)
        remaining = deadline - clock()
        if remaining <= 0:
            raise Refusal('url-timeout')
        request = urllib.request.Request(base + '/api/snapshot?' + urllib.parse.urlencode(query),
                                         headers={'Accept': 'application/json'})
        try:
            with opener.open(request, timeout=max(0.1, min(remaining, timeout))) as response:
                if response.status != 200:
                    raise Refusal('url-status', str(response.status))
                if response.geturl().split('?')[0] != base + '/api/snapshot':
                    raise Refusal('url-redirect')
                body = bytearray()
                while True:
                    if timed_out():
                        raise Refusal('url-timeout')
                    # read1 returns what one receive brings, so the deadline is
                    # checked between receives even when bytes trickle in.
                    chunk = response.read1(min(65536, max_bytes - total - len(body) + 1))
                    if not chunk:
                        break
                    body += chunk
                    if total + len(body) > max_bytes:
                        raise Refusal('input-too-large', 'over %d bytes' % max_bytes)
                if timed_out():
                    raise Refusal('url-timeout')
        except Refusal:
            raise
        except urllib.error.HTTPError as error:
            error.close()
            if timed_out():
                raise Refusal('url-timeout') from None
            raise Refusal('url-status', str(error.code)) from None
        except (urllib.error.URLError, OSError, ValueError, http.client.HTTPException) as error:
            if timed_out():
                raise Refusal('url-timeout') from None
            raise Refusal('url-unreachable', type(error).__name__) from None
        total += len(body)
        digest.update(bytes(body))
        try:
            document = strict_json(bytes(body).decode('utf-8'))
        except (_LineRefused, ValueError, RecursionError):
            raise Refusal('snapshot-malformed') from None
        if not isinstance(document, dict) or not _snapshot_version(document):
            raise Refusal('snapshot-malformed')
        page, page_gap = snapshot_lines(document)
        lines += page
        gap = gap or page_gap
        nxt, more = document.get('next'), document.get('more')
        if not _integer(nxt) or not isinstance(more, bool):
            raise Refusal('snapshot-malformed')
        if not more:
            return lines, gap, digest.hexdigest(), total
        if since is not None and nxt <= since:
            raise Refusal('snapshot-no-progress')
        since = nxt
    raise Refusal('url-too-many-pages', 'over %d pages' % max_pages)


# A label that reads as a host: dotted with a top-level-domain-like last
# part (example.com, cluster.local, an IDN xn-- one), optionally
# fully qualified (a trailing dot), or an IPv4 address. Installation and
# cluster labels must be opaque, so a hostname is never stored.
HOST_LIKE_RE = re.compile(r'(?:[a-z0-9-]+\.)+(?:[a-z][a-z-]*[a-z]|xn--[a-z0-9-]+)\.?|(?:[0-9]{1,3}\.){3}[0-9]{1,3}')
# A release that reads as a host or address: an IPv4 address or a host-like
# name, either with a port (192.168.4.24, api.x.example.com:6443). A version
# or revision starting with a digit or v and a digit (1.0.0-alpha.beta,
# v0.1.0-rc.final) is not a host.
RELEASE_HOST_RE = re.compile(r'(?:(?:[0-9]{1,3}\.){3}[0-9]{1,3}|(?![vV]?[0-9])(?:[A-Za-z0-9-]+\.)+'
                             r'(?:[A-Za-z][A-Za-z-]*[A-Za-z]|xn--[A-Za-z0-9-]+)\.?)(?::[0-9]{1,5})?')


# A Go duration as the console's -stale-wait takes it, in whole hours,
# minutes and seconds (10m, 90s, 1h30m).
DURATION_RE = re.compile(r'(?=[0-9])(?:[0-9]{1,4}h)?(?:[0-9]{1,4}m)?(?:[0-9]{1,6}s)?')
# The console refuses a -stale-wait under one minute (flow-console
# cmd/main.go: "flow console limits out of range"); it has no upper bound,
# and the largest DURATION_RE value (9999h9999m999999s) is far below Go's
# maximum duration. A value the console would refuse is never recorded, so
# every materialize can replay with what was recorded.
MIN_STALE_WAIT_SECONDS = 60


def duration_seconds(value):
    """The seconds of a DURATION_RE value."""
    parts = re.fullmatch(r'(?:([0-9]+)h)?(?:([0-9]+)m)?(?:([0-9]+)s)?', value).groups()
    hours, minutes, seconds = (int(p or 0) for p in parts)
    return hours * 3600 + minutes * 60 + seconds


def _is_address(value):
    """Whether value is an IP address (IPv6 has no dots, so RELEASE_HOST_RE misses it)."""
    try:
        ipaddress.ip_address(value)
    except ValueError:
        return False
    return True


def _label(value, pattern, reason, opaque=False):
    if value is not None and (not pattern.fullmatch(value) or (opaque and HOST_LIKE_RE.fullmatch(value))):
        raise Refusal(reason)
    return value


# The events the flow console itself revises in place under the same id
# (flowconsole source.go Collector.Poll): an intake hold it refreshes
# (derive.go intakeHold), a stranded publication whose reason changed
# (derive.go strandingEvent), and a verification or review stop verdict that
# a complete read revises after a partial one (source.go stopVerdict). A
# later collection of such an event is a revision, not a conflict.
IDENTITY = ('component', 'repository', 'issue', 'workItem', 'attempt', 'stage', 'step')


def revisable(old, new):
    """Whether new is a revision the console makes of old (same identity, a revisable event)."""
    if any(old.get(k) != new.get(k) for k in IDENTITY):
        return False
    stage, step, kinds = new['stage'], new.get('step', ''), (old['kind'], new['kind'])
    # Exactly the kind changes the console's own derivation makes under one
    # id (runtime/k8s/internal/flowconsole/derive.go and source.go: Refresh
    # for intake holds and strandings, Revise for stop verdicts).
    if stage == 'intake' and step == 'held':
        # intakeHolds: waiting while held, completed once released; the hold
        # row is upserted, so a released hold held again is waiting again.
        return set(kinds) <= {'waiting', 'completed'}
    if stage == 'merge' and step == 'stranded':
        # strandings: the blocked event only changes its reason.
        return kinds == ('blocked', 'blocked')
    if step != 'verdict':
        return False
    # A verdict's id carries the kind it was first read with. A failed
    # verification is revised to stopped-safely when a complete read finds
    # it already satisfied; otherwise a verdict keeps its kind.
    if stage == 'review':
        return kinds == ('failed', 'failed')
    return stage == 'verification' and kinds in (('failed', 'failed'), ('failed', 'stopped-safely'),
                                                 ('stopped-safely', 'stopped-safely'))


# SQLite stores 64-bit integers: an event later than 2262 cannot be indexed.
MAX_TIME_NS = 2 ** 63 - 1


def ingest(conn, installation, lines, *, source, fmt, sha256, size, now, max_future_skew=DEFAULT_MAX_FUTURE_SKEW,
           cluster=None, release=None, repository=None, gap=False, stale_wait=None, outer_loop=None,
           replace_options=False):
    """Store the contract-valid events of lines in one transaction; return the ingest record.

    Every line is accounted for: skipped (blank or comment), accepted (a new
    event), revision (a new content of an event the console revises in
    place; the stored content is kept and the revision appended), duplicate
    (identical to the current content), conflict (any other different content
    under a stored id; nothing is stored) or refused by reason.

    The console options (stale_wait, outer_loop) are recorded once per
    installation; another value is refused (installation-options) unless
    replace_options is set, which replaces the given ones (the record names
    the replaced values) and so makes the installation stale until it is
    materialized again.
    """
    _label(installation, NAME_RE, 'installation-invalid', opaque=True)
    _label(cluster, NAME_RE, 'cluster-invalid', opaque=True)
    _label(release, VALUE_RE, 'release-invalid')
    if release is not None and (RELEASE_HOST_RE.fullmatch(release) or _is_address(release)):
        raise Refusal('release-invalid', 'a release is a version or revision, not a host or address')
    _label(repository, REPOSITORY_RE, 'repository-invalid')
    _label(stale_wait, DURATION_RE, 'stale-wait-invalid')
    if stale_wait is not None and duration_seconds(stale_wait) < MIN_STALE_WAIT_SECONDS:
        raise Refusal('stale-wait-invalid', 'the flow console refuses a stale wait under 1m')
    if replace_options and stale_wait is None and outer_loop is None:
        raise Refusal('replace-options-empty', '--replace-options needs --stale-wait or --outer-loop')
    if outer_loop is not None and not isinstance(outer_loop, bool):
        raise Refusal('outer-loop-invalid')
    outer = None if outer_loop is None else int(outer_loop)
    collected = now.astimezone(dt.timezone.utc)
    collected_text = collected.strftime('%Y-%m-%dT%H:%M:%SZ')
    horizon = (calendar.timegm(collected.timetuple()) + max_future_skew) * 10 ** 9 + collected.microsecond * 1000
    counts = {'lines': 0, 'skipped': 0, 'accepted': 0, 'revisions': 0, 'duplicates': 0, 'conflicts': 0,
              'refused': 0}
    refusals = {}
    # id -> the input's successive contents of it: the first one, then each
    # revision of the one before (input order).
    candidates = {}

    def refuse(reason):
        counts['refused'] += 1
        refusals[reason] = refusals.get(reason, 0) + 1

    def follow(current, contents):
        """Apply contents after current; return (new contents to store, current)."""
        out = []
        for line, event in contents:
            if line == current[0]:
                counts['duplicates'] += 1
            elif revisable(current[1], event):
                out.append((line, event))
                current = (line, event)
            else:
                counts['conflicts'] += 1
        return out, current

    for raw in lines:
        counts['lines'] += 1
        verdict, value = validate_line(raw)
        if verdict == 'skip':
            counts['skipped'] += 1
            continue
        if verdict == 'refused':
            refuse(value)
            continue
        event, recorded = value
        ns = time_ns(event['time'])
        if ns > MAX_TIME_NS:
            refuse('time-range')
            continue
        if ns > horizon:
            refuse('future-time')
            continue
        candidates.setdefault(event['id'], (recorded, []))[1].append((canonical_line(event), event))
    replaced = None
    conn.execute('BEGIN IMMEDIATE')
    try:
        row = conn.execute('SELECT cluster, stale_wait, outer_loop FROM installations WHERE name = ?',
                           (installation,)).fetchone()
        if row is None:
            conn.execute('INSERT INTO installations (name, cluster, repository, release, first_seen, last_seen, '
                         'stale_wait, outer_loop) VALUES (?, ?, ?, ?, ?, ?, ?, ?)',
                         (installation, cluster, repository, release, collected_text, collected_text, stale_wait,
                          outer))
        else:
            if cluster is not None and row[0] is not None and row[0] != cluster:
                raise Refusal('installation-identity', 'the installation was recorded with another cluster label')
            # The console options classify every archived event of the
            # installation, so once recorded they change only on an explicit
            # replacement, which _state sees (the flows are stale until the
            # next materialize).
            differs = {}
            if stale_wait is not None and row[1] is not None and row[1] != stale_wait:
                differs['staleWait'] = row[1]
            if outer is not None and row[2] is not None and row[2] != outer:
                differs['outerLoop'] = bool(row[2])
            if differs and not replace_options:
                raise Refusal('installation-options', 'the installation was recorded with other console options '
                              '(collect --replace-options replaces them)')
            if differs:
                replaced = differs
                conn.execute('UPDATE installations SET stale_wait = COALESCE(?, stale_wait), '
                             'outer_loop = COALESCE(?, outer_loop) WHERE name = ?', (stale_wait, outer, installation))
            conn.execute('UPDATE installations SET last_seen = MAX(last_seen, ?), cluster = COALESCE(cluster, ?), '
                         'repository = COALESCE(?, repository), release = COALESCE(?, release), '
                         'stale_wait = COALESCE(stale_wait, ?), outer_loop = COALESCE(outer_loop, ?) WHERE name = ?',
                         (collected_text, cluster, repository, release, stale_wait, outer, installation))
        new, revised = [], []
        for event_id in sorted(candidates):
            recorded, contents = candidates[event_id]
            stored = conn.execute(
                'SELECT COALESCE((SELECT r.canonical FROM revisions r WHERE r.installation = e.installation '
                'AND r.id = e.id ORDER BY r.rowid DESC LIMIT 1), e.canonical) FROM events e '
                'WHERE e.installation = ? AND e.id = ?', (installation, event_id)).fetchone()
            if stored is None:
                first = contents[0]
                new.append((first[0], first[1], recorded))
                later, _ = follow(first, contents[1:])
            else:
                later, _ = follow((stored[0], json.loads(stored[0])), contents)
            revised += later
        counts['accepted'], counts['revisions'] = len(new), len(revised)
        if counts['conflicts']:
            refusals['conflict'] = counts['conflicts']
        cursor = conn.execute(
            'INSERT INTO ingests (installation, source, format, sha256, bytes, release, repository, collected_at, '
            'lines, skipped, accepted, revisions, duplicates, conflicts, refused, refusals, gap) '
            'VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)',
            (installation, source, fmt, sha256, size, release, repository, collected_text, counts['lines'],
             counts['skipped'], counts['accepted'], counts['revisions'], counts['duplicates'], counts['conflicts'],
             counts['refused'], json.dumps(refusals, sort_keys=True), int(gap)))
        ingest_id = cursor.lastrowid
        for line, event, recorded in new:
            attributes = event.get('attributes')
            conn.execute(
                'INSERT INTO events (installation, id, recorded_version, time, time_ns, component, repository, issue, '
                'work_item, attempt, stage, step, kind, work, diagnostic, duration_ms, latency_ms, attributes, lane, '
                'canonical, ingest) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)',
                (installation, event['id'], recorded, event['time'], time_ns(event['time']), event['component'],
                 event.get('repository'), event.get('issue'), event.get('workItem'), event.get('attempt'),
                 event['stage'], event.get('step'), event['kind'], event['work'], event.get('diagnostic'),
                 event.get('durationMs'), event.get('latencyMs'),
                 json.dumps(attributes, sort_keys=True) if attributes else None, lane_of(event), line, ingest_id))
        for line, event in revised:
            conn.execute('INSERT INTO revisions (installation, id, time, time_ns, canonical, ingest) '
                         'VALUES (?, ?, ?, ?, ?, ?)',
                         (installation, event['id'], event['time'], time_ns(event['time']), line, ingest_id))
        conn.execute('COMMIT')
    except BaseException:
        conn.execute('ROLLBACK')
        raise
    record = dict(counts, installation=installation, ingest=ingest_id, source=source, format=fmt,
                  refusals=dict(sorted(refusals.items())), gap=gap)
    if replaced:
        record['optionsReplaced'] = dict(sorted(replaced.items()))
    return record


# --------------------------------------------------------------- materialize

def replay_command(flow_console):
    if flow_console:
        return [flow_console], None
    return ['go', 'run', './components/flow-console/cmd'], str(RUNTIME)


# The replay builds and runs this checkout's console exactly: it never
# rewrites go.mod or go.sum, ignores a parent go.work, and never downloads
# another toolchain, whatever the operator's environment says.
REPLAY_GO_ENV = {'GOFLAGS': '-mod=readonly', 'GOWORK': 'off', 'GOTOOLCHAIN': 'local'}


def _replay_env():
    env = {k: v for k, v in os.environ.items() if k != 'DATABASE_URL' and not k.startswith('AI_SDLC_FLOW_CONSOLE_')}
    env.update(REPLAY_GO_ENV)
    return env


def replay(lines, read_at, flow_console=None, timeout=900, max_output=256 << 20, options=None):
    """The console's /api/factory and /api/work documents for these event lines, read at read_at.

    options are the installation's recorded console options; an unrecorded
    one is left to the console's default.
    """
    command, cwd = replay_command(flow_console)
    with tempfile.TemporaryDirectory(prefix='flow-archive-') as directory:
        os.chmod(directory, 0o700)
        path = os.path.join(directory, 'window.jsonl')
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, 'w', encoding='utf-8') as out:
            for line in lines:
                out.write(line + '\n')
        argv = command + ['-fixture', path, '-fixture-documents']
        if read_at:
            argv += ['-fixture-now', read_at]
        options = options or {}
        if options.get('staleWait') is not None:
            argv += ['-stale-wait', options['staleWait']]
        if options.get('outerLoop') is not None:
            argv += ['-outer-loop=%s' % ('true' if options['outerLoop'] else 'false')]
        try:
            process = subprocess.Popen(argv, cwd=cwd, env=_replay_env(), stdin=subprocess.DEVNULL,
                                       stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True)
        except FileNotFoundError:
            raise Refusal('replay-unavailable', 'flow console replay command not found (Go toolchain or '
                                                '--flow-console)') from None
        # Both outputs are read from pipes while the replay runs. A full pipe
        # stops the writer, so neither output can grow past the bound, and
        # the process is killed as soon as one does or the deadline passes.
        deadline = time.monotonic() + timeout
        out_fd, err_fd = process.stdout.fileno(), process.stderr.fileno()
        outputs = {out_fd: bytearray(), err_fd: bytearray()}
        finished = False
        try:
            with selectors.DefaultSelector() as selector:
                for fd in outputs:
                    selector.register(fd, selectors.EVENT_READ)
                while selector.get_map():
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        raise Refusal('replay-timeout')
                    for key, _ in selector.select(remaining):
                        chunk = os.read(key.fd, 65536)
                        if not chunk:
                            selector.unregister(key.fd)
                            continue
                        outputs[key.fd] += chunk
                        if len(outputs[key.fd]) > max_output:
                            raise Refusal('replay-output-too-large')
            try:
                process.wait(max(0.0, deadline - time.monotonic()))
            except subprocess.TimeoutExpired:
                raise Refusal('replay-timeout') from None
            finished = True
        finally:
            if not finished:
                # The replay runs in its own session: `go run` starts the
                # console as a child, so the whole group is stopped, not only
                # go. The group is the one this call started.
                with contextlib.suppress(ProcessLookupError, PermissionError):
                    os.killpg(process.pid, signal.SIGKILL)
                process.wait()
            process.stdout.close()
            process.stderr.close()
        stdout, stderr = bytes(outputs[out_fd]), bytes(outputs[err_fd])
    if process.returncode != 0:
        tail = stderr.decode('utf-8', 'replace').strip().splitlines()[-1:] or ['']
        raise Refusal('replay-failed', tail[0][:200])
    try:
        documents = strict_json(stdout.decode('utf-8'))
    except (_LineRefused, ValueError, RecursionError):
        raise Refusal('replay-malformed') from None
    if not isinstance(documents, dict) or set(documents) != {'factory', 'work'}:
        raise Refusal('replay-malformed')
    factory, work = documents['factory'], documents['work']
    if not isinstance(factory, dict) or factory.get('version') != FACTORY_VERSION:
        raise Refusal('replay-malformed', 'not an %s document' % FACTORY_VERSION)
    flows = factory.get('flows')
    if not isinstance(flows, list) or not isinstance(factory.get('yield'), dict):
        raise Refusal('replay-malformed')
    if factory['yield'].get('flows') != len(flows):
        raise Refusal('replay-truncated', 'the factory document listed %d of %s flows'
                      % (len(flows), factory['yield'].get('flows')))
    if not isinstance(work, dict) or not isinstance(work.get('lanes', {}), dict):
        raise Refusal('replay-malformed')
    return documents, hashlib.sha256(stdout).hexdigest()


def chunks(by_lane):
    """Lane-disjoint replay windows of at most MAX_REPLAY_LANES lanes and MAX_REPLAY_EVENTS events."""
    out, current, size = [], [], 0
    for lane in sorted(by_lane):
        n = len(by_lane[lane])
        if n > MAX_REPLAY_EVENTS:
            raise Refusal('lane-too-large', 'a lane holds more than %d events' % MAX_REPLAY_EVENTS)
        if current and (len(current) >= MAX_REPLAY_LANES or size + n > MAX_REPLAY_EVENTS):
            out.append(current)
            current, size = [], 0
        current.append(lane)
        size += n
    if current:
        out.append(current)
    return out


# The largest token total stored: SQLite's INTEGER is signed 64-bit.
MAX_TOKENS = 2 ** 63 - 1


def _flow_row(installation, flow, work_lanes, release):
    decided = flow.get('decided') or {}
    trigger = flow.get('trigger') or {}
    work = work_lanes.get(flow['lane']) or {}
    tokens_in = tokens_out = None
    for engine in flow.get('engine') or []:
        usage = engine.get('usage') if isinstance(engine, dict) else None
        if isinstance(usage, dict):
            # Saturated like the console's sums, so SQLite can always store them.
            tokens_in = min(MAX_TOKENS, (tokens_in or 0) + int(usage.get('input') or 0))
            tokens_out = min(MAX_TOKENS, (tokens_out or 0) + int(usage.get('output') or 0))
    delivered = flow['outcome'] == 'delivered'
    no_change = (flow.get('noChange') or {}).get('cause')
    return (installation, flow['lane'], flow.get('repository'), flow.get('issue'), flow['outcome'], flow['category'],
            flow['station'], flow.get('cause'), trigger.get('station'), trigger.get('cause'), flow.get('state'),
            int(flow.get('attempts') or 0), int(bool(flow.get('repaired'))),
            int(delivered and not flow.get('repaired')), '>'.join(flow.get('path') or []),
            decided.get('id', ''), decided.get('time', ''), decided.get('stage', ''), decided.get('step'),
            decided.get('kind', ''), decided.get('diagnostic'), flow['first'], flow['last'], flow.get('leadTimeMs'),
            no_change, work.get('modelCalls'), work.get('generativeMs'), work.get('automatedMs'), tokens_in,
            tokens_out, release, json.dumps(flow, sort_keys=True, separators=(',', ':')))


# The current content of each archived event: its newest revision, else
# the first content stored.
_CURRENT = ('SELECT e.lane, COALESCE(r.canonical, e.canonical), COALESCE(r.time, e.time), '
            'COALESCE(r.time_ns, e.time_ns), e.id FROM events e LEFT JOIN revisions r ON r.rowid = '
            '(SELECT MAX(x.rowid) FROM revisions x WHERE x.installation = e.installation AND x.id = e.id) '
            'WHERE e.installation = ? ORDER BY e.id')


def console_options(conn, installation):
    """The recorded console options of an installation: {'staleWait': str|None, 'outerLoop': bool|None}."""
    row = conn.execute('SELECT stale_wait, outer_loop FROM installations WHERE name = ?', (installation,)).fetchone()
    stale, outer = (row[0], row[1]) if row else (None, None)
    return {'staleWait': stale, 'outerLoop': None if outer is None else bool(outer)}


def _state(conn, installation):
    """What an installation's flows derive from: events, newest event row, revisions, newest revision row and
    the recorded console options."""
    events = conn.execute('SELECT COUNT(*), COALESCE(MAX(rowid), 0) FROM events WHERE installation = ?',
                          (installation,)).fetchone()
    revisions = conn.execute('SELECT COUNT(*), COALESCE(MAX(rowid), 0) FROM revisions WHERE installation = ?',
                             (installation,)).fetchone()
    options = json.dumps(console_options(conn, installation), sort_keys=True, separators=(',', ':'))
    return tuple(events) + tuple(revisions) + (options,)


def materialize(conn, installation=None, flow_console=None, timeout=900, keep_going=False):
    """Replace each installation's flows with the console's classification of its archived events.

    Each installation is its own transaction. With keep_going, a refused
    installation is reported in the summary (its previous flows stay) and
    the others continue; otherwise the refusal is raised.
    """
    names = [row[0] for row in conn.execute('SELECT name FROM installations ORDER BY name')]
    if installation is not None:
        if installation not in names:
            raise Refusal('installation-unknown')
        names = [installation]
    summary = []
    for name in names:
        try:
            summary.append(_materialize_one(conn, name, flow_console, timeout))
        except Refusal as refusal:
            if not keep_going:
                raise
            summary.append({'installation': name, 'refused': refusal.reason})
    return summary


def _materialize_one(conn, name, flow_console, timeout):
    state = _state(conn, name)
    by_lane = {}
    newest_ns, read_at = -1, None
    for lane, line, when, ns, _ in conn.execute(_CURRENT, (name,)):
        by_lane.setdefault(lane, []).append(line)
        if ns > newest_ns:
            newest_ns, read_at = ns, when
    flows, seen, digest, replays = [], set(), hashlib.sha256(), 0
    work_lanes = {}
    # The replay uses the options state certifies (its last member), never a
    # second read: options changed and changed back during the replay would
    # otherwise pass the final state check with flows of other options.
    options = json.loads(state[-1])
    for lanes in chunks(by_lane):
        window = [line for lane in lanes for line in by_lane[lane]]
        documents, sha = replay(window, read_at, flow_console, timeout, options=options)
        replays += 1
        digest.update(sha.encode())
        allowed = set(lanes)
        for flow in documents['factory']['flows']:
            lane = flow.get('lane') if isinstance(flow, dict) else None
            if lane not in allowed or lane in seen:
                raise Refusal('replay-lanes', 'a replayed flow lane does not match the exported lanes')
            for key in ('outcome', 'category', 'station', 'first', 'last'):
                if not isinstance(flow.get(key), str):
                    raise Refusal('replay-malformed')
            seen.add(lane)
            flows.append(flow)
        work_lanes.update(documents['work'].get('lanes') or {})
    conn.execute('BEGIN IMMEDIATE')
    try:
        if _state(conn, name) != state:
            raise Refusal('materialize-raced', 'events were collected during the replay; run it again')
        conn.execute('DELETE FROM flows WHERE installation = ?', (name,))
        for flow in sorted(flows, key=lambda f: f['lane']):
            decided = (flow.get('decided') or {}).get('id')
            release = conn.execute('SELECT i.release FROM events e JOIN ingests i ON i.id = e.ingest '
                                   'WHERE e.installation = ? AND e.id = ?', (name, decided)).fetchone()
            conn.execute('INSERT INTO flows VALUES (%s)' % ', '.join(['?'] * 32),
                         _flow_row(name, flow, work_lanes, release[0] if release else None))
        conn.execute('INSERT OR REPLACE INTO materializations (installation, events, newest_row, revisions, '
                     'newest_revision, options, replays, read_at, documents_sha256) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)',
                     (name,) + state + (replays, read_at, digest.hexdigest()))
        conn.execute('COMMIT')
    except BaseException:
        conn.execute('ROLLBACK')
        raise
    return {'installation': name, 'events': state[0], 'revisions': state[2], 'flows': len(flows),
            'replays': replays}


# -------------------------------------------------------------------- report

def percentile(values, q):
    """Nearest rank, as the flow console computes its percentiles: the ceil(q*n)-th smallest value."""
    if not values:
        return None
    ordered = sorted(values)
    i = min(max(int(math.ceil(q * len(ordered))) - 1, 0), len(ordered) - 1)
    return ordered[i]


def _rate(n, d):
    return None if d == 0 else round(n / d, 4)


def _yield(flows):
    delivered = sum(1 for f in flows if f['outcome'] == 'delivered')
    failed = sum(1 for f in flows if f['outcome'] == 'failed')
    first = sum(1 for f in flows if f['first_pass'])
    terminal = delivered + failed
    return {'flows': len(flows), 'delivered': delivered, 'failed': failed, 'inProgress': len(flows) - terminal,
            'terminal': terminal, 'firstPass': first, 'successRate': _rate(delivered, terminal),
            'firstPassRate': _rate(first, terminal)}


def _stale(conn):
    """Installations whose events or revisions changed since their last materialization."""
    out = []
    for (name,) in conn.execute('SELECT name FROM installations ORDER BY name').fetchall():
        row = conn.execute('SELECT events, newest_row, revisions, newest_revision, options FROM materializations '
                           'WHERE installation = ?', (name,)).fetchone()
        if row is None or tuple(row) != _state(conn, name):
            out.append(name)
    return out


def _features(f):
    """The features compared between delivered and failed flows."""
    # The console keeps 0 attempts when no event recorded one: that is not one attempt.
    attempts = f['attempts'] or 0
    out = ['attempts=%s' % ('unrecorded' if attempts == 0 else '1' if attempts == 1 else '>1'),
           'repaired=%s' % ('yes' if f['repaired'] else 'no'),
           'installation=%s' % f['installation'], 'release=%s' % _release(f['release']),
           'path=%s' % (f['path'] or '-')]
    if f['repository']:
        out.append('repository=%s' % f['repository'])
    return out


def _decided_order(f):
    # By instant: as text, 12:00:00.5Z would sort before 12:00:00Z.
    return (time_ns(f['decided_time']) if f['decided_time'] else -1), f['installation'], f['lane']


def _example(f):
    return {'installation': f['installation'], 'lane': f['lane'], 'decided': f['decided_id']}


# The label of flows whose deciding event was collected without a release;
# it cannot be a release (VALUE_RE refuses parentheses).
UNRECORDED = '(unrecorded)'


def _release(value):
    return UNRECORDED if value is None else value


def build_report(conn, examples=3, top=10, exclude_stale=False):
    """The cross-run report as a dict, a pure function of the database's contents.

    It reads one snapshot of the archive. An installation whose events
    changed since its last materialization refuses the report, or with
    exclude_stale is left out and named.
    """
    conn.execute('BEGIN')
    conn.row_factory = sqlite3.Row
    try:
        stale = _stale(conn)
        if stale and not exclude_stale:
            raise Refusal('report-stale', 'run materialize first for: ' + ', '.join(stale))
        flows = [dict(r) for r in conn.execute('SELECT * FROM flows ORDER BY installation, lane')
                 if r['installation'] not in stale]
        ingests = conn.execute('SELECT COUNT(*) AS n, COALESCE(SUM(refused), 0) AS refused, '
                               'COALESCE(SUM(conflicts), 0) AS conflicts, COALESCE(SUM(gap), 0) AS gaps FROM ingests'
                               ).fetchone()
        refusals = {}
        for (text,) in conn.execute('SELECT refusals FROM ingests ORDER BY id'):
            for reason, n in json.loads(text).items():
                refusals[reason] = refusals.get(reason, 0) + n
        installations = [dict(r) for r in conn.execute(
            'SELECT i.name, i.release, i.stale_wait, i.outer_loop, m.read_at, '
            '(SELECT COUNT(*) FROM events e WHERE e.installation = i.name) AS events '
            'FROM installations i LEFT JOIN materializations m ON m.installation = i.name ORDER BY i.name')]
        # Releases in the order their first decisive event was collected: the
        # ingest of each reported flow's decided event (the one materialize
        # takes the flow's release from). A collection that brought nothing
        # decisive (only archived events, or none) does not place its release,
        # so a release redeployed after a rollback sorts by the flows it
        # decided. Excluded (stale) installations' flows are already left out.
        first_decisive = {}
        for f in flows:
            if f['release'] is None:
                continue
            decided = (json.loads(f['flow']).get('decided') or {}).get('id')
            row = conn.execute('SELECT ingest FROM events WHERE installation = ? AND id = ?',
                               (f['installation'], decided)).fetchone()
            if row is not None:
                first_decisive[f['release']] = min(first_decisive.get(f['release'], row[0]), row[0])
        release_order = sorted(first_decisive, key=lambda r: (first_decisive[r], r))
        events = conn.execute('SELECT COUNT(*) FROM events').fetchone()[0]
        revisions = conn.execute('SELECT COUNT(*) FROM revisions').fetchone()[0]
    finally:
        conn.row_factory = None
        conn.execute('ROLLBACK')
    for f in flows:
        f['flow'] = json.loads(f['flow'])
    report = {'version': 'ai-sdlc.flow-archive-report/v1',
              'archive': {'installations': len(installations), 'events': events, 'revisions': revisions,
                          'excluded': stale, 'ingests': ingests['n'],
                          'refusedLines': ingests['refused'], 'conflicts': ingests['conflicts'],
                          'ingestsWithGap': ingests['gaps'], 'refusals': dict(sorted(refusals.items()))},
              'overall': _yield(flows)}
    report['installations'] = [dict(_yield([f for f in flows if f['installation'] == i['name']]),
                                    installation=i['name'], events=i['events'], readAt=i['read_at'],
                                    consoleOptions={'staleWait': i['stale_wait'],
                                                    'outerLoop': None if i['outer_loop'] is None
                                                    else bool(i['outer_loop'])})
                               for i in installations if i['name'] not in stale]
    # Only releases that decided a reported flow: a collection that brought a
    # new --release but only already-archived events names no flow.
    decisive = {f['release'] for f in flows}
    # A recorded release whose decided event cannot be found (not expected)
    # is still listed, after the ordered ones.
    releases = (release_order + sorted(r for r in decisive if r is not None and r not in first_decisive)
                + ([None] if None in decisive else []))
    by_release = {r: [f for f in flows if f['release'] == r] for r in releases}
    report['releases'] = [dict(_yield(by_release[r]), release=_release(r)) for r in releases]

    # Stage lead times: consecutive reached milestones of each flow (the
    # console's progress bar), and the delivery lead time of merged flows.
    transitions = {}
    for f in flows:
        reached = [m for m in f['flow'].get('milestones') or [] if m.get('state') == 'reached' and m.get('at')]
        reached.sort(key=lambda m: MILESTONES.index(m['name']) if m['name'] in MILESTONES else len(MILESTONES))
        for a, b in zip(reached, reached[1:]):
            ms = (time_ns(b['at']) - time_ns(a['at'])) // 10 ** 6
            if ms >= 0:
                transitions.setdefault((a['name'], b['name']), []).append(ms)

    def order(key):
        a, b = key
        return (MILESTONES.index(a) if a in MILESTONES else 99, MILESTONES.index(b) if b in MILESTONES else 99, key)

    report['leadTimes'] = [{'from': a, 'to': b, 'count': len(v), 'p50Ms': percentile(v, 0.5),
                            'p90Ms': percentile(v, 0.9)} for (a, b), v in
                           ((k, transitions[k]) for k in sorted(transitions, key=order))]
    leads = [f['lead_time_ms'] for f in flows if f['lead_time_ms'] is not None]
    report['deliveryLeadTime'] = {'count': len(leads), 'p50Ms': percentile(leads, 0.5), 'p90Ms': percentile(leads, 0.9)}

    failed = [f for f in flows if f['outcome'] == 'failed']
    terminal = report['overall']['terminal']
    groups = {}
    for f in failed:
        groups.setdefault((f['category'], f['station'], f['cause'] or ''), []).append(f)
    ranked = sorted(groups.items(), key=lambda kv: (-len(kv[1]), kv[0]))
    report['failures'] = [{'category': c, 'station': s, 'cause': cause, 'count': len(v),
                           'share': _rate(len(v), terminal),
                           'examples': [_example(f) for f in sorted(v, key=_decided_order)[:examples]]}
                          for (c, s, cause), v in ranked[:top]]

    # What delivered flows share, compared with failed ones (association, not cause).
    delivered = [f for f in flows if f['outcome'] == 'delivered']
    tally = {}
    for f in delivered:
        for x in _features(f):
            tally.setdefault(x, [0, 0])[0] += 1
    for f in failed:
        for x in _features(f):
            tally.setdefault(x, [0, 0])[1] += 1
    shared = []
    for x, (d, fl) in tally.items():
        ds, fs = d / len(delivered) if delivered else 0.0, fl / len(failed) if failed else 0.0
        if d >= 2 and ds > fs:
            shared.append({'feature': x, 'delivered': d, 'failed': fl, 'deliveredShare': round(ds, 4),
                           'failedShare': round(fs, 4), 'lift': round(ds - fs, 4)})
    shared.sort(key=lambda s: (-s['lift'], -s['delivered'], s['feature']))
    report['deliveredShare'] = shared[:top]

    # Per-release deltas of each failure class (category).
    categories = sorted({f['category'] for f in failed})
    # The unreleased group is listed with its counts but is no release in the
    # sequence: it has no delta, and no recorded release is compared with it.
    deltas, recorded = [], []
    previous = None
    for r in releases:
        y = _yield(by_release[r])
        row = {'release': _release(r), 'terminal': y['terminal'], 'classes': {}}
        for c in categories:
            n = sum(1 for f in by_release[r] if f['outcome'] == 'failed' and f['category'] == c)
            entry = {'count': n, 'rate': _rate(n, y['terminal'])}
            if previous is not None and r is not None:
                before = previous['classes'][c]
                if entry['rate'] is not None and before['rate'] is not None:
                    entry['delta'] = round(entry['rate'] - before['rate'], 4)
            row['classes'][c] = entry
        deltas.append(row)
        if r is not None:
            previous = row
            recorded.append((r, row))
    report['releaseDeltas'] = deltas

    candidates = []
    for g in report['failures'][:3]:
        if g['count'] >= 2:
            candidates.append({'kind': 'top-failure', 'title': 'Reduce %s at %s caused by %s'
                               % (g['category'], g['station'], g['cause'] or 'an unnamed cause'),
                               'evidence': '%d of %d terminal flows (%s)' % (g['count'], terminal, _pct(g['share'])),
                               'examples': g['examples']})
    if len(recorded) >= 2:
        # The latest recorded release against the one before it.
        (latest, last), (_, before) = recorded[-1], recorded[-2]
        for c in categories:
            entry = last['classes'][c]
            if entry.get('delta') is not None and entry['delta'] > 0 and entry['count'] >= 1:
                sample = sorted((f for f in by_release[latest] if f['outcome'] == 'failed'
                                 and f['category'] == c), key=_decided_order)
                candidates.append({'kind': 'release-regression', 'title': 'Check whether release %s regressed %s'
                                   % (last['release'], c),
                                   'evidence': 'rate %s in %s, %s in %s (%d flows)'
                                   % (_pct(before['classes'][c]['rate']), before['release'], _pct(entry['rate']),
                                      last['release'], entry['count']),
                                   'examples': [_example(f) for f in sample[:examples]]})
    slow = [t for t in report['leadTimes'] if t['count'] >= 3]
    if slow:
        t = sorted(slow, key=lambda t: (-t['p90Ms'], t['from'], t['to']))[0]
        candidates.append({'kind': 'lead-time', 'title': 'Shorten %s to %s' % (t['from'], t['to']),
                           'evidence': 'p90 %s, p50 %s over %d flows' % (_duration(t['p90Ms']), _duration(t['p50Ms']),
                                                                          t['count']), 'examples': []})
    report['candidates'] = candidates
    return report


def _pct(rate):
    return 'n/a' if rate is None else '%.1f%%' % (rate * 100)


def _duration(ms):
    if ms is None:
        return 'n/a'
    seconds = ms / 1000
    if seconds < 120:
        return '%.1f s' % seconds
    if seconds < 7200:
        return '%.1f min' % (seconds / 60)
    return '%.1f h' % (seconds / 3600)


def _cell(value):
    return str(value).replace('|', '\\|')


def render_markdown(report):
    out = ['# Flow archive report', '',
           'Derived from the archived ai-sdlc flow events. Outcomes, categories and causes are the flow console\'s '
           'classification (`/api/factory`), replayed per installation. Candidates are evidence for a person to '
           'triage; nothing here files an issue.', '', '## Archive', '']
    a = report['archive']
    out += ['| Installations | Events | Revisions | Ingests | Refused lines | Conflicts | Ingests with a gap |',
            '|---|---|---|---|---|---|---|',
            '| %d | %d | %d | %d | %d | %d | %d |' % (a['installations'], a['events'], a['revisions'], a['ingests'],
                                                     a['refusedLines'], a['conflicts'], a['ingestsWithGap']), '',
            'A gap is detected only within one collection\'s paging: 0 does not prove completeness, since events '
            'the console evicted between two collections are not detected.', '']
    if a['excluded']:
        out += ['Left out, not materialized since their last collection: ' +
                ', '.join('`%s`' % name for name in a['excluded']) + '.', '']
    if a['refusals']:
        out += ['Refused by reason: ' + ', '.join('`%s` %d' % kv for kv in a['refusals'].items()) + '.', '']

    def yield_table(rows, key, label):
        lines = ['| %s | Flows | Delivered | Failed | In progress | Success rate | First-pass rate |' % label,
                 '|---|---|---|---|---|---|---|']
        for r in rows:
            lines.append('| %s | %d | %d | %d | %d | %s | %s |' % (_cell(r[key]), r['flows'], r['delivered'], r['failed'],
                                                                  r['inProgress'], _pct(r['successRate']),
                                                                  _pct(r['firstPassRate'])))
        return lines + ['']

    out += ['## Outcomes', '', 'Success rate is delivered over terminal (delivered plus failed) flows; first-pass rate is '
            'delivered flows without a repair over terminal flows, as on the console.', '']
    out += yield_table([dict(report['overall'], scope='all')], 'scope', 'Scope')
    out += ['### Per installation', ''] + yield_table(report['installations'], 'installation', 'Installation')
    out += ['### How each installation was classified', '',
            'Each installation is replayed through the console read at its newest archived event, not at the wall '
            'clock, so a flow still open then is in progress here. Console options not recorded at collection '
            '(`--stale-wait`, `--outer-loop`) use the console defaults (stale wait 10m, no outer loop), which can '
            'differ from what the live console showed.', '',
            '| Installation | Read at | Stale wait | Outer loop |', '|---|---|---|---|']
    for r in report['installations']:
        o = r['consoleOptions']
        out.append('| %s | %s | %s | %s |' % (
            _cell(r['installation']), r['readAt'] or '-',
            o['staleWait'] if o['staleWait'] is not None else 'default (not recorded)',
            ('yes' if o['outerLoop'] else 'no') if o['outerLoop'] is not None else 'default (not recorded)'))
    out += ['']
    out += ['### Per release', ''] + yield_table(report['releases'], 'release', 'Release')
    out += ['## Stage lead times', '', 'Between consecutive reached milestones of each flow\'s progress bar.', '',
            '| From | To | Flows | p50 | p90 |', '|---|---|---|---|---|']
    for t in report['leadTimes']:
        out.append('| %s | %s | %d | %s | %s |' % (t['from'], t['to'], t['count'], _duration(t['p50Ms']),
                                                   _duration(t['p90Ms'])))
    d = report['deliveryLeadTime']
    out += ['', 'Delivery lead time (first event to merge): %d deliveries, p50 %s, p90 %s.'
            % (d['count'], _duration(d['p50Ms']), _duration(d['p90Ms'])), '', '## Top failure causes', '']
    if report['failures']:
        out += ['| Category | Station | Cause | Flows | Share of terminal | Examples |', '|---|---|---|---|---|---|']
        for g in report['failures']:
            out.append('| %s | %s | %s | %d | %s | %s |' % (g['category'], g['station'], _cell(g['cause'] or '-'), g['count'],
                                                           _pct(g['share']), ', '.join(
                '`%s` %s (`%s`)' % (e['installation'], _cell(e['lane']), e['decided']) for e in g['examples'])))
    else:
        out.append('No failed flows.')
    out += ['', '## What delivered flows share', '',
            'Features more common among delivered flows than among failed ones: an association to investigate, not a '
            'cause.', '']
    if report['deliveredShare']:
        out += ['| Feature | Delivered | Failed | Delivered share | Failed share |', '|---|---|---|---|---|']
        for s in report['deliveredShare']:
            out.append('| `%s` | %d | %d | %s | %s |' % (_cell(s['feature']), s['delivered'], s['failed'],
                                                         _pct(s['deliveredShare']), _pct(s['failedShare'])))
    else:
        out.append('Not enough delivered flows to compare.')
    out += ['', '## Per-release deltas by failure class', '']
    classes = sorted({c for r in report['releaseDeltas'] for c in r['classes']})
    if classes and report['releaseDeltas']:
        out += ['| Release | Terminal | ' + ' | '.join(classes) + ' |', '|---|---|' + '---|' * len(classes)]
        for r in report['releaseDeltas']:
            cells = []
            for c in classes:
                e = r['classes'][c]
                text = '%d (%s)' % (e['count'], _pct(e['rate']))
                if 'delta' in e:
                    text += ' %+.1f pp' % (e['delta'] * 100)
                cells.append(text)
            out.append('| %s | %d | %s |' % (_cell(r['release']), r['terminal'], ' | '.join(cells)))
    else:
        out.append('No failure classes.')
    out += ['', '## Improvement candidates', '']
    if report['candidates']:
        for i, c in enumerate(report['candidates'], 1):
            line = '%d. **%s** (%s): %s.' % (i, c['title'], c['kind'], c['evidence'])
            if c['examples']:
                line += ' Examples: ' + ', '.join('`%s` %s (`%s`)' % (e['installation'], e['lane'], e['decided'])
                                                  for e in c['examples']) + '.'
            out.append(line)
    else:
        out.append('None: no failure group, release regression or lead time reached its evidence threshold.')
    return '\n'.join(out) + '\n'


# SQLite's companion files: writing over one corrupts the archive too.
ARCHIVE_SUFFIXES = ('', '-journal', '-wal', '-shm')


def refuse_archive_output(output, db):
    """Refuse an --output that is the archive (or a companion file): the same resolved path (symlinks
    followed) or the same file (a hard link: same device and inode)."""
    if output in (None, '-'):
        return
    target = os.path.realpath(output)
    archive = os.path.realpath(db)
    try:
        written = os.stat(output)
    except OSError:
        written = None
    for suffix in ARCHIVE_SUFFIXES:
        if target == archive + suffix:
            raise Refusal('output-is-archive', '--output names the archive itself')
        if written is not None:
            try:
                info = os.stat(archive + suffix)
            except OSError:
                continue
            if (written.st_dev, written.st_ino) == (info.st_dev, info.st_ino):
                raise Refusal('output-is-archive', '--output is a link to the archive')


def write_output(text, output):
    if output in (None, '-'):
        sys.stdout.write(text)
        return
    directory = os.path.dirname(os.path.abspath(output))
    fd, temporary = tempfile.mkstemp(prefix='.flow-archive-', dir=directory)
    try:
        with os.fdopen(fd, 'w', encoding='utf-8') as out:
            out.write(text)
        os.replace(temporary, output)
    except BaseException:
        with contextlib.suppress(FileNotFoundError):
            os.unlink(temporary)
        raise


def export(conn, installation):
    if conn.execute('SELECT 1 FROM installations WHERE name = ?', (installation,)).fetchone() is None:
        raise Refusal('installation-unknown')
    rows = sorted((ns, event_id, line) for _, line, _, ns, event_id in conn.execute(_CURRENT, (installation,)))
    return ''.join(line + '\n' for _, _, line in rows)


# ----------------------------------------------------------------------- cli

def _now(text):
    if text is None:
        return dt.datetime.now(dt.timezone.utc)
    try:
        return dt.datetime.fromtimestamp(time_ns(normalize_time(text)) / 10 ** 9, dt.timezone.utc)
    except (_LineRefused, ValueError):
        raise Refusal('now-invalid') from None


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n\n')[0])
    parser.add_argument('--db', required=True, help='archive file (created 0600)')
    sub = parser.add_subparsers(dest='command', required=True)
    c = sub.add_parser('collect', help='store a snapshot or recording')
    c.add_argument('--installation', required=True, help='installation label (lowercase name; no hostnames)')
    c.add_argument('--cluster', help='opaque cluster label (no hostnames)')
    c.add_argument('--release', help='release revision the installation runs')
    c.add_argument('--repository', help='target repository (owner/name)')
    c.add_argument('--stale-wait', help="the console's -stale-wait (for example 10m), recorded once per installation "
                                        'and used to classify its flows')
    c.add_argument('--outer-loop', choices=('true', 'false'),
                   help="the console's -outer-loop, recorded once per installation and used to classify its flows")
    c.add_argument('--replace-options', action='store_true',
                   help='replace the recorded --stale-wait/--outer-loop with the given ones (the installation is '
                        'stale until materialized again)')
    source = c.add_mutually_exclusive_group(required=True)
    source.add_argument('--file', help='snapshot JSON or JSON lines; - reads standard input')
    source.add_argument('--url', help='a port-forwarded flow console, for example http://127.0.0.1:8091')
    c.add_argument('--format', choices=['auto', 'jsonl', 'snapshot'], default='auto')
    c.add_argument('--max-bytes', type=int, default=DEFAULT_MAX_BYTES)
    c.add_argument('--max-future-skew', type=int, default=DEFAULT_MAX_FUTURE_SKEW,
                   help='seconds an event may lie after the collection time')
    c.add_argument('--timeout', type=float, default=60.0, help='overall seconds for --url')
    c.add_argument('--max-pages', type=int, default=200, help='snapshot pages for --url')
    c.add_argument('--now', help='collection time (RFC 3339) instead of the clock, for backfills and tests')
    m = sub.add_parser('materialize', help='classify flows with the flow console')
    m.add_argument('--installation')
    m.add_argument('--flow-console', help='a built flow-console binary; default: go run from this checkout')
    m.add_argument('--timeout', type=float, default=900.0, help='seconds per replay')
    r = sub.add_parser('report', help='write the cross-run report')
    r.add_argument('--format', choices=['markdown', 'json'], default='markdown')
    r.add_argument('--output', help='file to write (default standard output)')
    r.add_argument('--exclude-stale', action='store_true',
                   help='leave out (and name) installations not materialized since their last collection')
    e = sub.add_parser('export', help="write an installation's archived events as JSON lines")
    e.add_argument('--installation', required=True)
    e.add_argument('--output')
    args = parser.parse_args(argv)
    try:
        if args.command == 'collect':
            if args.max_bytes < 1 or args.max_future_skew < 0 or args.timeout <= 0 or args.max_pages < 1:
                raise Refusal('limits-invalid')
            now = _now(args.now)
            # The whole input is read and bounded before the archive is
            # opened: a refused input leaves no file behind.
            if args.url:
                lines, gap, sha, size = fetch_snapshot(args.url, args.max_bytes, args.timeout, args.max_pages)
                source_kind, fmt = 'url', 'snapshot'
            else:
                if args.file == '-':
                    data, source_kind = read_bounded(sys.stdin.buffer, args.max_bytes), 'stdin'
                else:
                    try:
                        with open(args.file, 'rb') as stream:
                            data = read_bounded(stream, args.max_bytes)
                    except OSError:
                        raise Refusal('input-unreadable') from None
                    source_kind = 'file'
                fmt, lines, gap = parse_input(data, args.format)
                sha, size = hashlib.sha256(data).hexdigest(), len(data)
            conn = open_db(args.db, create=True)
            try:
                record = ingest(conn, args.installation, lines, source=source_kind, fmt=fmt, sha256=sha, size=size,
                                now=now, max_future_skew=args.max_future_skew, cluster=args.cluster,
                                release=args.release, repository=args.repository, gap=gap,
                                stale_wait=args.stale_wait,
                                outer_loop=None if args.outer_loop is None else args.outer_loop == 'true',
                                replace_options=args.replace_options)
            finally:
                conn.close()
            print(json.dumps(record, sort_keys=True))
        elif args.command == 'materialize':
            conn = open_db(args.db, create=False)
            try:
                # Every installation is tried; one that is refused keeps its
                # previous flows and makes the command exit 1.
                summary = materialize(conn, args.installation, args.flow_console, args.timeout,
                                      keep_going=args.installation is None)
            finally:
                conn.close()
            for row in summary:
                print(json.dumps(row, sort_keys=True))
            refused = [row for row in summary if 'refused' in row]
            if refused:
                raise Refusal(refused[0]['refused'], '%d installation(s) not materialized: %s'
                              % (len(refused), ', '.join(row['installation'] for row in refused)))
        elif args.command == 'report':
            refuse_archive_output(args.output, args.db)
            conn = open_db(args.db, create=False, readonly=True)
            try:
                report = build_report(conn, exclude_stale=args.exclude_stale)
            finally:
                conn.close()
            text = (json.dumps(report, indent=2, sort_keys=True) + '\n' if args.format == 'json'
                    else render_markdown(report))
            write_output(text, args.output)
        else:
            refuse_archive_output(args.output, args.db)
            conn = open_db(args.db, create=False, readonly=True)
            try:
                text = export(conn, args.installation)
            finally:
                conn.close()
            write_output(text, args.output)
    except Refusal as refusal:
        print('flow_archive: refused: %s' % refusal, file=sys.stderr)
        return 1
    except sqlite3.Error as error:
        print('flow_archive: database error: %s' % type(error).__name__, file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
