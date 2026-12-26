"""Tests of the durable flow-event archive (tools/flow_archive.py, issue #1773).

The committed flow console fixtures are the input. Outcomes are checked
against the real flow console: a binary built from this checkout replays the
archived window (-fixture-documents) and, separately, serves the original
fixture over HTTP, whose /api/factory the archive's flows must match. The
event validator is checked against flowevent.Decode itself over generated
mutations. Every refusal has a positive twin.

The Go toolchain builds the binary. Without it the tests that need it skip,
unless AI_SDLC_REQUIRE_GO=1 (CI) makes its absence a failure.
"""
import atexit
import contextlib
import datetime as dt
import hashlib
import http.server
import io
import json
import os
from pathlib import Path
import re
import shutil
import socket
import sqlite3
import ssl
import stat
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import urllib.request

sys.path.insert(0, str(Path(__file__).resolve().parent))
import flow_archive as fa  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
FIXTURES = ROOT / 'runtime/k8s/components/flow-console/fixtures'
NOW = dt.datetime(2026, 12, 25, tzinfo=dt.timezone.utc)
# Stable ingest counts of every committed fixture: (lines, skipped, accepted).
FIXTURE_COUNTS = {
    'delivery-dora': (121, 1, 120),
    'delivery-outer-loop': (59, 1, 58),
    'evaluation-batteries-29-30': (1574, 1, 1573),
    'factory-live-2026-12-01-engine': (193, 5, 188),
    'factory-live-2026-12-01': (184, 2, 182),
    'live-battery-35': (104, 1, 103),
    'refused-then-withdrawn': (27, 1, 26),
    'reopened-issue': (55, 1, 54),
}
BASE = {'version': fa.V3, 'id': 'a' * 24, 'time': '2026-12-01T10:00:00Z', 'component': 'worker',
        'repository': 'example/app', 'issue': 7, 'workItem': '01234567-89ab-cdef-0123-456789abcdef',
        'attempt': 1, 'stage': 'execution', 'step': 'claim', 'kind': 'started', 'work': 'automated',
        'durationMs': 5, 'attributes': {'phase': 'running'}}

_BINARY = {}


def remove_binary():
    """Remove the built flow-console (about 21 MB of temporary space)."""
    directory = _BINARY.pop('directory', None)
    _BINARY.pop('path', None)
    if directory:
        shutil.rmtree(directory, ignore_errors=True)


# Removed when the module's tests end and, should that not run, at exit.
# Best effort: a SIGKILL runs neither, so the next run sweeps what an
# earlier one left (setUpModule).
atexit.register(remove_binary)

BINARY_PREFIX = 'flow-archive-test-bin-'
# An earlier run's build directory older than this is left over: no run of
# this module lasts that long, so a concurrent run's directory is kept.
STALE_BINARY_SECONDS = 6 * 3600


def sweep_stale_binaries(root, now=None):
    """Remove this user's flow-archive-test-bin-* directories in root older than STALE_BINARY_SECONDS."""
    now = time.time() if now is None else now
    removed = []
    for name in sorted(os.listdir(root)):
        path = os.path.join(root, name)
        if not name.startswith(BINARY_PREFIX):
            continue
        try:
            info = os.lstat(path)
        except OSError:
            continue
        if stat.S_ISDIR(info.st_mode) and info.st_uid == os.getuid() and now - info.st_mtime > STALE_BINARY_SECONDS:
            shutil.rmtree(path, ignore_errors=True)
            removed.append(path)
    return removed


def setUpModule():
    sweep_stale_binaries(tempfile.gettempdir())


def tearDownModule():
    remove_binary()


def flow_console():
    """A flow-console binary built once, outside the repository tree, and removed afterwards."""
    if 'error' in _BINARY:
        # A failed build is not retried by every test (each would leave a directory).
        raise AssertionError(_BINARY['error'])
    if 'path' not in _BINARY:
        if shutil.which('go') is None:
            _BINARY['path'] = None
        else:
            directory = tempfile.mkdtemp(prefix=BINARY_PREFIX)
            path = os.path.join(directory, 'flow-console')
            try:
                subprocess.run(['go', 'build', '-o', path, './components/flow-console/cmd'],
                               cwd=ROOT / 'runtime/k8s', check=True, stdin=subprocess.DEVNULL)
            except BaseException as error:
                shutil.rmtree(directory, ignore_errors=True)
                _BINARY['error'] = 'building the flow console failed: %s' % error
                raise
            _BINARY['directory'] = directory
            _BINARY['path'] = path
    if _BINARY['path'] is None:
        if os.environ.get('AI_SDLC_REQUIRE_GO') == '1':
            raise AssertionError('the Go toolchain is required (AI_SDLC_REQUIRE_GO=1)')
        raise unittest.SkipTest('the Go toolchain is not available')
    return _BINARY['path']


def line(event):
    return json.dumps(event, separators=(',', ':')).encode()


def fixture_lines(name):
    return (FIXTURES / (name + '.jsonl')).read_bytes().split(b'\n')[:-1]


class Archive(unittest.TestCase):
    """A fresh archive in a private directory for every test."""

    def setUp(self):
        self.directory = tempfile.mkdtemp(prefix='flow-archive-test-')
        os.chmod(self.directory, 0o700)
        self.addCleanup(shutil.rmtree, self.directory)
        self.path = os.path.join(self.directory, 'archive.db')
        self.conn = fa.open_db(self.path, create=True)
        self.addCleanup(self.conn.close)

    def script(self, name, body):
        path = os.path.join(self.directory, name)
        with open(path, 'w') as out:
            out.write('#!%s\nimport sys, time\n%s\n' % (sys.executable, body))
        os.chmod(path, 0o700)
        return path

    def ingest(self, name, lines, **kw):
        kw.setdefault('now', NOW)
        return fa.ingest(self.conn, name, lines, source='file', fmt='jsonl', sha256='0' * 64, size=0, **kw)

    def ingest_fixture(self, name, installation=None, **kw):
        return self.ingest(installation or name, fixture_lines(name), **kw)

    def count(self, sql, *args):
        return self.conn.execute(sql, args).fetchone()[0]

    def mutate(self, **changes):
        """BASE with changes; KeyError as a value removes the field."""
        event = dict(BASE)
        for key, value in changes.items():
            if value is KeyError:
                event.pop(key, None)
            else:
                event[key] = value
        return line(event)


class BinarySweepTests(unittest.TestCase):
    def test_only_stale_build_directories_are_swept(self):
        root = tempfile.mkdtemp(prefix='flow-archive-sweep-')
        self.addCleanup(shutil.rmtree, root, True)
        old, fresh, other = (os.path.join(root, n) for n in (BINARY_PREFIX + 'old', BINARY_PREFIX + 'new', 'keep-me'))
        for path in (old, fresh, other):
            os.mkdir(path)
        now = time.time()
        past = now - STALE_BINARY_SECONDS - 60
        os.utime(old, (past, past))
        os.utime(other, (past, past))
        kept = [BINARY_PREFIX + 'new', 'keep-me']
        if os.getuid() == 0:
            # Another user's stale directory is never removed.
            foreign = os.path.join(root, BINARY_PREFIX + 'foreign')
            os.mkdir(foreign)
            os.chown(foreign, 65534, 65534)
            os.utime(foreign, (past, past))
            kept.append(BINARY_PREFIX + 'foreign')
        self.assertEqual(sweep_stale_binaries(root, now), [old])
        self.assertEqual(sorted(os.listdir(root)), sorted(kept))


class ContractTests(unittest.TestCase):
    """The validator's closed sets are the schema's and flowevent's."""

    def test_sets_match_the_schema(self):
        schema = json.loads((ROOT / 'spec/flow-event.schema.json').read_text())
        props = schema['properties']
        self.assertEqual(set(props['version']['enum']), {fa.V1, fa.V2, fa.V3})
        self.assertEqual(set(props['stage']['enum']), fa.STAGES[fa.V3])
        self.assertEqual(set(props['component']['enum']), set(fa.STAGE_COMPONENT.values()))
        self.assertEqual(set(props['kind']['enum']), fa.KINDS)
        self.assertEqual(set(props['attributes']['propertyNames']['enum']), fa.ATTRIBUTES[fa.V3])
        self.assertEqual(set(fa.FIELDS), set(props))
        for clause in schema['allOf']:
            version = clause['if']['properties'].get('version', {}).get('const')
            if version in (fa.V1, fa.V2):
                excluded = clause['then']['properties']
                self.assertEqual(fa.STAGES[fa.V3] - set(excluded['stage']['not']['enum']), fa.STAGES[version])
                self.assertEqual(fa.ATTRIBUTES[fa.V3] - set(excluded['attributes']['propertyNames']['not']['enum']),
                                 fa.ATTRIBUTES[version])
        self.assertEqual(props['attributes']['maxProperties'], fa.MAX_ATTRIBUTES)

    def test_sets_match_flowevent(self):
        source = (ROOT / 'runtime/k8s/internal/flowevent/event.go').read_text()

        def block(name):
            body = source.split('var %s = map[string]' % name, 1)[1]
            body = body[body.index('{') + 1:]
            return re.sub(r'//[^\n]*', '', body[:body.index('}')])

        def keys(name):
            return set(re.findall(r'"([A-Za-z0-9./-]+)": ', block(name)))

        self.assertEqual(keys('attributeKeys'), fa.ATTRIBUTES[fa.V3])
        self.assertEqual(keys('previousAttributeKeys'), fa.ATTRIBUTES[fa.V2])
        self.assertEqual(keys('legacyAttributeKeys'), fa.ATTRIBUTES[fa.V1])
        self.assertEqual(keys('previousStages'), fa.STAGES[fa.V2])
        self.assertEqual(keys('legacyStages'), fa.STAGES[fa.V1])
        self.assertEqual(keys('generativeSteps'), fa.GENERATIVE_STEPS)
        self.assertEqual(dict(re.findall(r'"([a-z-]+)": "([a-z-]+)"', block('stageComponent'))), fa.STAGE_COMPONENT)
        self.assertEqual(int(re.search(r'MaxLineBytes\s*=\s*(\d+)', source).group(1)) - 1, fa.MAX_LINE_BYTES)
        self.assertEqual(int(re.search(r'MaxFixtureSize\s*=\s*(\d+)', source).group(1)), fa.MAX_REPLAY_EVENTS)
        self.assertEqual(int(re.search(r'MaxAttributes\s*=\s*(\d+)', source).group(1)), fa.MAX_ATTRIBUTES)
        factory = (ROOT / 'runtime/k8s/internal/flowconsole/factory.go').read_text()
        self.assertEqual(int(re.search(r'MaxFactoryFlows\s*=\s*(\d+)', factory).group(1)), fa.MAX_REPLAY_LANES)
        self.assertIn('const FactoryVersion = "%s"' % fa.FACTORY_VERSION, factory)


class FixtureIngestTests(Archive):
    def test_fixtures_ingest_to_stable_counts_and_reingest_is_a_no_op(self):
        for name, (lines, skipped, accepted) in FIXTURE_COUNTS.items():
            first = self.ingest_fixture(name)
            self.assertEqual((first['lines'], first['skipped'], first['accepted'], first['refused'], first['conflicts'],
                              first['duplicates']), (lines, skipped, accepted, 0, 0, 0), name)
            again = self.ingest_fixture(name)
            self.assertEqual((again['accepted'], again['duplicates'], again['refused'], again['conflicts']),
                             (0, accepted, 0, 0), name)
            self.assertEqual(self.count('SELECT COUNT(*) FROM events WHERE installation = ?', name), accepted)
        self.assertEqual(self.count('SELECT COUNT(*) FROM events'), sum(c[2] for c in FIXTURE_COUNTS.values()))
        # Every collection leaves its provenance, the no-op ones too.
        self.assertEqual(self.count('SELECT COUNT(*) FROM ingests'), 2 * len(FIXTURE_COUNTS))
        self.assertEqual(self.count('SELECT COUNT(*) FROM installations'), len(FIXTURE_COUNTS))

    def test_the_engine_recording_adds_only_its_engine_events_to_the_live_snapshot(self):
        self.ingest_fixture('factory-live-2026-12-01', 'one')
        record = self.ingest_fixture('factory-live-2026-12-01-engine', 'one')
        self.assertEqual((record['accepted'], record['duplicates'], record['conflicts']), (6, 182, 0))

    def test_recorded_versions_are_stored_in_v3_form_and_keep_their_provenance(self):
        self.ingest_fixture('evaluation-batteries-29-30', 'v1')
        self.assertEqual(self.count("SELECT COUNT(*) FROM events WHERE recorded_version != ?", fa.V1), 0)
        for (text,) in self.conn.execute('SELECT canonical FROM events'):
            event = json.loads(text)
            self.assertEqual(event['version'], fa.V3)
            self.assertIn(event['work'], ('generative', 'automated'))
        self.assertGreater(self.count("SELECT COUNT(*) FROM events WHERE work = 'generative'"), 0)

    def test_a_snapshot_document_stores_the_same_events_as_its_lines(self):
        events = [json.loads(x) for x in fixture_lines('reopened-issue') if x and not x.startswith(b'#')]
        document = {'version': 'ai-sdlc.flow-snapshot/v2', 'cursor': len(events), 'next': len(events), 'more': False,
                    'status': {'source': 'fixture'}, 'events': [{'cursor': i + 1, 'event': e} for i, e in enumerate(events)]}
        fmt, lines, gap = fa.parse_input(json.dumps(document).encode(), 'auto')
        self.assertEqual((fmt, gap), ('snapshot', False))
        self.assertEqual(self.ingest('snap', lines)['accepted'], 54)
        self.ingest_fixture('reopened-issue', 'lines')
        stored = lambda name: [r[0] for r in self.conn.execute(
            'SELECT canonical FROM events WHERE installation = ? ORDER BY id', (name,))]
        self.assertEqual(stored('snap'), stored('lines'))
        # A gap (events evicted before collection) is recorded.
        document['gap'] = True
        self.assertTrue(fa.parse_input(json.dumps(document).encode(), 'auto')[2])
        # Twin: JSON lines are not mistaken for a snapshot.
        self.assertEqual(fa.parse_input((FIXTURES / 'reopened-issue.jsonl').read_bytes(), 'auto')[0], 'jsonl')
        with self.assertRaises(fa.Refusal) as refused:
            fa.parse_input((FIXTURES / 'reopened-issue.jsonl').read_bytes(), 'snapshot')
        self.assertEqual(refused.exception.reason, 'snapshot-malformed')
        # A version that is not a string is a refused line, not a crash.
        for text in (b'{"version":[]}', b'{"version":{"a":1}}'):
            fmt, lines, _ = fa.parse_input(text, 'auto')
            self.assertEqual(fmt, 'jsonl')
            self.assertEqual(self.ingest('odd', lines)['refusals'], {'version': 1})

    def test_an_export_reingests_to_the_same_events(self):
        self.ingest_fixture('delivery-dora', 'a')
        text = fa.export(self.conn, 'a')
        record = self.ingest('b', text.encode().split(b'\n')[:-1])
        self.assertEqual((record['accepted'], record['refused']), (120, 0))
        stored = lambda name: [r[0] for r in self.conn.execute(
            'SELECT canonical FROM events WHERE installation = ? ORDER BY id', (name,))]
        self.assertEqual(stored('a'), stored('b'))


class RefusalTests(Archive):
    """Each refusal is counted by reason; its positive twin is stored."""

    def verdict(self, raw):
        state, value = fa.validate_line(raw)
        return value if state == 'refused' else state

    def pair(self, refused, accepted, reason):
        self.assertEqual(self.verdict(refused), reason, refused[:200])
        self.assertEqual(self.verdict(accepted), 'event', accepted[:200])

    def test_line_refusals_and_their_twins(self):
        outer = dict(BASE, stage='build', component='delivery-controller', step='image')
        cases = [
            # (refused line, accepted twin, reason)
            (self.mutate(attributes={'phase': 'x' * 64}) + b' ' * 4000, self.mutate(), 'oversized-line'),
            (b'{"version":"\xff"}', self.mutate(), 'encoding'),
            (line(BASE)[:-1], line(BASE), 'malformed'),
            (line(BASE)[:-1] + b',"issue":8}', line(BASE), 'duplicate-key'),
            (line(BASE)[:-1] + b',"latencyMs":NaN}', line(BASE)[:-1] + b',"latencyMs":3}', 'malformed'),
            (line(BASE) + b' {}', line(BASE) + b'   ', 'malformed'),
            (b'[1]', line(BASE), 'not-object'),
            (self.mutate(Issue=7), self.mutate(), 'unknown-field'),
            (self.mutate(prompt='x'), self.mutate(), 'unknown-field'),
            (self.mutate(version='ai-sdlc.flow-event/v4'), self.mutate(), 'version'),
            (self.mutate(id='A' * 24), self.mutate(), 'id'),
            (self.mutate(id='a' * 24 + '\n'), self.mutate(), 'id'),
            (self.mutate(time='2026-13-01T10:00:00Z'), self.mutate(time='2026-12-01T10:00:00+05:30'), 'time'),
            (self.mutate(time='1999-12-31T23:59:59Z'), self.mutate(time='2000-01-01T00:30:00-01:00'), 'time'),
            # The UTC form is what the archive replays, and Decode checks its year again.
            (self.mutate(time='2000-01-01T00:30:00+01:00'), self.mutate(time='2000-01-01T01:30:00+01:00'), 'time'),
            # Go checks the year in the line's own offset: 1999 there is refused even when UTC is in 2000.
            (self.mutate(time='1999-12-31T23:30:00-01:00'), self.mutate(time='2000-01-01T00:30:00Z'), 'time'),
            (self.mutate(time='2026-12-01 10:00:00Z'), self.mutate(time='2026-12-01T10:00:00.123456789Z'), 'time'),
            (self.mutate(time='2026-12-01T10:00:00+24:00'), self.mutate(time='2026-12-01T10:00:00-23:59'), 'time'),
            (self.mutate(time=1764583200), self.mutate(), 'time'),
            (self.mutate(stage='testing'), self.mutate(), 'stage'),
            (line(dict(outer, version=fa.V2)), line(outer), 'stage'),
            (self.mutate(component='verifier'), self.mutate(), 'component'),
            (self.mutate(kind='succeeded'), self.mutate(kind='completed'), 'kind'),
            (self.mutate(kind=['started']), self.mutate(), 'kind'),
            (self.mutate(work='generative'), self.mutate(), 'work'),
            (self.mutate(step='model-call', work='automated'), self.mutate(step='model-call', work='generative'), 'work'),
            (self.mutate(version=fa.V1), self.mutate(version=fa.V1, work=KeyError), 'work'),
            (self.mutate(work=KeyError), self.mutate(), 'work'),
            (self.mutate(repository='Example/App'), self.mutate(repository=KeyError), 'repository'),
            (self.mutate(repository=''), self.mutate(), 'repository'),
            (self.mutate(issue=0), self.mutate(issue=1), 'issue'),
            (self.mutate(issue=True), self.mutate(issue=1 << 30), 'issue'),
            (self.mutate(issue=7.0), self.mutate(), 'issue'),
            (self.mutate(workItem='not-a-uuid'), self.mutate(), 'work-item'),
            (self.mutate(issue=KeyError, workItem=KeyError), self.mutate(issue=KeyError), 'no-lane'),
            (self.mutate(attempt=0), self.mutate(attempt=1000), 'attempt'),
            (self.mutate(attempt=1001), self.mutate(attempt=KeyError), 'attempt'),
            (self.mutate(step=''), self.mutate(step=KeyError), 'step'),
            (self.mutate(step='Claim'), self.mutate(), 'step'),
            (self.mutate(diagnostic='x' * 81), self.mutate(diagnostic='x' * 80), 'diagnostic'),
            (self.mutate(diagnostic=None), self.mutate(), 'diagnostic'),
            (self.mutate(durationMs=0), self.mutate(durationMs=fa.MAX_MS), 'duration'),
            (self.mutate(durationMs=fa.MAX_MS + 1), self.mutate(durationMs=1), 'duration'),
            (self.mutate(latencyMs=-1), self.mutate(latencyMs=1), 'latency'),
            (self.mutate(attributes={k: '1' for k in sorted(fa.ATTRIBUTES[fa.V1])[:9]}),
             self.mutate(attributes={k: '1' for k in sorted(fa.ATTRIBUTES[fa.V1])[:8]}), 'attributes'),
            (self.mutate(attributes=None), self.mutate(attributes={}), 'attributes'),
            (self.mutate(version=fa.V2, attributes={'module': 'm'}), self.mutate(attributes={'module': 'm'}),
             'attribute-key'),
            (self.mutate(version=fa.V1, work=KeyError, attributes={'round': '1'}),
             self.mutate(version=fa.V2, attributes={'round': '1'}), 'attribute-key'),
            (self.mutate(attributes={'phase': 'has space'}), self.mutate(attributes={'phase': 'a.b:c-d_1'}),
             'attribute-value'),
            (self.mutate(attributes={'phase': 1}), self.mutate(attributes={'phase': '1'}), 'attribute-value'),
        ]
        reasons = set()
        for refused, accepted, reason in cases:
            with self.subTest(reason=reason, line=refused[:120]):
                self.pair(refused, accepted, reason)
                reasons.add(reason)
        # Blank and comment lines are skipped, not refused.
        self.assertEqual(self.verdict(b'   '), 'skip')
        self.assertEqual(self.verdict(b'# a comment'), 'skip')
        # Every line-level reason the validator can give has a case.
        source = Path(fa.__file__).read_text()
        named = set(re.findall(r"_LineRefused\('([a-z-]+)'\)", source)) | set(
            re.findall(r"return 'refused', '([a-z-]+)'", source))
        self.assertEqual(named - reasons, set())

    def test_the_line_bound_is_flowevent_s(self):
        padding = fa.MAX_LINE_BYTES - len(self.mutate(diagnostic='x'))
        fits = self.mutate(diagnostic='x') + b' ' * padding
        self.assertEqual(len(fits), fa.MAX_LINE_BYTES)
        self.assertEqual(self.verdict(fits), 'event')
        self.assertEqual(self.verdict(fits + b' '), 'oversized-line')

    def test_refused_lines_are_counted_in_the_ingest_record(self):
        lines = [line(BASE), b'not json', self.mutate(id='b' * 24, kind='x'), self.mutate(id='c' * 24, kind='y'), b'',
                 b'# note']
        record = self.ingest('one', lines)
        self.assertEqual((record['accepted'], record['refused'], record['skipped'], record['lines']), (1, 3, 2, 6))
        self.assertEqual(record['refusals'], {'kind': 2, 'malformed': 1})
        stored = self.conn.execute('SELECT refused, refusals FROM ingests WHERE id = ?', (record['ingest'],)).fetchone()
        self.assertEqual((stored[0], json.loads(stored[1])), (3, {'kind': 2, 'malformed': 1}))

    def test_a_conflicting_duplicate_is_refused_and_the_stored_event_kept(self):
        self.ingest('one', [line(BASE)])
        changed = self.mutate(kind='completed')
        record = self.ingest('one', [changed])
        self.assertEqual((record['accepted'], record['conflicts'], record['refusals']), (0, 1, {'conflict': 1}))
        self.assertEqual(json.loads(self.conn.execute('SELECT canonical FROM events').fetchone()[0])['kind'], 'started')
        # Twin: the identical event again is a duplicate, not a conflict.
        record = self.ingest('one', [line(BASE)])
        self.assertEqual((record['duplicates'], record['conflicts']), (1, 0))
        # The same instant written differently is the same event.
        record = self.ingest('one', [self.mutate(time='2026-12-01T11:00:00.000+01:00')])
        self.assertEqual((record['duplicates'], record['conflicts']), (1, 0))
        # Within one input too: first content wins, a different one conflicts.
        record = self.ingest('two', [line(BASE), changed, line(BASE)])
        self.assertEqual((record['accepted'], record['conflicts'], record['duplicates']), (1, 1, 1))
        # Another installation may hold the same id.
        self.assertEqual(self.ingest('three', [changed])['accepted'], 1)

    def test_a_future_event_beyond_the_skew_is_refused(self):
        late = NOW + dt.timedelta(seconds=fa.DEFAULT_MAX_FUTURE_SKEW + 1)
        within = NOW + dt.timedelta(seconds=fa.DEFAULT_MAX_FUTURE_SKEW)
        stamp = lambda t: t.strftime('%Y-%m-%dT%H:%M:%SZ')
        record = self.ingest('one', [self.mutate(time=stamp(late)), self.mutate(id='b' * 24, time=stamp(within))])
        self.assertEqual((record['accepted'], record['refusals']), (1, {'future-time': 1}))
        # The clock moved forward: the same event is now accepted.
        record = self.ingest('one', [self.mutate(time=stamp(late))], now=NOW + dt.timedelta(hours=2))
        self.assertEqual(record['accepted'], 1)
        # The horizon keeps the collection time's fraction of a second.
        exact = dt.datetime(2026, 12, 25, 0, 0, 0, 900000, tzinfo=dt.timezone.utc)
        record = self.ingest('two', [self.mutate(id='d' * 24, time='2026-12-25T00:00:00.8Z'),
                                     self.mutate(id='e' * 24, time='2026-12-25T00:00:00.95Z')],
                             now=exact, max_future_skew=0)
        self.assertEqual((record['accepted'], record['refusals']), (1, {'future-time': 1}))
        # Old events (a backfill) are accepted.
        self.assertEqual(self.ingest('one', [self.mutate(id='c' * 24, time='2000-01-01T00:00:00Z')])['accepted'], 1)

    def hold(self, **changes):
        event = {'version': fa.V3, 'id': 'd' * 24, 'time': '2026-12-01T10:00:00Z', 'component': 'intake',
                 'repository': 'example/app', 'issue': 9, 'stage': 'intake', 'step': 'held', 'kind': 'waiting',
                 'work': 'automated', 'diagnostic': 'intake-held', 'attributes': {'waitedMs': '1000'}}
        event.update(changes)
        return line(event)

    def current(self, installation='one'):
        return [json.loads(x) for x in fa.export(self.conn, installation).splitlines()]

    def test_a_revision_the_console_makes_is_kept_as_a_revision(self):
        self.ingest('one', [self.hold()])
        renewed = self.hold(time='2026-12-01T10:05:00Z', attributes={'waitedMs': '301000'})
        record = self.ingest('one', [renewed])
        self.assertEqual((record['accepted'], record['revisions'], record['conflicts'], record['duplicates']),
                         (0, 1, 0, 0))
        self.assertEqual(self.current()[0]['attributes'], {'waitedMs': '301000'})
        # The first content stays stored; the revision is appended.
        self.assertEqual(json.loads(self.conn.execute('SELECT canonical FROM events').fetchone()[0])['time'],
                         '2026-12-01T10:00:00Z')
        self.assertEqual(self.ingest('one', [renewed])['duplicates'], 1)
        # Back to an earlier content is a revision too: the newest one is current.
        self.assertEqual(self.ingest('one', [self.hold()])['revisions'], 1)
        self.assertEqual(self.current()[0]['time'], '2026-12-01T10:00:00Z')
        # Within one input, each later revisable content follows the one before.
        record = self.ingest('two', [self.hold(), renewed, renewed])
        self.assertEqual((record['accepted'], record['revisions'], record['duplicates']), (1, 1, 1))
        for sql in ('UPDATE revisions SET canonical = 1', 'DELETE FROM revisions'):
            with self.subTest(sql=sql), self.assertRaises(sqlite3.DatabaseError):
                self.conn.execute(sql)

    def test_revisable_events_are_the_console_s(self):
        verdict = dict(BASE, id='e' * 24, component='verifier', stage='verification', step='verdict', kind='failed')
        review = dict(verdict, stage='review')
        stranded = dict(BASE, id='e' * 24, component='release-manager', stage='merge', step='stranded', kind='blocked')
        cases = [(self.hold(), self.hold(attributes={'waitedMs': '2'}), True),
                 (line(stranded), line(dict(stranded, attributes={'reason': 'other'})), True),
                 # A hold is released (completed), renewed, and held again after a release
                 # (the row is upserted under the same id).
                 (self.hold(), self.hold(kind='completed'), True),
                 (self.hold(kind='completed'), self.hold(kind='completed', attributes={'waitedMs': '3'}), True),
                 (self.hold(kind='completed'), self.hold(), True),
                 # Kinds the console never gives these families are conflicts.
                 (self.hold(), self.hold(kind='failed'), False),
                 (self.hold(kind='completed'), self.hold(kind='stopped-safely'), False),
                 (line(stranded), line(dict(stranded, kind='failed')), False),
                 (line(stranded), line(dict(stranded, kind='completed')), False),
                 (line(verdict), line(dict(verdict, attributes={'decision': 'x'})), True),
                 (line(verdict), line(dict(verdict, kind='stopped-safely')), True),
                 (line(review), line(dict(review, attributes={'findings': 'missing-test.major'})), True),
                 # A completed verdict, a review stop and another step are not revised by the console.
                 (line(verdict), line(dict(verdict, kind='completed')), False),
                 (line(review), line(dict(review, kind='stopped-safely')), False),
                 # A verdict keeps the kind its id was first read with; only a failed
                 # verification becomes stopped-safely.
                 (line(dict(verdict, kind='stopped-safely')), line(dict(verdict, kind='stopped-safely',
                                                                        attributes={'decision': 'x'})), True),
                 (line(dict(verdict, kind='stopped-safely')), line(verdict), False),
                 (line(dict(review, kind='completed')), line(review), False),
                 (line(dict(verdict, kind='completed')), line(verdict), False),
                 (line(BASE), line(dict(BASE, attributes={'phase': 'other'})), False),
                 # The identity of a revisable event does not change.
                 (self.hold(), self.hold(issue=10), False),
                 (self.hold(), self.hold(repository='example/other'), False)]
        for i, (first, second, revision) in enumerate(cases):
            with self.subTest(case=i):
                name = 'r%d' % i
                self.ingest(name, [first])
                record = self.ingest(name, [second])
                self.assertEqual((record['revisions'], record['conflicts']), (1, 0) if revision else (0, 1))
                # A conflict stores nothing: the current content stays the first.
                stored = self.count('SELECT COUNT(*) FROM revisions WHERE installation = ?', name)
                self.assertEqual(stored, 1 if revision else 0)

    def test_report_keys_and_features(self):
        # Deciding times sort by instant, not as text.
        flows = [{'decided_time': t, 'installation': 'a', 'lane': l} for t, l in
                 (('2026-12-25T12:00:00.5Z', 'x'), ('2026-12-25T12:00:00Z', 'y'), ('2026-12-25T12:00:00.55Z', 'z'))]
        self.assertEqual([f['lane'] for f in sorted(flows, key=fa._decided_order)], ['y', 'x', 'z'])
        # Unrecorded attempts are not one attempt.
        base = {'repaired': 0, 'installation': 'a', 'release': 'r1', 'path': None, 'repository': None}
        self.assertEqual([fa._features(dict(base, attempts=n))[0] for n in (0, None, 1, 2)],
                         ['attempts=unrecorded', 'attempts=unrecorded', 'attempts=1', 'attempts=>1'])
        # Token totals saturate where SQLite's INTEGER ends, as the console's sums do.
        big = {'usage': {'input': 9007199254740991, 'output': 1}}
        flow = {'lane': 'l', 'outcome': 'failed', 'category': 'c', 'station': 's', 'first': '2026-12-25T00:00:00Z',
                'last': '2026-12-25T00:00:01Z', 'engine': [big] * 1025}
        row = fa._flow_row('a', flow, {}, None)
        self.assertIn(fa.MAX_TOKENS, row)
        self.conn.execute('CREATE TEMP TABLE t (v INTEGER)')
        self.conn.execute('INSERT INTO t VALUES (?)', (fa.MAX_TOKENS,))
        # Twin: small totals are exact sums.
        self.assertIn(2050, fa._flow_row('a', dict(flow, engine=[{'usage': {'input': 2, 'output': 2}}] * 1025), {},
                                         None))

    def test_the_replay_environment_pins_go(self):
        hostile = {'GOFLAGS': '-mod=mod', 'GOWORK': '/elsewhere/go.work', 'GOTOOLCHAIN': 'go1.99.0+auto',
                   'DATABASE_URL': 'postgres://example.invalid/db', 'AI_SDLC_FLOW_CONSOLE_STALE_WAIT': '1s',
                   'LANG': 'C.UTF-8'}
        with unittest.mock.patch.dict(os.environ, hostile):
            env = fa._replay_env()
        self.assertEqual({k: env[k] for k in fa.REPLAY_GO_ENV}, {'GOFLAGS': '-mod=readonly', 'GOWORK': 'off',
                                                                   'GOTOOLCHAIN': 'local'})
        self.assertNotIn('DATABASE_URL', env)
        self.assertNotIn('AI_SDLC_FLOW_CONSOLE_STALE_WAIT', env)
        # Twin: the rest of the environment passes through.
        self.assertEqual(env['LANG'], 'C.UTF-8')
        # The child really receives it.
        dump = os.path.join(tempfile.mkdtemp(dir=self.directory), 'env.json')
        probe = self.script('probe', 'import json, os\njson.dump(dict(os.environ), open(%r, "w"))\nsys.exit(3)' % dump)
        with unittest.mock.patch.dict(os.environ, hostile), self.assertRaises(fa.Refusal):
            fa.replay([line(BASE).decode()], None, flow_console=probe)
        with open(dump) as f:
            seen = json.load(f)
        self.assertEqual((seen['GOFLAGS'], seen['GOWORK'], seen['GOTOOLCHAIN']), ('-mod=readonly', 'off', 'local'))

    def test_the_built_console_is_removed_when_the_tests_end(self):
        if shutil.which('go') is None:
            self.skipTest('the Go toolchain is not available')
        script = ('import sys; sys.path.insert(0, %r); import test_flow_archive as t; '
                  'print(t.flow_console(), flush=True)' % str(Path(__file__).resolve().parent))
        out = subprocess.run([sys.executable, '-c', script], capture_output=True, text=True, timeout=600, check=True)
        built = Path(out.stdout.strip())
        self.assertEqual(built.name, 'flow-console')
        self.assertFalse(built.parent.exists(), 'the built console outlived its process')
        # Twin: within the process the binary is there, and removing it is explicit.
        binary = Path(flow_console())
        self.assertTrue(binary.exists())

    def test_an_event_sqlite_cannot_hold_is_refused(self):
        late = dt.datetime(2300, 1, 1, tzinfo=dt.timezone.utc)
        record = self.ingest('one', [self.mutate(time='2290-01-01T00:00:00Z'),
                                     self.mutate(id='b' * 24, time='2262-04-11T23:47:16Z')], now=late)
        self.assertEqual((record['accepted'], record['refusals']), (1, {'time-range': 1}))

    def test_labels_are_checked(self):
        for key, bad, good in (('installation', 'Has Space', 'sno-1'), ('cluster', 'a/b', 'c1'),
                               ('release', 'v 1', 'v0.1.0-rc.1'), ('repository', 'nope', 'example/app')):
            with self.subTest(key=key):
                kw = {'installation': 'x'}
                kw[key] = bad
                name = kw.pop('installation')
                with self.assertRaises(fa.Refusal) as refused:
                    self.ingest(name, [line(BASE)], **kw)
                self.assertEqual(refused.exception.reason, key + '-invalid')
                kw[key] = good
                name = kw.pop('installation', 'x')
                self.assertEqual(self.ingest(name, [self.mutate(id=hashlib.sha256(key.encode()).hexdigest()[:24])],
                                             **kw)['refused'], 0)

    def test_labels_that_read_as_hosts_are_refused(self):
        for label in ('beta.example.com', 'console.cluster.local', 'api.sno.lab', 'host.lan', '10.0.0.1',
                      'example.com.', 'beta.example.com.', 'host.xn--p1ai', 'xn--80ak6aa92e.xn--p1ai'):
            for key in ('installation', 'cluster'):
                with self.subTest(label=label, key=key), self.assertRaises(fa.Refusal) as refused:
                    self.ingest(label if key == 'installation' else 'x', [line(BASE)],
                                **({'cluster': label} if key == 'cluster' else {}))
                self.assertEqual(refused.exception.reason, key + '-invalid')
        self.assertEqual(self.count('SELECT COUNT(*) FROM installations'), 0)
        # Twins: opaque labels, dotted or not, are admitted.
        for i, label in enumerate(('beta-2026-12-a', 'sno-1.2', 'v0.1', 'c7f3a', 'lab-3.10.1')):
            with self.subTest(admitted=label):
                record = self.ingest(label, [self.mutate(id='%024x' % (i + 1))], cluster=label)
                self.assertEqual(record['accepted'], 1)

    def test_releases_that_read_as_hosts_or_addresses_are_refused(self):
        for release in ('192.168.4.24', '10.0.0.1:8080', 'api.x.example.com:6443', 'beta.example.com',
                        'console.cluster.local.', 'host.xn--p1ai', 'API.Example.COM', '2001:db8::1', 'fe80::1',
                        '2001:0db8:0000:0000:0000:ff00:0042:8329', '1::'):
            with self.subTest(release=release), self.assertRaises(fa.Refusal) as refused:
                self.ingest('x', [line(BASE)], release=release)
            self.assertEqual(refused.exception.reason, 'release-invalid')
        self.assertEqual(self.count('SELECT COUNT(*) FROM installations'), 0)
        # Twins: versions and revisions, dotted or not, are admitted.
        for i, release in enumerate(('v0.1.0-alpha.3', '1.0.0-alpha.beta', 'v0.1.0-rc.final', '0.1.0', '2cca735',
                                     'main', '1.2.3.4-rc1', 'V2.0', '1.2.3', 'dead:beef', 'v1:2', 'build:2001')):
            with self.subTest(admitted=release):
                record = self.ingest('x', [self.mutate(id='%024x' % (i + 1))], release=release)
                self.assertEqual(record['accepted'], 1)

    def test_a_cluster_label_change_is_refused_without_any_write(self):
        self.ingest('one', [line(BASE)], cluster='c1')
        ingests = self.count('SELECT COUNT(*) FROM ingests')
        with self.assertRaises(fa.Refusal) as refused:
            self.ingest('one', [self.mutate(id='b' * 24)], cluster='c2')
        self.assertEqual(refused.exception.reason, 'installation-identity')
        self.assertEqual((self.count('SELECT COUNT(*) FROM ingests'), self.count('SELECT COUNT(*) FROM events')),
                         (ingests, 1))
        self.assertEqual(self.ingest('one', [self.mutate(id='b' * 24)], cluster='c1', release='r2')['accepted'], 1)
        self.assertEqual(self.conn.execute("SELECT release FROM installations").fetchone()[0], 'r2')


class StorageTests(Archive):
    def test_the_database_is_created_0600_whatever_the_umask(self):
        old = os.umask(0)
        try:
            path = os.path.join(self.directory, 'new', 'archive.db')
            fa.open_db(path, create=True).close()
        finally:
            os.umask(old)
        self.assertEqual(stat.S_IMODE(os.stat(path).st_mode), 0o600)
        self.assertEqual(stat.S_IMODE(os.stat(os.path.dirname(path)).st_mode), 0o700)
        self.assertEqual(stat.S_IMODE(os.stat(self.path).st_mode), 0o600)

    def test_a_readable_database_is_refused_and_0600_accepted(self):
        for mode in (0o644, 0o640, 0o604, 0o620, 0o602, 0o610):
            with self.subTest(mode=oct(mode)):
                os.chmod(self.path, mode)
                with self.assertRaises(fa.Refusal) as refused:
                    fa.open_db(self.path, create=False)
                self.assertEqual(refused.exception.reason, 'database-mode')
        os.chmod(self.path, 0o600)
        fa.open_db(self.path, create=False).close()

    def test_a_world_writable_parent_is_refused(self):
        parent = os.path.join(self.directory, 'shared')
        os.mkdir(parent)
        os.chmod(parent, 0o777)
        with self.assertRaises(fa.Refusal) as refused:
            fa.open_db(os.path.join(parent, 'a.db'), create=True)
        self.assertEqual(refused.exception.reason, 'database-parent-world-writable')
        self.assertFalse(os.path.exists(os.path.join(parent, 'a.db')))
        os.chmod(parent, 0o755)
        fa.open_db(os.path.join(parent, 'a.db'), create=True).close()

    def test_a_symlinked_or_missing_database_is_refused(self):
        link = os.path.join(self.directory, 'link.db')
        os.symlink(self.path, link)
        with self.assertRaises(fa.Refusal) as refused:
            fa.open_db(link, create=True)
        self.assertEqual(refused.exception.reason, 'database-not-regular-file')
        with self.assertRaises(fa.Refusal) as refused:
            fa.open_db(os.path.join(self.directory, 'absent.db'), create=False)
        self.assertEqual(refused.exception.reason, 'database-missing')
        self.assertFalse(os.path.exists(os.path.join(self.directory, 'absent.db')))

    def test_reading_commands_never_create_or_change_the_schema(self):
        empty = os.path.join(self.directory, 'empty.db')
        fd = os.open(empty, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        os.close(fd)
        with self.assertRaises(fa.Refusal) as refused:
            fa.open_db(empty, create=False)
        self.assertEqual(refused.exception.reason, 'database-schema')
        self.assertEqual(os.path.getsize(empty), 0)
        # Twin: an archive opens for reading, and a report leaves its bytes unchanged.
        self.ingest('one', [line(BASE)])
        fa.materialize(self.conn, flow_console=flow_console())
        self.conn.close()
        before = Path(self.path).read_bytes()
        out = os.path.join(self.directory, 'report.md')
        self.assertEqual(fa.main(['--db', self.path, 'report', '--output', out]), 0)
        self.assertEqual(Path(self.path).read_bytes(), before)
        exported = os.path.join(self.directory, 'window.jsonl')
        self.assertEqual(fa.main(['--db', self.path, 'export', '--installation', 'one', '--output', exported]), 0)
        self.assertEqual(Path(exported).read_bytes(), line(dict(BASE, version=fa.V3)) + b'\n')
        self.assertEqual(Path(self.path).read_bytes(), before)
        self.conn = fa.open_db(self.path, create=False)
        self.addCleanup(self.conn.close)

    def test_an_archive_of_schema_1_is_refused(self):
        # Schema 1 had no recorded console options: it is refused, never read
        # or extended.
        old = os.path.join(self.directory, 'schema1.db')
        other = sqlite3.connect(old)
        other.execute('CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)')
        other.execute("INSERT INTO meta VALUES ('schema', '1')")
        other.execute('CREATE TABLE installations (name TEXT PRIMARY KEY, cluster TEXT, repository TEXT, '
                      'release TEXT, first_seen TEXT NOT NULL, last_seen TEXT NOT NULL)')
        other.commit()
        other.close()
        os.chmod(old, 0o600)
        before = Path(old).read_bytes()
        for create, readonly in ((False, False), (False, True), (True, False)):
            with self.subTest(create=create, readonly=readonly), self.assertRaises(fa.Refusal) as refused:
                fa.open_db(old, create=create, readonly=readonly)
            self.assertEqual(refused.exception.reason, 'database-schema')
        self.assertEqual(Path(old).read_bytes(), before)
        self.assertEqual(fa.SCHEMA_VERSION, 2)

    def test_a_foreign_database_is_refused_before_any_setting(self):
        foreign = os.path.join(self.directory, 'foreign.db')
        other = sqlite3.connect(foreign)
        other.execute('PRAGMA journal_mode=WAL')
        other.execute('CREATE TABLE t (x)')
        other.execute('INSERT INTO t VALUES (1)')
        other.commit()
        other.close()
        os.chmod(foreign, 0o600)
        before = Path(foreign).read_bytes()
        for create, readonly in ((False, False), (False, True), (True, False)):
            with self.subTest(create=create, readonly=readonly), self.assertRaises(fa.Refusal) as refused:
                fa.open_db(foreign, create=create, readonly=readonly)
            self.assertEqual(refused.exception.reason, 'database-schema')
        self.assertEqual(Path(foreign).read_bytes(), before)
        check = sqlite3.connect(foreign)
        self.assertEqual(check.execute('PRAGMA journal_mode').fetchone()[0], 'wal')
        check.close()
        # Twin: a read-only open of the archive cannot write.
        self.conn.close()
        reader = fa.open_db(self.path, create=False, readonly=True)
        with self.assertRaises(sqlite3.OperationalError):
            reader.execute("INSERT INTO meta VALUES ('x', 'y')")
        reader.close()
        self.conn = fa.open_db(self.path, create=False)
        self.addCleanup(self.conn.close)
        # Twin: collect opens an existing archive, and creates the schema in
        # an empty file.
        fa.open_db(self.path, create=True).close()
        empty = os.path.join(self.directory, 'empty.db')
        os.close(os.open(empty, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600))
        fa.open_db(empty, create=True).close()
        fa.open_db(empty, create=False).close()

    def test_events_and_ingests_are_append_only(self):
        self.ingest('one', [line(BASE)])
        for sql in ("UPDATE events SET kind = 'failed'", 'DELETE FROM events', "UPDATE ingests SET refused = 0",
                    'DELETE FROM ingests'):
            with self.subTest(sql=sql), self.assertRaises(sqlite3.DatabaseError):
                self.conn.execute(sql)
        self.assertEqual(self.count('SELECT COUNT(*) FROM events'), 1)
        # Twin: inserting stays possible.
        self.assertEqual(self.ingest('one', [self.mutate(id='b' * 24)])['accepted'], 1)

    def test_an_ingest_that_fails_mid_way_writes_nothing(self):
        class Faulty:
            def __init__(self, conn, fail_at):
                self.conn, self.fail_at, self.inserts = conn, fail_at, 0

            def execute(self, sql, *args):
                if sql.startswith('INSERT INTO events'):
                    self.inserts += 1
                    if self.inserts == self.fail_at:
                        raise sqlite3.OperationalError('injected')
                return self.conn.execute(sql, *args)

        lines = fixture_lines('reopened-issue')
        with self.assertRaises(sqlite3.OperationalError):
            fa.ingest(Faulty(self.conn, 30), 'one', lines, source='file', fmt='jsonl', sha256='0' * 64, size=0, now=NOW)
        self.assertEqual([self.count('SELECT COUNT(*) FROM %s' % t) for t in ('installations', 'ingests', 'events')],
                         [0, 0, 0])
        self.assertEqual(fa.ingest(Faulty(self.conn, 0), 'one', lines, source='file', fmt='jsonl', sha256='0' * 64,
                                   size=0, now=NOW)['accepted'], 54)

    def test_a_process_killed_mid_ingest_leaves_nothing_behind(self):
        script = '''
import os, sys
sys.path.insert(0, %r)
import flow_archive as fa
import datetime as dt
class Crash:
    def __init__(self, conn): self.conn, self.n = conn, 0
    def execute(self, sql, *args):
        if sql.startswith('INSERT INTO events'):
            self.n += 1
            if self.n == 40:
                os._exit(9)
        return self.conn.execute(sql, *args)
conn = fa.open_db(sys.argv[1], create=True)
lines = open(sys.argv[2], 'rb').read().split(b'\\n')
fa.ingest(Crash(conn), 'one', lines, source='file', fmt='jsonl', sha256='0' * 64, size=0,
          now=dt.datetime(2026, 12, 25, tzinfo=dt.timezone.utc))
''' % str(ROOT / 'tools')
        path = os.path.join(self.directory, 'crash.db')
        result = subprocess.run([sys.executable, '-c', script, path, str(FIXTURES / 'reopened-issue.jsonl')],
                                stdin=subprocess.DEVNULL, capture_output=True, timeout=60)
        self.assertEqual(result.returncode, 9, result.stderr)
        conn = fa.open_db(path, create=False)
        try:
            self.assertEqual([conn.execute('SELECT COUNT(*) FROM %s' % t).fetchone()[0]
                              for t in ('installations', 'ingests', 'events')], [0, 0, 0])
            self.assertEqual(fa.ingest(conn, 'one', fixture_lines('reopened-issue'), source='file', fmt='jsonl',
                                       sha256='0' * 64, size=0, now=NOW)['accepted'], 54)
        finally:
            conn.close()


    HOT_JOURNAL_CRASH = '''
import os, sys
sys.path.insert(0, %r)
import flow_archive as fa
import datetime as dt
class Crash:
    def __init__(self, conn): self.conn, self.n = conn, 0
    def execute(self, sql, *args):
        if sql.startswith('INSERT INTO events'):
            self.n += 1
            if self.n == 600:
                os._exit(9)
        return self.conn.execute(sql, *args)
conn = fa.open_db(sys.argv[1], create=False)
if len(sys.argv) > 3:
    # Committed before the crash: the state the rollback returns to.
    conn.execute("UPDATE meta SET value = ? WHERE key = 'schema'", (sys.argv[3],))
# A one-page cache spills changed pages into the file before the commit, so
# the crash leaves a hot journal that only a rollback can undo.
conn.execute('PRAGMA cache_size=1')
lines = open(sys.argv[2], 'rb').read().split(b'\\n')
fa.ingest(Crash(conn), 'two', lines, source='file', fmt='jsonl', sha256='0' * 64, size=0,
          now=dt.datetime(2026, 12, 25, tzinfo=dt.timezone.utc))
''' % str(ROOT / 'tools')

    def crash_with_hot_journal(self, schema=None):
        path = os.path.join(self.directory, 'hot.db')
        conn = fa.open_db(path, create=True)
        fa.ingest(conn, 'one', fixture_lines('reopened-issue'), source='file', fmt='jsonl', sha256='0' * 64, size=0,
                  now=NOW)
        conn.close()
        result = subprocess.run([sys.executable, '-c', self.HOT_JOURNAL_CRASH, path,
                                 str(FIXTURES / 'evaluation-batteries-29-30.jsonl')] + ([schema] if schema else []),
                                stdin=subprocess.DEVNULL, capture_output=True, timeout=60)
        self.assertEqual(result.returncode, 9, result.stderr)
        self.assertGreater(os.path.getsize(path + '-journal'), 0, 'the crash left no hot journal')
        return path

    def test_a_crash_that_leaves_a_hot_journal_is_rolled_back_on_the_next_open(self):
        path = self.crash_with_hot_journal()
        # Even a read-only command (report, export) recovers the archive.
        conn = fa.open_db(path, create=False, readonly=True)
        try:
            self.assertEqual(conn.execute('PRAGMA integrity_check').fetchone()[0], 'ok')
            self.assertEqual([conn.execute('SELECT COUNT(*) FROM %s' % t).fetchone()[0]
                              for t in ('installations', 'ingests', 'events')], [1, 1, 54])
        finally:
            conn.close()
        self.assertFalse(os.path.exists(path + '-journal'))
        conn = fa.open_db(path, create=False)
        try:
            self.assertEqual(fa.ingest(conn, 'two', fixture_lines('reopened-issue'), source='file', fmt='jsonl',
                                       sha256='0' * 64, size=0, now=NOW)['accepted'], 54)
        finally:
            conn.close()

    def test_a_hot_journal_is_recovered_without_the_error_code_attribute(self):
        # Python before 3.11 puts no sqlite_errorcode on the error: the
        # non-empty journal beside the file decides.
        path = self.crash_with_hot_journal()
        real = fa._schema_row
        calls = []

        def schema_row(uri):
            calls.append(uri)
            if len(calls) == 1:
                raise sqlite3.OperationalError('attempt to write a readonly database')
            return real(uri)
        with unittest.mock.patch.object(fa, '_schema_row', side_effect=schema_row):
            fa.open_db(path, create=False, readonly=True).close()
        self.assertEqual(len(calls), 2)
        self.assertFalse(os.path.exists(path + '-journal'))
        # Twin: the same bare error with no journal is a refusal, and nothing
        # is rolled back.
        calls.clear()
        with unittest.mock.patch.object(fa, '_schema_row', side_effect=schema_row), \
                unittest.mock.patch.object(fa, '_roll_back_hot_journal') as rollback, \
                self.assertRaises(fa.Refusal) as refused:
            fa.open_db(path, create=False, readonly=True)
        self.assertEqual(refused.exception.reason, 'database-schema')
        rollback.assert_not_called()

    def test_the_hot_journal_error_code_is_sqlites(self):
        path = self.crash_with_hot_journal()
        uri = 'file:%s?mode=ro' % urllib.parse.quote(os.path.abspath(path))
        with self.assertRaises(sqlite3.OperationalError) as raised:
            fa._schema_row(uri)
        if hasattr(raised.exception, 'sqlite_errorcode'):
            self.assertEqual(raised.exception.sqlite_errorcode, fa.SQLITE_READONLY_ROLLBACK)
        self.assertTrue(fa._hot_journal_refused(raised.exception, path))
        # Twin: another code is not taken for a hot journal.
        other = sqlite3.OperationalError('busy')
        other.sqlite_errorcode = 5
        self.assertFalse(fa._hot_journal_refused(other, path))

    def test_a_restore_moves_the_old_journal_aside_with_its_database(self):
        # The copy to restore: another archive.
        copy = os.path.join(self.directory, 'backup.db')
        conn = fa.open_db(copy, create=True)
        fa.ingest(conn, 'restored', fixture_lines('live-battery-35'), source='file', fmt='jsonl', sha256='0' * 64,
                  size=0, now=NOW)
        conn.close()
        expected = [1, 1, 103]

        def counts(path):
            conn = fa.open_db(path, create=False, readonly=True)
            try:
                return [conn.execute('SELECT COUNT(*) FROM %s' % t).fetchone()[0]
                        for t in ('installations', 'ingests', 'events')]
            finally:
                conn.close()
        # The documented procedure moves every companion the tool knows.
        doc = (ROOT / 'docs/operations/flow-archive.md').read_text()
        loop = re.search(r'^for f in (archive\.db[^;]*); do$', doc, re.M)
        self.assertIsNotNone(loop, 'the restore procedure lost its move-aside loop')
        self.assertEqual(loop.group(1).split(), ['archive.db' + s for s in fa.ARCHIVE_SUFFIXES])
        # Following it: the old database and its hot journal move together.
        path = self.crash_with_hot_journal()
        aside = os.path.join(self.directory, 'replaced')
        os.mkdir(aside, 0o700)
        for suffix in fa.ARCHIVE_SUFFIXES:
            if os.path.exists(path + suffix):
                os.replace(path + suffix, os.path.join(aside, 'hot.db' + suffix))
        shutil.copyfile(copy, path)
        os.chmod(path, 0o600)
        self.assertEqual(counts(path), expected)
        # The old pair still recovers to its own committed state.
        self.assertEqual(counts(os.path.join(aside, 'hot.db')), [1, 1, 54])
        # Twin: replacing only the database leaves the old journal to be
        # rolled back into the copy, which then no longer is the copy.
        os.remove(path)
        path = self.crash_with_hot_journal()
        shutil.copyfile(copy, path)
        os.chmod(path, 0o600)
        try:
            outcome = counts(path)
        except (fa.Refusal, sqlite3.DatabaseError) as error:
            outcome = error
        self.assertNotEqual(outcome, expected)

    def test_a_wrong_schema_behind_a_hot_journal_is_still_refused(self):
        # Twin: recovery restores the committed state, and that state's schema
        # is checked as before.
        path = self.crash_with_hot_journal(schema='1')
        for readonly in (True, False):
            with self.subTest(readonly=readonly), self.assertRaises(fa.Refusal) as refused:
                fa.open_db(path, create=False, readonly=readonly)
            self.assertEqual(refused.exception.reason, 'database-schema')
        self.assertFalse(os.path.exists(path + '-journal'))


class _Console(http.server.BaseHTTPRequestHandler):
    """A scripted flow console: the server's pages decide every answer."""

    def do_GET(self):  # noqa: N802
        self.server.requests.append(self.path)
        status, headers, body = self.server.answer(self.path)
        self.send_response(status)
        for k, v in headers.items():
            self.send_header(k, v)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


class UrlTests(Archive):
    def serve(self, answer):
        server = http.server.ThreadingHTTPServer(('127.0.0.1', 0), _Console)
        server.answer, server.requests = answer, []
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(thread.join, 10)
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return server, 'http://127.0.0.1:%d' % server.server_address[1]

    def paged(self, events, page=40, more_forever=False):
        def answer(path):
            query = dict(urllib.parse.parse_qsl(urllib.parse.urlsplit(path).query))
            since = int(query.get('since', 0))
            chunk = events[since:since + page]
            nxt = since + len(chunk)
            doc = {'version': 'ai-sdlc.flow-snapshot/v2', 'cursor': len(events), 'next': nxt if not more_forever else 1,
                   'more': more_forever or nxt < len(events), 'status': {},
                   'events': [{'cursor': since + i + 1, 'event': e} for i, e in enumerate(chunk)]}
            return 200, {'Content-Type': 'application/json'}, json.dumps(doc).encode()
        return answer

    def events(self):
        return [json.loads(x) for x in fixture_lines('delivery-dora') if x and not x.startswith(b'#')]

    def test_pages_are_read_in_order_and_ingest_like_the_file(self):
        server, url = self.serve(self.paged(self.events()))
        lines, gap, sha, size = fa.fetch_snapshot(url + '/', 1 << 20, 30, 10)
        self.assertEqual(len(server.requests), 3)
        self.assertEqual(server.requests[0], '/api/snapshot?limit=5000')
        self.assertTrue(server.requests[1].endswith('since=40'))
        record = fa.ingest(self.conn, 'url', lines, source='url', fmt='snapshot', sha256=sha, size=size, now=NOW)
        self.ingest_fixture('delivery-dora', 'file')
        self.assertEqual(record['accepted'], 120)
        stored = lambda name: [r[0] for r in self.conn.execute(
            'SELECT canonical FROM events WHERE installation = ? ORDER BY id', (name,))]
        self.assertEqual(stored('url'), stored('file'))

    def test_proxies_from_the_environment_are_not_used(self):
        server, url = self.serve(self.paged(self.events()))
        with unittest.mock.patch.dict(os.environ, {'http_proxy': 'http://127.0.0.1:9', 'HTTP_PROXY': 'http://127.0.0.1:9',
                                                   'no_proxy': '', 'NO_PROXY': ''}):
            lines = fa.fetch_snapshot(url, 1 << 20, 30, 10)[0]
        self.assertEqual(len(lines), 120)

    def test_a_redirect_is_refused_and_not_followed(self):
        other, other_url = self.serve(self.paged(self.events()))
        for target in (other_url + '/api/snapshot', '/api/snapshot?limit=5000&since=0'):
            with self.subTest(target=target):
                server, url = self.serve(lambda path, t=target: (302, {'Location': t}, b''))
                with self.assertRaises(fa.Refusal) as refused:
                    fa.fetch_snapshot(url, 1 << 20, 30, 10)
                self.assertEqual(refused.exception.reason, 'url-redirect')
                self.assertEqual(len(server.requests), 1)
        self.assertEqual(other.requests, [])

    def test_the_size_bound(self):
        server, url = self.serve(self.paged(self.events(), page=200))
        body = len(server.answer('/api/snapshot?limit=5000')[2])
        with self.assertRaises(fa.Refusal) as refused:
            fa.fetch_snapshot(url, body - 1, 30, 10)
        self.assertEqual(refused.exception.reason, 'input-too-large')
        self.assertEqual(len(fa.fetch_snapshot(url, body, 30, 10)[0]), 120)

    def test_the_overall_deadline_without_sleeping(self):
        server, url = self.serve(self.paged(self.events(), page=10))
        ticks = iter(range(10 ** 6))
        clock = lambda: float(next(ticks))
        with self.assertRaises(fa.Refusal) as refused:
            fa.fetch_snapshot(url, 1 << 20, 6, 100, clock=clock)
        self.assertEqual(refused.exception.reason, 'url-timeout')
        ticks = iter(range(10 ** 6))
        self.assertEqual(len(fa.fetch_snapshot(url, 1 << 20, 10 ** 5, 100, clock=clock)[0]), 120)

    def test_page_bounds_and_progress(self):
        server, url = self.serve(self.paged(self.events(), page=60))
        with self.assertRaises(fa.Refusal) as refused:
            fa.fetch_snapshot(url, 1 << 20, 30, 1)
        self.assertEqual(refused.exception.reason, 'url-too-many-pages')
        self.assertEqual(len(fa.fetch_snapshot(url, 1 << 20, 30, 2)[0]), 120)
        server, url = self.serve(self.paged(self.events(), page=60, more_forever=True))
        with self.assertRaises(fa.Refusal) as refused:
            fa.fetch_snapshot(url, 1 << 20, 30, 10)
        self.assertEqual(refused.exception.reason, 'snapshot-no-progress')

    def test_error_answers(self):
        for answer, reason in (((503, {}, b'busy'), 'url-status'), ((200, {}, b'not json'), 'snapshot-malformed'),
                               ((200, {}, b'{"version":"other","events":[]}'), 'snapshot-malformed')):
            with self.subTest(reason=reason):
                server, url = self.serve(lambda path, a=answer: a)
                with self.assertRaises(fa.Refusal) as refused:
                    fa.fetch_snapshot(url, 1 << 20, 30, 10)
                self.assertEqual(refused.exception.reason, reason)
        with socket.socket() as s:
            s.bind(('127.0.0.1', 0))
            closed = 'http://127.0.0.1:%d' % s.getsockname()[1]
        with self.assertRaises(fa.Refusal) as refused:
            fa.fetch_snapshot(closed, 1 << 20, 30, 10)
        self.assertEqual(refused.exception.reason, 'url-unreachable')

    def test_a_snapshot_version_that_is_not_a_string(self):
        server, url = self.serve(lambda path: (200, {}, b'{"version":[],"events":[]}'))
        with self.assertRaises(fa.Refusal) as refused:
            fa.fetch_snapshot(url, 1 << 20, 30, 10)
        self.assertEqual(refused.exception.reason, 'snapshot-malformed')

    def slow_socket(self, script):
        """A raw TCP console that plays script(connection) on each connection, in a thread."""
        listener = socket.socket()
        listener.bind(('127.0.0.1', 0))
        listener.listen(4)
        listener.settimeout(0.1)
        stop = threading.Event()

        def run():
            while not stop.is_set():
                try:
                    connection, _ = listener.accept()
                except socket.timeout:
                    continue
                except OSError:
                    return
                connection.settimeout(None)
                with connection:
                    with contextlib.suppress(OSError):
                        script(connection, stop)

        thread = threading.Thread(target=run, daemon=True)
        thread.start()
        self.addCleanup(thread.join, 10)
        self.addCleanup(listener.close)
        self.addCleanup(stop.set)
        return 'http://127.0.0.1:%d' % listener.getsockname()[1]

    def test_the_deadline_holds_on_a_real_socket(self):
        def trickle_headers(connection, stop):
            connection.recv(65536)
            connection.sendall(b'HTTP/1.1 200 OK\r\nX-Slow: ')
            while not stop.wait(0.05):
                connection.sendall(b'a')

        def headers_then_silence(connection, stop):
            connection.recv(65536)
            stop.wait(0.9)
            connection.sendall(b'HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n{')
            stop.wait(30)

        def silent(connection, stop):
            stop.wait(30)

        def trickle_tls_record(connection, stop):
            connection.recv(65536)
            # A handshake record announced at full length, sent a byte at a
            # time: no single receive waits long enough to time out.
            connection.sendall(b'\x16\x03\x03\x40\x00')
            while not stop.wait(0.05):
                connection.sendall(b'\x00')

        real_getaddrinfo = socket.getaddrinfo

        def slow_getaddrinfo(*args, **kwargs):
            time.sleep(3)
            return real_getaddrinfo(*args, **kwargs)

        directory = tempfile.mkdtemp(prefix='flow-archive-tls-')
        self.addCleanup(shutil.rmtree, directory, True)
        # A throwaway certificate for localhost, generated for this test only.
        subprocess.run(['openssl', 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-keyout',
                        os.path.join(directory, 'key.pem'), '-out', os.path.join(directory, 'cert.pem'), '-days', '1',
                        '-subj', '/CN=localhost', '-addext', 'subjectAltName=DNS:localhost'],
                       check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=60)
        server_tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        server_tls.load_cert_chain(os.path.join(directory, 'cert.pem'), os.path.join(directory, 'key.pem'))
        client_tls = ssl.create_default_context(cafile=os.path.join(directory, 'cert.pem'))

        def tls_trickle_headers(connection, stop):
            with server_tls.wrap_socket(connection, server_side=True) as tls:
                trickle_headers(tls, stop)

        real_connect = socket.socket.connect

        def slow_connect(sock, address):
            # Only the address that answers is slow (localhost also tries ::1).
            if address[0] == '127.0.0.1':
                time.sleep(0.6)
            return real_connect(sock, address)

        def many_addresses(host, port, *args, **kwargs):
            return real_getaddrinfo('127.0.0.1', port, socket.AF_INET, socket.SOCK_STREAM)[:1] * 1000

        def blackhole_connect(sock, address):
            time.sleep(sock.gettimeout())
            raise TimeoutError('timed out')

        cases = (('trickled headers', trickle_headers, 'http', None),
                 ('many addresses that never answer', silent, 'http',
                  [('socket.getaddrinfo', many_addresses), ('socket.socket.connect', blackhole_connect)]),
                 ('trickled headers over TLS', tls_trickle_headers, 'https', None),
                 ('a slow connect, then a TLS handshake that trickles', trickle_tls_record, 'https',
                  ('socket.socket.connect', slow_connect)),
                 ('silence after headers', headers_then_silence, 'http', None),
                 ('a TLS handshake that trickles', trickle_tls_record, 'https', None),
                 ('a slow name resolution', silent, 'http', ('socket.getaddrinfo', slow_getaddrinfo)))
        for name, script, scheme, patch in cases:
            patches = patch if isinstance(patch, list) else [patch or ('socket.getaddrinfo', real_getaddrinfo)]
            with self.subTest(name), contextlib.ExitStack() as stack:
                for target, replacement in patches:
                    stack.enter_context(unittest.mock.patch(target, replacement))
                stack.enter_context(unittest.mock.patch('ssl._create_default_https_context',
                                                        lambda *a, **k: client_tls))
                url = self.slow_socket(script).replace('http://127.0.0.1', scheme + '://localhost')
                outcome = []

                def fetch():
                    try:
                        fa.fetch_snapshot(url, 1 << 20, 1.0, 10)
                    except fa.Refusal as refused:
                        outcome.append(refused.reason)

                started = time.monotonic()
                worker = threading.Thread(target=fetch, daemon=True)
                worker.start()
                worker.join(5)
                # Each receive alone would wait up to the timeout again, and
                # trickled headers would never end.
                self.assertFalse(worker.is_alive(), 'the fetch outlasted its deadline')
                self.assertEqual(outcome, ['url-timeout'])
                self.assertLess(time.monotonic() - started, 1.5)
        # Twin: a prompt answer on a real socket is read whole.
        doc = json.dumps({'version': 'ai-sdlc.flow-snapshot/v2', 'cursor': 0, 'next': 0, 'more': False,
                          'status': {}, 'events': []}).encode()

        def prompt(connection, stop):
            connection.recv(65536)
            connection.sendall(b'HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s'
                               % (len(doc), doc))

        self.assertEqual(fa.fetch_snapshot(self.slow_socket(prompt), 1 << 20, 1.0, 10)[0], [])

    def test_the_deadline_holds_while_bytes_trickle_in(self):
        body = json.dumps({'version': 'ai-sdlc.flow-snapshot/v2', 'cursor': 0, 'next': 0, 'more': False,
                           'events': []}).encode()

        class Trickle:
            """A response that hands out one byte per receive; read() would wait for all of them."""
            status = 200

            def __init__(self):
                self.data = io.BytesIO(body)

            def geturl(self):
                return 'http://127.0.0.1:1/api/snapshot?limit=5000'

            def read(self, n=-1):
                return self.data.read(n)

            def read1(self, n=-1):
                return self.data.read(1)

            def __enter__(self):
                return self

            def __exit__(self, *exc):
                return False

        class Opener:
            def open(self, request, timeout):
                return Trickle()

        ticks = iter(range(10 ** 6))
        with self.assertRaises(fa.Refusal) as refused:
            fa.fetch_snapshot('http://127.0.0.1:1', 1 << 20, 20, 10, opener=Opener(), clock=lambda: float(next(ticks)))
        self.assertEqual(refused.exception.reason, 'url-timeout')
        ticks = iter(range(10 ** 6))
        self.assertEqual(fa.fetch_snapshot('http://127.0.0.1:1', 1 << 20, 10 ** 4, 10, opener=Opener(),
                                           clock=lambda: float(next(ticks)))[0], [])

    def test_addresses(self):
        for url, reason in (('ftp://127.0.0.1/', 'url-scheme'), ('file:///etc/passwd', 'url-scheme'),
                            ('http://user:pw@127.0.0.1:8091', 'url-invalid'), ('http://127.0.0.1:8091/?x=1', 'url-invalid'),
                            ('http://127.0.0.1:8091/#f', 'url-invalid'), ('http://:8091', 'url-invalid'),
                            ('http://127.0.0.1:99999', 'url-invalid')):
            with self.subTest(url=url), self.assertRaises(fa.Refusal) as refused:
                fa.check_url(url)
            self.assertEqual(refused.exception.reason, reason)
        self.assertEqual(fa.check_url('http://127.0.0.1:8091/'), 'http://127.0.0.1:8091')
        self.assertEqual(fa.check_url('https://localhost:8443/console'), 'https://localhost:8443/console')


def free_port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


@contextlib.contextmanager
def running_console(binary, fixture):
    """The real flow console serving a fixture on loopback, stopped by its own process handle."""
    port = free_port()
    process = subprocess.Popen([binary, '-fixture', str(fixture), '-listen', '127.0.0.1:%d' % port],
                               stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                               env={k: v for k, v in os.environ.items() if k != 'DATABASE_URL'
                                    and not k.startswith('AI_SDLC_FLOW_CONSOLE_')})
    try:
        url = 'http://127.0.0.1:%d' % port
        deadline = time.monotonic() + 30
        while True:
            try:
                with urllib.request.urlopen(url + '/readyz', timeout=2) as response:
                    if response.status == 200:
                        break
            except OSError:
                if time.monotonic() > deadline or process.poll() is not None:
                    raise AssertionError('flow console did not become ready')
                time.sleep(0.05)
        yield url
    finally:
        process.terminate()
        try:
            process.wait(10)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(10)


# Flow fields that do not depend on the read time.
STABLE = ('lane', 'repository', 'issue', 'outcome', 'category', 'station', 'cause', 'trigger', 'attempts', 'repaired',
          'repairOrigins', 'interruptions', 'path', 'decided', 'first', 'last', 'leadTimeMs', 'noChange',
          'reviewFindings')


class CanonicalOutcomeTests(Archive):
    def materialize(self, **kw):
        return fa.materialize(self.conn, flow_console=flow_console(), **kw)

    def flows(self, installation):
        return {r[0]: json.loads(r[1]) for r in self.conn.execute(
            'SELECT lane, flow FROM flows WHERE installation = ?', (installation,))}

    def test_archived_outcomes_match_the_served_api_factory(self):
        binary = flow_console()
        for name in FIXTURE_COUNTS:
            self.ingest_fixture(name)
        self.materialize()
        for name in FIXTURE_COUNTS:
            with self.subTest(fixture=name), running_console(binary, FIXTURES / (name + '.jsonl')) as url:
                with urllib.request.urlopen(url + '/api/factory', timeout=30) as response:
                    served = json.load(response)
                archived = self.flows(name)
                self.assertEqual(sorted(archived), sorted(f['lane'] for f in served['flows']))
                self.assertGreater(len(archived), 0)
                for flow in served['flows']:
                    mine = archived[flow['lane']]
                    self.assertEqual({k: mine.get(k) for k in STABLE}, {k: flow.get(k) for k in STABLE}, flow['lane'])
                rows = self.conn.execute('SELECT lane, outcome, category, station, cause, decided_id, attempts, repaired '
                                         'FROM flows WHERE installation = ?', (name,)).fetchall()
                for lane, outcome, category, station, cause, decided, attempts, repaired in rows:
                    flow = next(f for f in served['flows'] if f['lane'] == lane)
                    self.assertEqual((outcome, category, station, cause, decided, attempts, bool(repaired)),
                                     (flow['outcome'], flow['category'], flow['station'], flow.get('cause'),
                                      flow['decided']['id'], flow['attempts'], bool(flow.get('repaired'))))
                y = served['yield']
                report = fa._yield([dict(first_pass=r[0], outcome=r[1]) for r in self.conn.execute(
                    'SELECT first_pass, outcome FROM flows WHERE installation = ?', (name,))])
                self.assertEqual((report['flows'], report['delivered'], report['failed'], report['inProgress'],
                                  report['firstPass']),
                                 (y['flows'], y['delivered'], y['failed'], y['inProgress'], y['firstPass']))
                self.assertEqual(report['successRate'], None if y['successRate'] is None else round(y['successRate'], 4))

    def test_lane_chunks_classify_like_one_replay(self):
        self.ingest_fixture('evaluation-batteries-29-30', 'a')
        self.materialize()
        whole = self.flows('a')
        with unittest.mock.patch.object(fa, 'MAX_REPLAY_LANES', 4):
            summary = self.materialize()
        self.assertEqual(summary[0]['replays'], 7)
        self.assertEqual(self.flows('a'), whole)
        with unittest.mock.patch.object(fa, 'MAX_REPLAY_EVENTS', 100):
            with self.assertRaises(fa.Refusal) as refused:
                self.materialize()
        self.assertEqual(refused.exception.reason, 'lane-too-large')
        self.assertEqual(self.flows('a'), whole)

    def test_a_repaired_delivery_is_no_first_pass(self):
        # #2 of the live snapshot was repaired after an external review; here
        # its repair child is also merged, so it is delivered after a repair.
        lane = [x for x in fixture_lines('factory-live-2026-12-01') if b'"issue":2,' in x]
        child = json.loads(lane[-1])
        merge = {'version': fa.V3, 'id': 'f' * 24, 'time': '2026-12-01T09:30:00Z', 'component': 'release-manager',
                 'repository': child['repository'], 'issue': 2, 'workItem': child['workItem'], 'attempt': 2,
                 'stage': 'merge', 'step': 'verdict', 'kind': 'completed', 'work': 'automated'}
        fixture = os.path.join(self.directory, 'repaired.jsonl')
        Path(fixture).write_bytes(b'\n'.join(lane + [line(merge)]) + b'\n')
        with running_console(flow_console(), fixture) as url:
            with urllib.request.urlopen(url + '/api/factory', timeout=30) as response:
                served = json.load(response)
        self.assertEqual((served['yield']['delivered'], served['yield']['firstPass'], served['flows'][0]['repaired']),
                         (1, 0, True))
        self.ingest('a', lane + [line(merge)])
        self.materialize()
        self.assertEqual(self.conn.execute('SELECT outcome, repaired, first_pass FROM flows').fetchall(),
                         [('delivered', 1, 0)])
        report = fa.build_report(self.conn)
        self.assertEqual((report['overall']['successRate'], report['overall']['firstPassRate']), (1.0, 0.0))
        # Twin: the same flow without its repair evidence is a first pass.
        self.ingest('b', fixture_lines('live-battery-35'))
        self.materialize()
        self.assertEqual(self.count("SELECT MIN(first_pass) FROM flows WHERE installation = 'b'"), 1)

    def test_every_chunk_is_read_at_the_installation_s_newest_event(self):
        binary = flow_console()
        self.ingest_fixture('evaluation-batteries-29-30', 'a')
        log = os.path.join(self.directory, 'argv.log')
        path = os.path.join(self.directory, 'logging-console')
        with open(path, 'w') as out:
            out.write('#!%s\nimport os, sys\nwith open(%r, "a") as log:\n    log.write(" ".join(sys.argv[1:]) + "\\n")\n'
                      'os.execv(%r, [%r] + sys.argv[1:])\n' % (sys.executable, log, binary, binary))
        os.chmod(path, 0o700)
        with unittest.mock.patch.object(fa, 'MAX_REPLAY_LANES', 4):
            fa.materialize(self.conn, flow_console=path)
        newest = self.conn.execute('SELECT time FROM events ORDER BY time_ns DESC LIMIT 1').fetchone()[0]
        calls = Path(log).read_text().splitlines()
        self.assertEqual(len(calls), 7)
        for call in calls:
            self.assertTrue(call.endswith('-fixture-documents -fixture-now ' + newest), call)
        self.assertEqual(self.conn.execute('SELECT read_at, replays FROM materializations').fetchone(), (newest, 7))

    def test_recorded_console_options_classify_the_replay(self):
        binary = flow_console()
        fixture = FIXTURES / 'delivery-outer-loop.jsonl'

        def direct(*flags):
            out = subprocess.run([binary, '-fixture', str(fixture), '-fixture-documents'] + list(flags),
                                 capture_output=True, check=True, stdin=subprocess.DEVNULL)
            return {f['lane']: f for f in json.loads(out.stdout)['factory']['flows']}

        def archived(name):
            return {lane: json.loads(flow) for lane, flow in self.conn.execute(
                'SELECT lane, flow FROM flows WHERE installation = ?', (name,))}

        self.ingest_fixture('delivery-outer-loop', 'plain')
        self.ingest_fixture('delivery-outer-loop', 'outer', stale_wait='2m', outer_loop=True)
        self.materialize()
        with_options = direct('-outer-loop=true', '-stale-wait', '2m')
        # The options matter for this fixture, and each installation got its own.
        self.assertNotEqual(direct(), with_options)
        self.assertEqual(archived('outer'), with_options)
        self.assertEqual(archived('plain'), direct())
        report = fa.build_report(self.conn)
        options = {i['installation']: i['consoleOptions'] for i in report['installations']}
        self.assertEqual(options, {'outer': {'staleWait': '2m', 'outerLoop': True},
                                   'plain': {'staleWait': None, 'outerLoop': None}})
        self.assertIn('| outer |', fa.render_markdown(report))
        self.assertIn('default (not recorded)', fa.render_markdown(report))
        # Recording options later makes the installation stale until it is materialized again.
        self.ingest('plain', [], outer_loop=True)
        self.assertEqual(fa._stale(self.conn), ['plain'])
        self.materialize()
        self.assertEqual(archived('plain'), direct('-outer-loop=true'))
        # Once recorded, options do not change, and the refusal writes nothing.
        ingests = self.count('SELECT COUNT(*) FROM ingests')
        for kw in ({'outer_loop': False}, {'stale_wait': '5m'}):
            with self.subTest(**kw), self.assertRaises(fa.Refusal) as refused:
                self.ingest('outer', fixture_lines('delivery-outer-loop'), **kw)
            self.assertEqual(refused.exception.reason, 'installation-options')
        self.assertEqual(self.count('SELECT COUNT(*) FROM ingests'), ingests)
        # Twin: the same options again are accepted.
        self.assertEqual(self.ingest('outer', [], stale_wait='2m', outer_loop=True)['refused'], 0)
        for bad in ('10', '1d', 'm', '-1m', '10m ', '1.5h'):
            with self.subTest(stale_wait=bad), self.assertRaises(fa.Refusal) as refused:
                self.ingest('other', [], stale_wait=bad)
            self.assertEqual(refused.exception.reason, 'stale-wait-invalid')
        for good in ('90s', '1h30m', '10m'):
            self.assertEqual(self.ingest('ok-' + good.replace('h', '-h'), [], stale_wait=good)['refused'], 0)

    def test_the_stale_wait_bound_is_the_consoles(self):
        # Issue #1776 audit M1: a value the console refuses is never recorded
        # (it would make every materialize fail for good). The real binary
        # decides each boundary value.
        binary = flow_console()
        fixture = FIXTURES / 'delivery-outer-loop.jsonl'
        seen = set()
        for i, value in enumerate(('0s', '1s', '59s', '0m59s', '0h0m59s', '60s', '1m', '0h1m', '1m0s', '0h0m60s',
                                   '10m', '9999h', '9999h9999m999999s')):
            run = subprocess.run([binary, '-fixture', str(fixture), '-fixture-documents', '-stale-wait', value],
                                 capture_output=True, stdin=subprocess.DEVNULL)
            console = run.returncode == 0
            if not console:
                self.assertIn(b'flow console limits out of range', run.stderr)
            seen.add(console)
            with self.subTest(value=value, console=console):
                if console:
                    self.assertEqual(self.ingest('ok-%d' % i, [], stale_wait=value)['refused'], 0)
                else:
                    with self.assertRaises(fa.Refusal) as refused:
                        self.ingest('bad-%d' % i, [], stale_wait=value)
                    self.assertEqual(refused.exception.reason, 'stale-wait-invalid')
        self.assertEqual(seen, {True, False})
        self.assertEqual(self.count("SELECT COUNT(*) FROM installations WHERE name LIKE 'bad-%'"), 0)

    def test_replace_options_corrects_a_recorded_option(self):
        binary = flow_console()
        fixture = FIXTURES / 'delivery-outer-loop.jsonl'

        def direct(*flags):
            out = subprocess.run([binary, '-fixture', str(fixture), '-fixture-documents'] + list(flags),
                                 capture_output=True, check=True, stdin=subprocess.DEVNULL)
            return {f['lane']: f for f in json.loads(out.stdout)['factory']['flows']}

        self.ingest_fixture('delivery-outer-loop', 'a', stale_wait='2m', outer_loop=False)
        self.materialize()
        self.assertEqual(self.flows('a'), direct('-stale-wait', '2m', '-outer-loop=false'))
        # Without the flag another value is refused, and nothing changes.
        with self.assertRaises(fa.Refusal) as refused:
            self.ingest('a', [], outer_loop=True)
        self.assertEqual(refused.exception.reason, 'installation-options')
        self.assertEqual(fa._stale(self.conn), [])
        # The flag needs an option to replace.
        with self.assertRaises(fa.Refusal) as refused:
            self.ingest('a', [], replace_options=True)
        self.assertEqual(refused.exception.reason, 'replace-options-empty')
        # A replacement the console would refuse is refused before any write.
        with self.assertRaises(fa.Refusal) as refused:
            self.ingest('a', [], stale_wait='30s', replace_options=True)
        self.assertEqual(refused.exception.reason, 'stale-wait-invalid')
        self.assertEqual(fa.console_options(self.conn, 'a'), {'staleWait': '2m', 'outerLoop': False})
        # Replaced: the record names the old value, the other option is kept,
        # and the installation is stale until materialized with the new one.
        record = self.ingest('a', [], outer_loop=True, replace_options=True)
        self.assertEqual(record['optionsReplaced'], {'outerLoop': False})
        self.assertEqual(fa.console_options(self.conn, 'a'), {'staleWait': '2m', 'outerLoop': True})
        self.assertEqual(fa._stale(self.conn), ['a'])
        with self.assertRaises(fa.Refusal) as refused:
            fa.build_report(self.conn)
        self.assertEqual(refused.exception.reason, 'report-stale')
        self.materialize()
        self.assertEqual(fa._stale(self.conn), [])
        self.assertEqual(self.flows('a'), direct('-stale-wait', '2m', '-outer-loop=true'))
        # Twin: the same values with the flag replace nothing.
        self.assertNotIn('optionsReplaced', self.ingest('a', [], stale_wait='2m', replace_options=True))
        self.assertEqual(fa._stale(self.conn), [])

    def test_a_collect_without_options_keeps_the_recorded_ones(self):
        self.ingest_fixture('delivery-outer-loop', 'a', stale_wait='2m', outer_loop=True)
        self.materialize()
        record = self.ingest_fixture('delivery-outer-loop', 'a')
        self.assertEqual(record['duplicates'], record['lines'] - record['skipped'])
        self.assertNotIn('optionsReplaced', record)
        self.assertEqual(fa.console_options(self.conn, 'a'), {'staleWait': '2m', 'outerLoop': True})
        self.assertEqual(fa._stale(self.conn), [])

    def test_model_calls_come_from_api_work(self):
        self.ingest_fixture('evaluation-batteries-29-30', 'a')
        self.materialize()
        with tempfile.NamedTemporaryFile('w', suffix='.jsonl', dir=self.directory, delete=False) as out:
            out.write(fa.export(self.conn, 'a'))
        result = subprocess.run([flow_console(), '-fixture', out.name, '-fixture-documents'], capture_output=True,
                                check=True, stdin=subprocess.DEVNULL)
        lanes = json.loads(result.stdout)['work']['lanes']
        rows = self.conn.execute('SELECT lane, model_calls FROM flows WHERE installation = ?', ('a',)).fetchall()
        self.assertGreater(sum(r[1] or 0 for r in rows), 0)
        for lane, calls in rows:
            self.assertEqual(calls, lanes.get(lane, {}).get('modelCalls'))

    def fake_console(self, documents):
        path = os.path.join(self.directory, 'fake-console')
        with open(path, 'w') as out:
            out.write('#!%s\nimport sys\nsys.stdout.write(%r)\n' % (sys.executable, json.dumps(documents)))
        os.chmod(path, 0o700)
        return path

    def test_a_collection_during_the_replay_refuses_the_materialization(self):
        binary = flow_console()
        self.ingest_fixture('reopened-issue', 'a')
        # A replay command that runs the real console, but first collects one
        # more event into the archive, as a concurrent timer would.
        path = os.path.join(self.directory, 'racing-console')
        with open(path, 'w') as out:
            out.write('#!%s\nimport datetime as dt, os, sys\nsys.path.insert(0, %r)\nimport flow_archive as fa\n'
                      'conn = fa.open_db(%r, create=False)\n'
                      'fa.ingest(conn, "a", [%r], source="file", fmt="jsonl", sha256="0" * 64, size=0,\n'
                      '          now=dt.datetime(2026, 12, 25, tzinfo=dt.timezone.utc))\nconn.close()\n'
                      'os.execv(%r, [%r] + sys.argv[1:])\n'
                      % (sys.executable, str(ROOT / 'tools'), self.path, line(BASE), binary, binary))
        os.chmod(path, 0o700)
        with self.assertRaises(fa.Refusal) as refused:
            fa.materialize(self.conn, flow_console=path)
        self.assertEqual(refused.exception.reason, 'materialize-raced')
        self.assertEqual(self.count('SELECT COUNT(*) FROM flows'), 0)
        # Twin: run again without a concurrent collection, it is stored.
        self.assertEqual(self.materialize()[0]['events'], 55)
        self.assertEqual(self.count('SELECT COUNT(*) FROM flows'), 2)

    def test_the_replay_uses_the_options_its_state_certifies(self):
        # Options replaced to outer-loop=true right after the state is read,
        # and back to false once the replay started: the final state check
        # passes, so the replay must have used the state's own options.
        binary = flow_console()
        self.ingest_fixture('delivery-outer-loop', 'a', outer_loop=False)
        real_state, real_replay = fa._state, fa.replay
        calls, seen = [], []

        def state(conn, name):
            value = real_state(conn, name)
            calls.append(value)
            if len(calls) == 1:
                self.ingest('a', [], outer_loop=True, replace_options=True)
            return value

        def replay(window, read_at, flow_console, timeout, options=None):
            seen.append(options)
            if len(seen) == 1:
                self.ingest('a', [], outer_loop=False, replace_options=True)
            return real_replay(window, read_at, flow_console, timeout, options=options)
        with unittest.mock.patch.object(fa, '_state', side_effect=state), \
                unittest.mock.patch.object(fa, 'replay', side_effect=replay):
            fa.materialize(self.conn, flow_console=binary)
        self.assertEqual(seen, [{'staleWait': None, 'outerLoop': False}])
        self.assertEqual(calls[0], calls[-1])
        self.assertEqual(fa._stale(self.conn), [])
        out = subprocess.run([binary, '-fixture', str(FIXTURES / 'delivery-outer-loop.jsonl'), '-fixture-documents',
                              '-outer-loop=false'], capture_output=True, check=True, stdin=subprocess.DEVNULL)
        self.assertEqual(self.flows('a'), {f['lane']: f for f in json.loads(out.stdout)['factory']['flows']})

    def test_an_excluded_installation_contributes_no_release(self):
        self.ingest_fixture('reopened-issue', 'a', release='r1')
        self.ingest_fixture('live-battery-35', 'b', release='r2')
        # c has no release: its flows would make the unreleased bucket.
        self.ingest_fixture('delivery-dora', 'c')
        self.materialize()
        self.ingest('b', [self.mutate(id='f' * 24)], release='r2')
        self.ingest('c', [self.mutate(id='e' * 24)])
        report = fa.build_report(self.conn, exclude_stale=True)
        self.assertEqual(report['archive']['excluded'], ['b', 'c'])
        self.assertEqual([r['release'] for r in report['releases']], ['r1'])
        # Their flows are left out everywhere: the same figures as an archive of a alone.
        alone = fa.open_db(os.path.join(self.directory, 'alone.db'), create=True)
        self.addCleanup(alone.close)
        fa.ingest(alone, 'a', fixture_lines('reopened-issue'), source='file', fmt='jsonl', sha256='0' * 64, size=0,
                  now=NOW, release='r1')
        fa.materialize(alone, flow_console=flow_console())
        expected = fa.build_report(alone)
        self.assertEqual(report['overall'], expected['overall'])
        self.assertEqual(report['leadTimes'], expected['leadTimes'])
        self.assertEqual(report['deliveryLeadTime'], expected['deliveryLeadTime'])
        self.assertEqual(report['releases'], expected['releases'])
        # Twin: once b and c are materialized again, their releases are back.
        fa.materialize(self.conn, flow_console=flow_console())
        again = fa.build_report(self.conn)
        self.assertEqual([r['release'] for r in again['releases']], ['r1', 'r2', fa.UNRECORDED])
        self.assertGreater(again['overall']['flows'], expected['overall']['flows'])

    def test_a_release_that_decided_no_flow_is_not_listed(self):
        self.ingest_fixture('reopened-issue', 'a', release='r1')
        self.ingest_fixture('live-battery-35', 'b', release='r2')
        self.materialize()
        # Only already-archived events under a new release: nothing changes,
        # the installation stays materialized, and r3 decided no flow.
        record = self.ingest_fixture('live-battery-35', 'b', release='r3')
        self.assertEqual(record['accepted'], 0)
        report = fa.build_report(self.conn)
        self.assertEqual([r['release'] for r in report['releases']], ['r1', 'r2'])
        self.assertEqual([d['release'] for d in report['releaseDeltas']], ['r1', 'r2'])
        # Twin: a new event collected under r3 is listed once materialized.
        self.ingest('b', [self.mutate(id='f' * 24, issue=987, workItem='11234567-89ab-cdef-0123-456789abcdef')], release='r3')
        self.materialize()
        self.assertEqual([r['release'] for r in fa.build_report(self.conn)['releases']], ['r1', 'r2', 'r3'])

    def regressions(self, report):
        return [c['title'] for c in report['candidates'] if c['kind'] == 'release-regression']

    def test_the_unreleased_group_is_never_the_release_compared(self):
        # The thread's case: delivered without a release, delivered under r1,
        # failed under r2, collected in that order.
        self.ingest_fixture('delivery-dora', 'u')
        self.ingest_fixture('live-battery-35', 'p', release='r1')
        self.ingest_fixture('refused-then-withdrawn', 'q', release='r2')
        self.materialize()
        report = fa.build_report(self.conn)
        # (unrecorded) stays in the totals, listed last, with no change.
        self.assertEqual([r['release'] for r in report['releases']], ['r1', 'r2', fa.UNRECORDED])
        unrecorded = report['releaseDeltas'][-1]
        self.assertEqual(unrecorded['release'], fa.UNRECORDED)
        self.assertTrue(all('delta' not in e for e in unrecorded['classes'].values()))
        self.assertEqual(report['releaseDeltas'][1]['classes']['verification-refused']['delta'], 1.0)
        # r2 is compared with r1, not (unrecorded) with r2.
        self.assertEqual(self.regressions(report), ['Check whether release r2 regressed verification-refused'])
        # Twin: without the unreleased flows the same regression is found.
        twin = fa.open_db(os.path.join(self.directory, 'twin.db'), create=True)
        self.addCleanup(twin.close)
        for installation, name, release in (('p', 'live-battery-35', 'r1'), ('q', 'refused-then-withdrawn', 'r2')):
            fa.ingest(twin, installation, fixture_lines(name), source='file', fmt='jsonl', sha256='0' * 64, size=0,
                      now=NOW, release=release)
        fa.materialize(twin, flow_console=flow_console())
        self.assertEqual(self.regressions(fa.build_report(twin)), self.regressions(report))

    def test_releases_are_ordered_by_their_first_decisive_collection(self):
        # Deployed R0, then R2 whose first collection brings nothing decisive,
        # rolled back to R1, then R2 redeployed: R2 is the latest.
        self.ingest_fixture('reopened-issue', 'a', release='R0')
        self.assertEqual(self.ingest_fixture('reopened-issue', 'a', release='R2')['accepted'], 0)
        self.ingest_fixture('live-battery-35', 'b', release='R1')
        self.ingest_fixture('refused-then-withdrawn', 'c', release='R2')
        self.materialize()
        report = fa.build_report(self.conn)
        self.assertEqual([r['release'] for r in report['releases']], ['R0', 'R1', 'R2'])
        self.assertEqual(self.regressions(report), ['Check whether release R2 regressed verification-refused'])

    def test_a_release_is_placed_by_its_earliest_decisive_collection(self):
        # r1 decides flows before and after r2: its first one places it.
        self.ingest_fixture('live-battery-35', 'b', release='r1')
        self.ingest_fixture('refused-then-withdrawn', 'c', release='r2')
        self.ingest_fixture('delivery-dora', 'd', release='r1')
        self.materialize()
        self.assertEqual([r['release'] for r in fa.build_report(self.conn)['releases']], ['r1', 'r2'])

    def test_replay_output_and_time_are_bounded_while_it_runs(self):
        # Each writer passes the bound and then stays alive: only a watch
        # while it runs refuses it before the deadline.
        for stream in ('stdout', 'stderr'):
            writer = self.script(stream, 'for _ in range(64):\n    sys.%s.write("x" * 65536)\n'
                                         'sys.%s.flush()\ntime.sleep(60)' % (stream, stream))
            started = time.monotonic()
            with self.assertRaises(fa.Refusal) as refused:
                fa.replay([line(BASE).decode()], None, flow_console=writer, timeout=20, max_output=1 << 20)
            self.assertEqual(refused.exception.reason, 'replay-output-too-large', stream)
            self.assertLess(time.monotonic() - started, 15)
        # A writer that floods and exits at once is refused from the pipe too.
        flood = self.script('flood', 'sys.stdout.write("x" * (8 << 20))')
        with self.assertRaises(fa.Refusal) as refused:
            fa.replay([line(BASE).decode()], None, flow_console=flood, timeout=20, max_output=1 << 20)
        self.assertEqual(refused.exception.reason, 'replay-output-too-large')
        # A child left behind holding the outputs (as `go run` leaves the
        # console) is stopped with its group at the deadline.
        pidfile = os.path.join(self.directory, 'child.pid')
        orphan = self.script('orphan', 'import subprocess\np = subprocess.Popen([sys.executable, "-c", '
                                       '"import time; time.sleep(60)"])\nopen(%r, "w").write(str(p.pid))' % pidfile)
        with self.assertRaises(fa.Refusal) as refused:
            fa.replay([line(BASE).decode()], None, flow_console=orphan, timeout=1)
        self.assertEqual(refused.exception.reason, 'replay-timeout')
        with open(pidfile) as f:
            child = int(f.read())
        self.assertTrue(gone(child), 'the replay left its child running')
        stuck = self.script('stuck', 'time.sleep(60)')
        with self.assertRaises(fa.Refusal) as refused:
            fa.replay([line(BASE).decode()], None, flow_console=stuck, timeout=0.5)
        self.assertEqual(refused.exception.reason, 'replay-timeout')
        failing = self.script('failing', 'sys.stderr.write("boom\\n")\nsys.exit(3)')
        with self.assertRaises(fa.Refusal) as refused:
            fa.replay([line(BASE).decode()], None, flow_console=failing)
        self.assertEqual(refused.exception.reason, 'replay-failed')
        # Twin: the real console's documents fit the default bound.
        documents, _ = fa.replay([line(BASE).decode()], None, flow_console=flow_console())
        self.assertEqual(documents['factory']['yield']['flows'], 1)

    def test_one_refused_installation_does_not_stop_the_others(self):
        self.ingest_fixture('evaluation-batteries-29-30', 'big')
        self.ingest_fixture('reopened-issue', 'small')
        with unittest.mock.patch.object(fa, 'MAX_REPLAY_EVENTS', 60):
            summary = fa.materialize(self.conn, flow_console=flow_console(), keep_going=True)
            self.assertEqual(summary[0], {'installation': 'big', 'refused': 'lane-too-large'})
            self.assertEqual((summary[1]['installation'], summary[1]['flows']), ('small', 1))
            with self.assertRaises(fa.Refusal):
                fa.materialize(self.conn, flow_console=flow_console())
        with self.assertRaises(fa.Refusal) as refused:
            fa.build_report(self.conn)
        self.assertEqual(refused.exception.reason, 'report-stale')
        report = fa.build_report(self.conn, exclude_stale=True)
        self.assertEqual(report['archive']['excluded'], ['big'])
        self.assertEqual([i['installation'] for i in report['installations']], ['small'])
        self.assertEqual(report['overall']['flows'], 1)
        self.assertIn('Left out, not materialized since their last collection: `big`.', fa.render_markdown(report))
        # Twin: once materialized, nothing is left out.
        fa.materialize(self.conn, flow_console=flow_console())
        self.assertEqual(fa.build_report(self.conn)['archive']['excluded'], [])

    def test_a_missing_release_is_not_a_release_named_like_it(self):
        self.ingest_fixture('reopened-issue', 'a', release='unrecorded')
        self.ingest_fixture('live-battery-35', 'b')
        self.materialize()
        report = fa.build_report(self.conn)
        self.assertEqual([(r['release'], r['flows']) for r in report['releases']],
                         [('unrecorded', 1), ('(unrecorded)', 2)])
        with self.assertRaises(fa.Refusal):
            self.ingest('c', [line(BASE)], release=fa.UNRECORDED)

    def test_the_report_reads_one_snapshot(self):
        self.ingest_fixture('reopened-issue', 'a')
        self.materialize()
        original = fa._stale
        writer_errors = []

        def stale_then_collect(conn):
            out = original(conn)
            writer = fa.open_db(self.path, create=False)
            writer.execute('PRAGMA busy_timeout = 100')
            try:
                fa.ingest(writer, 'a', [line(BASE)], source='file', fmt='jsonl', sha256='0' * 64, size=0, now=NOW)
            except sqlite3.OperationalError as error:
                writer_errors.append(error)
            finally:
                writer.close()
            return out

        with unittest.mock.patch.object(fa, '_stale', stale_then_collect):
            report = fa.build_report(self.conn)
        self.assertEqual(len(writer_errors), 1)
        self.assertEqual((report['archive']['events'], report['overall']['flows']), (54, 1))
        # Twin: outside a report the same collection commits.
        self.assertEqual(self.ingest('a', [line(BASE)])['accepted'], 1)

    def test_replay_output_is_checked(self):
        flow_console()
        self.ingest_fixture('reopened-issue', 'a')
        self.materialize()
        before = self.flows('a')
        flow = next(iter(before.values()))
        good = {'factory': {'version': fa.FACTORY_VERSION, 'yield': {'flows': 1}, 'flows': [flow]}, 'work': {'lanes': {}}}
        cases = [
            (dict(good, factory=dict(good['factory'], flows=[dict(flow, lane='other/app#1')])), 'replay-lanes'),
            (dict(good, factory=dict(good['factory'], flows=[flow, flow], **{'yield': {'flows': 2}})), 'replay-lanes'),
            (dict(good, factory=dict(good['factory'], **{'yield': {'flows': 2}})), 'replay-truncated'),
            (dict(good, factory=dict(good['factory'], version='other')), 'replay-malformed'),
            (dict(good, extra=1), 'replay-malformed'),
        ]
        for documents, reason in cases:
            with self.subTest(reason=reason), self.assertRaises(fa.Refusal) as refused:
                fa.materialize(self.conn, flow_console=self.fake_console(documents))
            self.assertEqual(refused.exception.reason, reason)
            self.assertEqual(self.flows('a'), before)
        # Twin: a well-formed answer is stored.
        fa.materialize(self.conn, flow_console=self.fake_console(good))
        self.assertEqual(self.flows('a'), before)
        with self.assertRaises(fa.Refusal) as refused:
            fa.materialize(self.conn, flow_console=os.path.join(self.directory, 'absent'))
        self.assertEqual(refused.exception.reason, 'replay-unavailable')

    def test_the_release_is_the_one_recorded_when_the_deciding_event_was_collected(self):
        lines = fixture_lines('reopened-issue')
        self.ingest('a', lines[:30], release='r1')
        self.ingest('a', lines, release='r2')
        self.materialize()
        self.assertEqual(self.conn.execute('SELECT release FROM flows').fetchall(), [('r2',)])
        decided = self.conn.execute('SELECT decided_id FROM flows').fetchone()[0]
        self.assertEqual(self.conn.execute('SELECT i.release FROM events e JOIN ingests i ON i.id = e.ingest '
                                           'WHERE e.id = ?', (decided,)).fetchone()[0], 'r2')


class ReportTests(Archive):
    def build(self, path):
        conn = fa.open_db(path, create=True)
        try:
            for i, name in enumerate(sorted(FIXTURE_COUNTS)):
                fa.ingest(conn, name, fixture_lines(name), source='file', fmt='jsonl', sha256='0' * 64, size=0,
                          now=NOW, release='r%d' % (i % 3))
            fa.materialize(conn, flow_console=flow_console())
        finally:
            conn.close()

    def report(self, path, fmt):
        out = os.path.join(self.directory, 'report.' + fmt)
        self.assertEqual(fa.main(['--db', path, 'report', '--format', fmt, '--output', out]), 0)
        return Path(out).read_bytes()

    def test_the_same_database_gives_byte_identical_reports(self):
        a, b = os.path.join(self.directory, 'a.db'), os.path.join(self.directory, 'b.db')
        self.build(a)
        self.build(b)
        for fmt in ('markdown', 'json'):
            first = self.report(a, fmt)
            self.assertEqual(first, self.report(a, fmt))
            self.assertEqual(first, self.report(b, fmt))
        text = self.report(a, 'markdown').decode()
        for heading in ('## Outcomes', '## Stage lead times', '## Top failure causes', '## What delivered flows share',
                        '## Per-release deltas by failure class', '## Improvement candidates'):
            self.assertIn(heading, text)
        report = json.loads(self.report(a, 'json'))
        self.assertEqual(report['overall']['flows'], 46)
        self.assertEqual(sum(r['flows'] for r in report['releases']), 46)
        self.assertTrue(report['candidates'])
        self.assertEqual(report['failures'][0]['count'], 4)
        self.assertEqual(report['failures'][0]['cause'], 'worker-exit-22')

    def test_a_stale_materialization_refuses_the_report(self):
        self.ingest_fixture('reopened-issue', 'a')
        with self.assertRaises(fa.Refusal) as refused:
            fa.build_report(self.conn)
        self.assertEqual(refused.exception.reason, 'report-stale')
        fa.materialize(self.conn, flow_console=flow_console())
        fa.build_report(self.conn)
        self.ingest('a', [line(BASE)])
        with self.assertRaises(fa.Refusal) as refused:
            fa.build_report(self.conn)
        self.assertEqual(refused.exception.reason, 'report-stale')
        # A no-op collection does not make it stale.
        fa.materialize(self.conn, flow_console=flow_console())
        self.ingest('a', [line(BASE)])
        fa.build_report(self.conn)

    def test_percentiles_are_nearest_rank(self):
        self.assertIsNone(fa.percentile([], 0.5))
        self.assertEqual(fa.percentile([5], 0.9), 5)
        self.assertEqual(fa.percentile([4, 1, 3, 2], 0.5), 2)
        self.assertEqual(fa.percentile(list(range(1, 11)), 0.9), 9)


class CliTests(Archive):
    def run_main(self, argv, stdin=b''):
        out, err = io.StringIO(), io.StringIO()
        fake_stdin = io.TextIOWrapper(io.BytesIO(stdin))
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err), \
                unittest.mock.patch.object(sys, 'stdin', fake_stdin):
            code = fa.main(argv)
        return code, out.getvalue(), err.getvalue()

    def test_stdin_and_file_collect_the_same(self):
        db = os.path.join(self.directory, 'cli.db')
        data = (FIXTURES / 'live-battery-35.jsonl').read_bytes()
        code, out, _ = self.run_main(['--db', db, 'collect', '--installation', 'a', '--file', '-', '--now',
                                      '2026-12-25T00:00:00Z'], data)
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['accepted'], 103)
        self.assertEqual(json.loads(out)['source'], 'stdin')
        code, out, _ = self.run_main(['--db', db, 'collect', '--installation', 'a', '--file',
                                      str(FIXTURES / 'live-battery-35.jsonl'), '--now', '2026-12-25T00:00:00Z'])
        self.assertEqual((code, json.loads(out)['accepted'], json.loads(out)['duplicates']), (0, 0, 103))
        self.assertEqual(stat.S_IMODE(os.stat(db).st_mode), 0o600)

    def test_collect_records_the_console_options(self):
        db = os.path.join(self.directory, 'cli.db')
        code, _, _ = self.run_main(['--db', db, 'collect', '--installation', 'a', '--file',
                                    str(FIXTURES / 'live-battery-35.jsonl'), '--now', '2026-12-25T00:00:00Z',
                                    '--stale-wait', '2m', '--outer-loop', 'true'])
        self.assertEqual(code, 0)
        check = sqlite3.connect(db)
        self.addCleanup(check.close)
        self.assertEqual(check.execute('SELECT stale_wait, outer_loop FROM installations').fetchone(), ('2m', 1))
        code, _, err = self.run_main(['--db', db, 'collect', '--installation', 'a', '--file',
                                      str(FIXTURES / 'live-battery-35.jsonl'), '--now', '2026-12-25T00:00:00Z',
                                      '--outer-loop', 'false'])
        self.assertEqual(code, 1)
        self.assertIn('installation-options', err)
        self.assertIn('--replace-options', err)
        # An empty stale wait is refused, never recorded as "no option".
        code, _, err = self.run_main(['--db', db, 'collect', '--installation', 'b', '--file', '/dev/null',
                                      '--stale-wait', ''])
        self.assertEqual(code, 1)
        self.assertIn('stale-wait-invalid', err)
        self.assertIsNone(check.execute("SELECT name FROM installations WHERE name = 'b'").fetchone())
        # --replace-options replaces, and names what it replaced.
        code, out, _ = self.run_main(['--db', db, 'collect', '--installation', 'a', '--file', '/dev/null',
                                      '--outer-loop', 'false', '--replace-options'])
        self.assertEqual(code, 0)
        self.assertEqual(json.loads(out)['optionsReplaced'], {'outerLoop': True})
        self.assertEqual(check.execute('SELECT stale_wait, outer_loop FROM installations').fetchone(), ('2m', 0))

    def test_an_output_that_is_the_archive_is_refused_without_a_write(self):
        db = os.path.join(self.directory, 'cli.db')
        code, _, _ = self.run_main(['--db', db, 'collect', '--installation', 'a', '--file',
                                    str(FIXTURES / 'live-battery-35.jsonl'), '--now', '2026-12-25T00:00:00Z'])
        self.assertEqual(code, 0)
        before = Path(db).read_bytes()
        link = os.path.join(self.directory, 'link.db')
        os.symlink(db, link)
        hard = os.path.join(self.directory, 'hard.db')
        os.link(db, hard)
        sub = os.path.join(self.directory, 'sub')
        os.mkdir(sub)
        dotted = os.path.join(sub, '..', 'cli.db')
        # A companion file that does not exist yet, reached through a
        # symlinked directory: only the resolved path can tell.
        linked_dir = os.path.join(self.directory, 'linked-dir')
        os.symlink(self.directory, linked_dir)
        companion = os.path.join(linked_dir, 'cli.db-journal')
        for command in (['report', '--exclude-stale'], ['export', '--installation', 'a']):
            for output in (db, link, hard, dotted, db + '-journal', db + '-wal', db + '-shm', companion):
                with self.subTest(command=command[0], output=output):
                    code, out, err = self.run_main(['--db', db] + command + ['--output', output])
                    self.assertEqual(code, 1)
                    self.assertIn('output-is-archive', err)
                    self.assertEqual(Path(db).read_bytes(), before)
                    self.assertFalse(os.path.exists(db + '-journal'))
            # Through a symlinked --db too.
            code, _, err = self.run_main(['--db', link] + command + ['--output', db])
            self.assertIn('output-is-archive', err)
            # Twin: another path is written.
            other = os.path.join(self.directory, command[0] + '.out')
            self.assertEqual(self.run_main(['--db', db] + command + ['--output', other])[0], 0)
            self.assertGreater(os.path.getsize(other), 0)
        self.assertEqual(Path(db).read_bytes(), before)

    def test_a_hard_link_to_any_existing_companion_is_refused(self):
        # Only one companion exists at a time: the missing ones before it must
        # not stop the search.
        db = os.path.join(self.directory, 'x.db')
        Path(db).write_bytes(b'')
        for suffix in fa.ARCHIVE_SUFFIXES[1:]:
            with self.subTest(suffix=suffix):
                companion = db + suffix
                Path(companion).write_bytes(b'')
                output = os.path.join(self.directory, 'out' + suffix)
                os.link(companion, output)
                try:
                    with self.assertRaises(fa.Refusal) as refused:
                        fa.refuse_archive_output(output, db)
                    self.assertEqual(refused.exception.reason, 'output-is-archive')
                    # Twin: an unrelated file beside it is accepted.
                    other = os.path.join(self.directory, 'other' + suffix)
                    Path(other).write_bytes(b'')
                    fa.refuse_archive_output(other, db)
                finally:
                    for path in (companion, output, os.path.join(self.directory, 'other' + suffix)):
                        with contextlib.suppress(FileNotFoundError):
                            os.unlink(path)

    def test_an_input_over_the_byte_bound_is_refused_whole(self):
        db = os.path.join(self.directory, 'cli.db')
        data = (FIXTURES / 'live-battery-35.jsonl').read_bytes()
        code, _, err = self.run_main(['--db', db, 'collect', '--installation', 'a', '--file', '-', '--max-bytes',
                                      str(len(data) - 1)], data)
        self.assertEqual(code, 1)
        self.assertIn('input-too-large', err)
        self.assertFalse(os.path.exists(db))
        code, _, _ = self.run_main(['--db', db, 'collect', '--installation', 'a', '--file', '-', '--max-bytes',
                                    str(len(data)), '--now', '2026-12-25T00:00:00Z'], data)
        self.assertEqual(code, 0)

    def test_refusals_exit_1_with_a_named_reason(self):
        db = os.path.join(self.directory, 'cli.db')
        for argv, reason in ((['report'], 'database-missing'),
                             (['collect', '--installation', 'a', '--file', os.path.join(self.directory, 'none')],
                              'input-unreadable'),
                             (['collect', '--installation', 'a', '--url', 'ftp://127.0.0.1/'], 'url-scheme'),
                             (['collect', '--installation', 'a', '--file', '-', '--now', 'yesterday'], 'now-invalid')):
            with self.subTest(reason=reason):
                code, _, err = self.run_main(['--db', db] + argv)
                self.assertEqual(code, 1)
                self.assertIn('refused: ' + reason, err)


class DecodeOracleTests(unittest.TestCase):
    """The validator never accepts a line flowevent.Decode refuses (generated mutations).

    Lines it refuses but Decode accepts are the documented stricter cases
    (the schema's own rules: zero numbers, empty strings, null, case-folded
    keys); they are counted, never stored.
    """

    def mutants(self):
        seeds = []
        for name in ('reopened-issue', 'evaluation-batteries-29-30', 'factory-live-2026-12-01', 'delivery-outer-loop'):
            seeds += [x for x in fixture_lines(name) if x and not x.startswith(b'#')][:3]
        out = set()
        for seed in seeds:
            event = json.loads(seed)
            out.add(seed)
            out.add(b'  ' + seed + b'\t')
            out.add(seed.replace(b'":', b'" :'))
            out.add(seed.replace(b'"', b"'", 2))
            out.add(seed.replace(b'"version"', b'"Version"'))
            out.add(seed.replace(b'"version"', b'"\\u0076ersion"'))
            out.add(seed[:-1])
            out.add(seed + b'x')
            out.add(seed.replace(b'Z"', b'z"', 1))
            out.add(seed.replace(b'T', b't', 1))
            out.add(seed.replace(b'Z"', b'+00:00"', 1))
            out.add(seed.replace(b'Z"', b'.000000000Z"', 1))
            out.add(seed.replace(b'Z"', b'.0000000001Z"', 1))
            out.add(seed + b'\r')
            out.add(seed[:10] + b'\xff' + seed[10:])
            for key in list(event):
                trimmed = dict(event)
                del trimmed[key]
                out.add(line(trimmed))
                for value in (None, '', 0, -1, 1, True, 1.5, [], {}, 'X', 'x' * 100, 1 << 31):
                    out.add(line(dict(event, **{key: value})))
            for key in ('step', 'diagnostic', 'attempt', 'durationMs', 'latencyMs', 'workItem', 'issue', 'repository'):
                for value in (0, '', 'a', 'A', 1000, 1001, 604800000, 604800001, 1 << 30, (1 << 30) + 1):
                    out.add(line(dict(event, **{key: value})))
            for version in (fa.V1, fa.V2, fa.V3):
                out.add(line(dict(event, version=version)))
                bare = dict(event, version=version)
                bare.pop('work', None)
                out.add(line(bare))
            for key in ('module', 'round', 'phase', 'token', 'Phase'):
                out.add(line(dict(event, attributes={key: 'v'})))
            for value in ('a b', '', '-a', 'a' * 64, 'a' * 65, 'é'):
                out.add(line(dict(event, attributes={'phase': value})))
            for stage, component in (('build', 'delivery-controller'), ('external-review', 'release-manager'),
                                     ('build', 'release-manager'), ('review', 'worker')):
                out.add(line(dict(event, stage=stage, component=component)))
            out.add(line(dict(event, stage='execution', component='worker', step='model-call', work='generative')))
            out.add(line(dict(event, stage='execution', component='worker', step='model-call', work='automated')))
            for when in ('2000-01-01T00:30:00+01:00', '1999-12-31T23:30:00-01:00', '9999-12-31T23:59:59Z',
                         '2026-02-30T00:00:00Z', '2026-12-01T24:00:00Z', '2026-12-01T10:00:60Z',
                         '2026-12-01T10:00:00+23:59', '2026-12-01T10:00:00+24:00', '2026-12-01T10:00:00.Z'):
                out.add(line(dict(event, time=when)))
        return sorted(out)

    def test_no_false_accepts_against_flowevent_decode(self):
        binary = flow_console()
        try:
            import jsonschema
        except ImportError:
            jsonschema = None
        schema = json.loads((ROOT / 'spec/flow-event.schema.json').read_text())
        mutants = self.mutants()
        self.assertGreater(len(mutants), 1000)
        false_accepts, stricter, agree = [], [], 0
        with tempfile.TemporaryDirectory() as directory:
            path = os.path.join(directory, 'one.jsonl')
            for raw in mutants:
                state, _ = fa.validate_line(raw)
                with open(path, 'wb') as out:
                    out.write(raw + b'\n')
                go = subprocess.run([binary, '-fixture', path, '-fixture-documents'], stdin=subprocess.DEVNULL,
                                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=60).returncode == 0
                ours = state == 'event'
                if ours and not go:
                    false_accepts.append(raw)
                elif go and not ours and state != 'skip':
                    stricter.append(raw)
                else:
                    agree += 1
                if ours and jsonschema is not None:
                    self.assertTrue(jsonschema.Draft202012Validator(schema).is_valid(json.loads(raw)), raw)
        print('\nflowevent.Decode oracle: %d mutants, %d agree, %d false accepts, %d refused only by the archive'
              % (len(mutants), agree, len(false_accepts), len(stricter)), file=sys.stderr)
        self.assertEqual(false_accepts, [])
        # Every stricter refusal is one the schema refuses too, a key Go
        # matches case-insensitively, or a time outside RFC 3339 as the
        # console writes it (Go also reads more than nine fraction digits and
        # a +24:00 offset), or a time whose UTC form falls before 2000 (Go
        # checks the year in the line's own offset, and the archive replays
        # the UTC form, which Go would then refuse).
        if jsonschema is not None:
            for raw in stricter:
                try:
                    obj = json.loads(raw)
                except ValueError:
                    continue
                folded = isinstance(obj, dict) and any(k not in fa.FIELDS and k.lower() in [f.lower() for f in fa.FIELDS]
                                                        for k in obj)
                odd_time = isinstance(obj, dict) and isinstance(obj.get('time'), str) and bool(
                    re.search(r'\.[0-9]{10,}|[+-]24:', obj['time']))
                early = False
                if isinstance(obj, dict) and isinstance(obj.get('time'), str) and not odd_time:
                    try:
                        early = dt.datetime.fromisoformat(obj['time'].replace('Z', '+00:00')).astimezone(
                            dt.timezone.utc).year < 2000
                    except (ValueError, OverflowError):
                        early = False
                self.assertTrue(folded or odd_time or early or not jsonschema.Draft202012Validator(schema).is_valid(obj), raw)


import unittest.mock  # noqa: E402


def gone(pid, wait=5.0):
    """Whether pid ended (or is a zombie awaiting its reaper) within wait seconds."""
    end = time.monotonic() + wait
    while time.monotonic() < end:
        if os.path.isdir('/proc'):
            try:
                with open('/proc/%d/stat' % pid) as f:
                    if f.read().rsplit(')', 1)[1].split()[0] in ('Z', 'X'):
                        return True
            except FileNotFoundError:
                return True
        else:
            try:
                os.kill(pid, 0)
            except ProcessLookupError:
                return True
        time.sleep(0.05)
    return False
import urllib.parse  # noqa: E402

if __name__ == '__main__':
    unittest.main()
