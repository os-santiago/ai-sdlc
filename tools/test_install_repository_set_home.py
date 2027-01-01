"""repository home --init and repository set-home (#1757 S8b) on the stubbed
cluster of the rotation tests (fixtures/rotation_fake_tools.py, whose
migrator also serves the S8a home store).

- The home reader: the database's head decides once a chain exists; the
  local file is a cache (v2), compared case-insensitively; "no chain" only
  from a 0105 migrator (C3); every reader refuses a disagreeing cache; the
  three validate writers stop writing v1 (H5); the configuration never
  moves the home (H4).
- The genesis: G1 (no connection record, no local rotation evidence, C7)
  and G2 (the newest connected record); every refusal with its twin.
- The evaluation class (#1817): the installer's is within the store's.
- The set-home marker refuses every installer run and live writer but its
  own set-home's (C4), and rotate, disconnect and allowlist --remove while
  a set-home holds the installation (N4).
- repository set-home: the happy path with its holds, every plan refusal,
  the V1 barrier, a crash and resume at each phase, --abandon (C1),
  --rollback (C5, I4), --recover, --clear-marker (C2, N1, N2, N2a), and
  every exit's single terminal state (I5).
- The vulnerability intake: scoped Secret names (N3 option 1), the render's
  kinds (N2a), the hold's labels and journal, and no Secret verb."""
import contextlib
import copy
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))

import install  # noqa: E402
import install_repository_allowlist as allowlist_command  # noqa: E402
import install_repository_connect as connection  # noqa: E402
import install_repository_disconnect as disconnection  # noqa: E402
import install_repository_home as home_chain  # noqa: E402
import install_repository_rotate as rotation  # noqa: E402
import install_repository_set_home as set_home  # noqa: E402
import test_install_repository_connect as cbase  # noqa: E402
import test_install_repository_disconnect as dbase  # noqa: E402
import test_install_repository_rotate as base  # noqa: E402
import vulnerability_intake_install as intake_install  # noqa: E402
from test_install_repository_rotate import HOME, OTHER, TARGET, UID, Crash, local_home  # noqa: E402

AUTHORITY = rotation.AUTHORITY
INTAKE_NS = intake_install.NAMESPACE
SERVING = {}


def home_digest(revision):
    """The fake store's revision digest (rotation_fake_tools.home_digest)."""
    return hashlib.sha256('\n'.join(['ai-sdlc.repository-home/v1', str(revision['epoch']), revision['repository'],
                                     revision['kind'], revision.get('planDigest', ''), revision['optionsDigest'],
                                     revision.get('connectionID', ''), revision['previousDigest'], revision['actor'],
                                     revision['reason']]).encode()).hexdigest()


def genesis(repository_, connection_id=''):
    revision = {'epoch': 1, 'repository': repository_, 'kind': 'genesis', 'optionsDigest': 'f' * 64,
                'previousDigest': '0' * 64, 'actor': 'gh:operator', 'reason': 'fixture', 'at': '2026-12-27T09:00:00Z'}
    if connection_id:
        revision['connectionID'] = connection_id
    revision['digest'] = home_digest(revision)
    return revision


def marked(resource, plan_digest, target):
    resource = copy.deepcopy(resource)
    resource.setdefault('metadata', {}).setdefault('annotations', {}).update(
        {rotation.HOME_PLAN_ANNOTATION: plan_digest, rotation.HOME_TARGET_ANNOTATION: target})
    return resource


class HomeChainMixin:
    """Seeding the fake database's home chain and the local cache."""

    def seed_chain(self, repository_=HOME, connection_id='', cache='v2'):
        revision = genesis(repository_, connection_id)
        self.update(lambda c: c['database'].update(home={'revisions': [revision], 'plans': []}))
        if cache == 'v2':
            rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION_V2,
                                                              'repository': repository_.lower(), 'epoch': 1,
                                                              'headDigest': revision['digest']})
        elif cache == 'none' and (self.state / rotation.HOME).exists():
            (self.state / rotation.HOME).unlink()
        return revision

    def head(self):
        return self.cluster()['database'].get('home', {}).get('revisions', [None])[-1]

    def home_fail(self, operation, suffix):
        self.update(lambda c: c['database'].setdefault('homeFail', {}).update({operation: suffix}))


# --- the home reader ----------------------------------------------------------------

class HomeReaderTests(HomeChainMixin, dbase.DisconnectHarness):
    """The installation serves TARGET (an evaluation repository of HOME's
    owner), its home HOME recorded locally (v1)."""

    def test_c3_no_chain_only_from_a_0105_migrator(self):
        # A 0105 migrator's "none": the v1 record decides (twin).
        self.assertEqual(home_chain.resolve(self.adapter())[:4], (HOME, 0, None, home_chain.NONE))
        for suffix in ('unknown', '', 'maintenance-identity'):
            with self.subTest(suffix=suffix):
                self.home_fail('inspect-repository-home', suffix)
                with self.assertRaisesRegex(rotation.Refused, '^home-unverified'):
                    home_chain.resolve(self.adapter())
                with self.assertRaisesRegex(rotation.Refused, '^home-unverified'):
                    rotation.home_of(self.adapter(), TARGET)
        self.update(lambda c: c['database'].pop('homeFail'))
        # An invalid answer is never "none" either.
        with patch.object(rotation, 'migrator', return_value={'version': home_chain.INSPECTION_VERSION, 'chain': 'none',
                                                              'head': genesis(HOME), 'connectPlanActive': False}):
            with self.assertRaisesRegex(rotation.Refused, '^home-unverified'):
                home_chain.resolve(self.adapter())

    def test_c3_a_migrator_error_is_never_no_chain(self):
        # A forward or database failure (rotation.migrator raises ValueError
        # or an OS error) is home-unverified, like a refusal.
        for error in (ValueError('The migrator is unavailable'), OSError('connection reset')):
            with self.subTest(error=type(error).__name__), patch.object(rotation, 'migrator', side_effect=error):
                with self.assertRaisesRegex(rotation.Refused, '^home-unverified'):
                    home_chain.resolve(self.adapter())

    def test_c3_an_unreadable_cache_is_never_no_cache(self):
        (self.state / rotation.HOME).write_text('{"version": "ai-sdlc.repository-home/v2", "repository": 1}')
        with self.assertRaisesRegex(rotation.Refused, '^home-unverified'):
            home_chain.resolve(self.adapter())

    def test_the_head_decides_and_the_cache_must_agree(self):
        revision = self.seed_chain(OTHER)
        self.assertEqual(home_chain.resolve(self.adapter())[:4], (OTHER, 1, revision['digest'], home_chain.PRESENT))
        # H4: the configuration (HOME) never moves the home once a chain exists.
        self.assertEqual(rotation.home_of(self.adapter(), TARGET), OTHER)
        cases = {
            'repository': ({'repository': HOME}, '^home-cache-disagrees'),
            'digest': ({'headDigest': 'a' * 64}, '^home-cache-disagrees'),
            'behind': ({'epoch': 1}, None),
            'ahead': ({'epoch': 2}, '^home-rolled-back'),
        }
        good = rotation.read_state(self.state / rotation.HOME)
        for name, (change, pattern) in cases.items():
            with self.subTest(case=name):
                rotation.write_state(self.state / rotation.HOME, dict(good, **change))
                if pattern is None:
                    home_chain.resolve(self.adapter())
                else:
                    with self.assertRaisesRegex(rotation.Refused, pattern):
                        home_chain.resolve(self.adapter())
        # A cache behind the head (a set-home recorded without its verify).
        rotation.write_state(self.state / rotation.HOME, good)
        moved = dict(genesis(OTHER), epoch=2, kind='set-home', planDigest='c' * 64, previousDigest=good['headDigest'],
                     repository=HOME)
        moved['digest'] = home_digest(moved)
        self.update(lambda c: c['database']['home']['revisions'].append(moved))
        with self.assertRaisesRegex(rotation.Refused, '^home-cache-disagrees.*--recover'):
            home_chain.resolve(self.adapter())
        # A cache naming the new head's digest at an older epoch disagrees too.
        rotation.write_state(self.state / rotation.HOME, dict(good, repository=HOME, headDigest=moved['digest']))
        with self.assertRaisesRegex(rotation.Refused, '^home-cache-disagrees'):
            home_chain.resolve(self.adapter())
        # Twin: the head's epoch, repository and digest agree.
        rotation.write_state(self.state / rotation.HOME, dict(good, repository=HOME, epoch=2, headDigest=moved['digest']))
        self.assertEqual(home_chain.resolve(self.adapter())[:3], (HOME, 2, moved['digest']))

    def test_1817_the_cache_comparison_is_case_insensitive(self):
        # The store keeps the caller's casing (#1817 info); the cache is lowercase.
        mixed = 'OS-Santiago/Quarkus-Super-Heroes'
        revision = self.seed_chain(mixed)
        self.assertEqual(rotation.read_state(self.state / rotation.HOME)['repository'], HOME)
        self.assertEqual(home_chain.resolve(self.adapter()).repository, HOME)
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': HOME})
        self.assertEqual(home_chain.resolve(self.adapter()).head_digest, revision['digest'])

    def test_a_v1_record_is_only_the_genesis_cross_check(self):
        self.seed_chain(HOME, cache='keep')
        self.assertEqual(home_chain.resolve(self.adapter()).repository, HOME)
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': OTHER})
        with self.assertRaisesRegex(rotation.Refused, '^home-cache-disagrees'):
            home_chain.resolve(self.adapter())
        # Past the genesis a v1 record never agrees, even naming the head's
        # repository (the chain moved OTHER -> HOME here).
        first = self.seed_chain(OTHER, cache='none')
        moved = dict(genesis(OTHER), epoch=2, kind='set-home', planDigest='c' * 64, previousDigest=first['digest'],
                     repository=HOME)
        moved['digest'] = home_digest(moved)
        self.update(lambda c: c['database']['home']['revisions'].append(moved))
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': HOME})
        with self.assertRaisesRegex(rotation.Refused, '^home-cache-disagrees'):
            home_chain.resolve(self.adapter())

    def test_h3_a_lost_cache_grants_nothing_and_is_rebuilt_from_the_head(self):
        revision = self.seed_chain(HOME, cache='none')
        self.assertEqual(home_chain.resolve(self.adapter()).repository, HOME)
        self.assertFalse((self.state / rotation.HOME).exists(), 'a reader writes nothing')
        home_chain.require_home(self.adapter(), HOME)
        self.assertEqual(rotation.read_state(self.state / rotation.HOME),
                         {'version': rotation.HOME_VERSION_V2, 'repository': HOME, 'epoch': 1,
                          'headDigest': revision['digest']})

    def test_a_v2_cache_without_a_chain_is_a_rolled_back_database(self):
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION_V2, 'repository': HOME,
                                                          'epoch': 1, 'headDigest': 'a' * 64})
        with self.assertRaisesRegex(rotation.Refused, '^home-rolled-back'):
            home_chain.resolve(self.adapter())
        # Status reports it (CodeRabbit on #1820), never "run home --init",
        # and changes nothing.
        before = (self.state / rotation.HOME).read_bytes()
        status = home_chain.status(self.adapter())
        self.assertEqual((status['chain'], status['cache'], status['cacheEpoch']), (home_chain.NONE, home_chain.ROLLED_BACK, 1))
        self.assertNotIn('--init', status['warning'])
        self.assertEqual((self.state / rotation.HOME).read_bytes(), before)
        # A v1 record (no earlier chain) keeps the init advice.
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION, 'repository': HOME})
        self.assertIn('--init', home_chain.status(self.adapter())['warning'])

    def test_h5_require_home_writes_v1_only_without_a_chain(self):
        (self.state / rotation.HOME).unlink()
        home_chain.require_home(self.adapter(), HOME)
        self.assertEqual(rotation.read_state(self.state / rotation.HOME)['version'], rotation.HOME_VERSION)
        (self.state / rotation.HOME).unlink()
        self.seed_chain(HOME, cache='none')
        home_chain.require_home(self.adapter(), HOME)
        self.assertEqual(rotation.read_state(self.state / rotation.HOME)['version'], rotation.HOME_VERSION_V2)
        with self.assertRaisesRegex(rotation.Refused, '^home-changed'):
            home_chain.require_home(self.adapter(), OTHER)

    def test_h2_every_reader_refuses_a_disagreeing_cache(self):
        self.seed_chain(HOME)
        good = rotation.read_state(self.state / rotation.HOME)
        readers = {
            'rotate plan': lambda: self.planned(),
            'disconnect plan': lambda: self.run_disconnect(show_plan=True),
            'allowlist plan': lambda: allowlist_command.plan(self.adapter(), 'add', OTHER, self.manifest, reason='r'),
            'delivery gate': lambda: rotation.delivery_gate(self.state, SimpleNamespace(command='local', delivery=True,
                                                                                         repository=HOME), None,
                                                            self.adapter(), UID),
            'status': lambda: (_ for _ in ()).throw(rotation.Refused(
                home_chain.status(self.adapter())['cache'])) if home_chain.status(self.adapter())['cache'] != 'agrees'
            else None,
        }
        for name, read in readers.items():
            with self.subTest(reader=name):
                rotation.write_state(self.state / rotation.HOME, dict(good, repository=OTHER))
                with self.assertRaisesRegex(rotation.Refused, 'home-cache-disagrees'):
                    read()
                # Twin: the agreeing cache passes this reader's home check.
                rotation.write_state(self.state / rotation.HOME, good)
                try:
                    read()
                except rotation.Refused as refused:
                    self.assertNotIn('home-cache-disagrees', str(refused))

    def test_h5_the_rotate_and_disconnect_validates_write_no_v1_once_a_chain_exists(self):
        self.seed_chain(HOME, cache='none')
        token = self.planned()['confirm']
        with patch.object(disconnection, 'PHASE_FUNCTIONS', dict(disconnection.PHASE_FUNCTIONS, snapshot=self.stop)):
            with self.assertRaises(Crash):
                self.run_disconnect(confirm=token)
        self.assertEqual(rotation.read_state(self.state / rotation.HOME)['version'], rotation.HOME_VERSION_V2)

    @staticmethod
    def stop(*args, **kwargs):
        raise Crash('stop')

    def test_h10_the_built_in_class_follows_the_head_owner(self):
        self.assertTrue(rotation.built_in(TARGET, HOME))
        self.assertFalse(rotation.built_in(TARGET, 'someone/else'))
        self.assertTrue(rotation.built_in('Os-Santiago/AI-SDLC-Eval-Go-1', HOME), 'case-insensitive')
        self.seed_chain('someone/else')
        with self.assertRaisesRegex(rotation.Refused, 'outside the rotation allowlist'):
            # TARGET (HOME's owner) is no longer built-in once the head is someone/else's.
            self.update(lambda c: c['database'].update(connections=c['database']['connections']))
            rotation.home_of(self.adapter(), TARGET) and rotation.plan(self.adapter(), OTHER, self.manifest)


class EvaluationClassTests(unittest.TestCase):
    """#1817: the installer's evaluation class is within the store's."""

    def store_pattern(self):
        source = (install.ROOT / 'runtime/k8s/internal/store/repository_connect_plans.go').read_text()
        found = re.search(r'evaluationRepository = regexp\.MustCompile\(`([^`]+)`\)', source)
        self.assertIsNotNone(found)
        pattern = found.group(1)
        flags = re.I if pattern.startswith('(?i)') else 0
        return re.compile(pattern.replace('(?i)', ''), flags)

    def test_the_installer_evaluation_class_is_within_the_stores(self):
        store = self.store_pattern()
        names = ['os-santiago/ai-sdlc-eval-' + suffix for suffix in (
            'a', 'go-20261222a', 'x' * 85, 'x' * 86, 'x' * 87, 'x' * 99, '.x', '-x', '_x', 'a.b_c-d')]
        for name in names:
            with self.subTest(length=len(name)):
                try:
                    installer = rotation.evaluation(name)
                except rotation.Refused:
                    installer = False
                if installer:
                    self.assertIsNotNone(store.match(name), name + ' is evaluation for the installer only')
        self.assertTrue(rotation.evaluation('os-santiago/ai-sdlc-eval-' + 'x' * 86))
        self.assertFalse(rotation.evaluation('os-santiago/ai-sdlc-eval-' + 'x' * 87), 'the 86-character cap')
        self.assertFalse(rotation.built_in('os-santiago/ai-sdlc-eval-' + 'x' * 87, HOME))


# --- the genesis ------------------------------------------------------------------

class GenesisTests(HomeChainMixin, base.RotationHarness):
    """A fresh installation serving HOME (never rotated)."""

    def init(self, **kwargs):
        reason = kwargs.pop('reason', 'record the home')
        planned = home_chain.init(self.adapter(), reason, show_plan=True)
        if kwargs.pop('plan_only', False):
            return planned
        return home_chain.init(self.adapter(), reason, confirm=planned['confirm'])

    def test_g1_records_the_live_policy_repository(self):
        planned = self.init(plan_only=True)['plan']
        self.assertEqual((planned['case'], planned['repository'], planned['evidence']['connectionID']), ('G1', HOME, ''))
        result = self.init()
        self.assertEqual((result['recorded'], result['epoch'], result['case']), (True, 1, 'G1'))
        self.assertEqual(self.head()['repository'], HOME)
        self.assertEqual(rotation.read_state(self.state / rotation.HOME),
                         {'version': rotation.HOME_VERSION_V2, 'repository': HOME, 'epoch': 1,
                          'headDigest': self.head()['digest']})
        # N3: the genesis home keeps the fixed intake Secret names.
        self.assertFalse(home_chain.scoped_intake(self.adapter(), HOME))
        # Idempotent: the same genesis again only writes the cache.
        (self.state / rotation.HOME).unlink()
        again = self.init()
        self.assertTrue(again['already'])
        self.assertEqual(len(self.cluster()['database']['home']['revisions']), 1)
        self.assertTrue((self.state / rotation.HOME).exists())

    def test_a_repeat_keeps_the_evidence_of_a_restored_database(self):
        # CodeRabbit on #1820: the cache says epoch 3, the database is back
        # at the same genesis: the repeat refuses and leaves the cache.
        self.init()
        cache = dict(rotation.read_state(self.state / rotation.HOME), epoch=3, headDigest='a' * 64)
        rotation.write_state(self.state / rotation.HOME, cache)
        with self.assertRaisesRegex(rotation.Refused, '^home-rolled-back'):
            self.init(plan_only=True)
        self.assertEqual(rotation.read_state(self.state / rotation.HOME), cache)
        # A disagreeing digest at the head's epoch takes compare's way too.
        rotation.write_state(self.state / rotation.HOME, dict(cache, epoch=1))
        with self.assertRaisesRegex(rotation.Refused, '^home-cache-disagrees'):
            self.init(plan_only=True)

    def test_c7_g1_refuses_local_rotation_evidence(self):
        import install_repository_connect
        evidence = {rotation.SERVED: lambda: rotation.write_served(self.state, HOME, 'a' * 64, UID),
                    rotation.BINDINGS: lambda: rotation.write_state(self.state / rotation.BINDINGS / 'x.json', {}),
                    rotation.HISTORY: lambda: rotation.write_state(self.state / rotation.HISTORY / 'x.json', {}),
                    rotation.ABANDONED: lambda: rotation.write_state(self.state / rotation.ABANDONED / 'x.json', {}),
                    install_repository_connect.CLOSED:
                        lambda: rotation.write_state(self.state / install_repository_connect.CLOSED / 'x.json', {}),
                    home_chain.CLOSED: lambda: rotation.write_state(self.state / home_chain.CLOSED / 'x.json', {})}
        for name, write in evidence.items():
            with self.subTest(evidence=name):
                write()
                with self.assertRaisesRegex(rotation.Refused, '^home-unverified.*' + re.escape(name)):
                    self.init(plan_only=True)
                target = self.state / name
                if target.is_dir():
                    import shutil
                    shutil.rmtree(target)
                else:
                    target.unlink()
                # Twin: without it, G1 plans.
                self.assertEqual(self.init(plan_only=True)['plan']['case'], 'G1')

    def test_g2_names_the_newest_connected_record(self):
        self.update(lambda c: c['database'].update(connections=[dbase.connected_row(HOME)]))
        rotation.write_served(self.state, HOME, 'a' * 64, UID)
        planned = self.init(plan_only=True)['plan']
        self.assertEqual((planned['case'], planned['evidence']['connectionID']), ('G2', 'row-0'))
        self.init()
        self.assertEqual((self.head()['repository'], self.head()['connectionID']), (HOME, 'row-0'))

    def test_g2_refuses_when_the_newest_record_is_another_repository(self):
        self.update(lambda c: c['database'].update(connections=[dbase.connected_row(HOME), dbase.connected_row(TARGET)]))
        with self.assertRaisesRegex(rotation.Refused, '^home-unverified'):
            self.init(plan_only=True)
        self.update(lambda c: c['database'].update(connections=[dbase.connected_row(TARGET), dbase.connected_row(HOME)]))
        self.assertEqual(self.init(plan_only=True)['plan']['case'], 'G2')

    def test_g2_refuses_a_local_served_record_of_another_repository(self):
        self.update(lambda c: c['database'].update(connections=[dbase.connected_row(HOME)]))
        rotation.write_served(self.state, TARGET, 'a' * 64, UID)
        with self.assertRaisesRegex(rotation.Refused, '^home-unverified.*local served record'):
            self.init(plan_only=True)
        rotation.write_served(self.state, HOME, 'a' * 64, UID)
        self.init(plan_only=True)

    def test_the_configuration_is_only_a_cross_check(self):
        self.config = local_home(repository=OTHER)
        with self.assertRaisesRegex(rotation.Refused, '^configuration-repository'):
            self.init(plan_only=True)
        self.config = local_home()
        self.init(plan_only=True)

    def test_an_evaluation_repository_is_never_the_genesis(self):
        self.write_cluster(base.cluster_document(live=TARGET))
        self.config = local_home(repository=TARGET)
        with self.assertRaisesRegex(rotation.Refused, '^evaluation-home'):
            self.init(plan_only=True)

    def test_refused_while_a_connect_plan_or_a_marker_holds_it_or_unbound(self):
        self.update(lambda c: c['database'].update(connectPlans=[{'planDigest': 'c' * 64, 'state': 'active',
                                                                  'source': HOME, 'target': OTHER}]))
        with self.assertRaisesRegex(rotation.Refused, '^connect-plan-active'):
            self.init(plan_only=True)
        self.update(lambda c: c['database'].update(connectPlans=[]))
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.HOME_PLAN_ANNOTATION: 'd' * 64, rotation.HOME_TARGET_ANNOTATION: OTHER}))
        with self.assertRaisesRegex(rotation.Refused, '^home-plan-active'):
            self.init(plan_only=True)
        self.update(lambda c: [c['configmaps'][AUTHORITY]['metadata']['annotations'].pop(key)
                               for key in (rotation.HOME_PLAN_ANNOTATION, rotation.HOME_TARGET_ANNOTATION)])
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.BINDING_STATE_ANNOTATION: 'unbound'}))
        with self.assertRaisesRegex(rotation.Refused, '^not-bound'):
            self.init(plan_only=True)
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].pop(rotation.BINDING_STATE_ANNOTATION))
        self.init(plan_only=True)

    def test_a_chain_of_another_genesis_refuses(self):
        self.seed_chain(OTHER, cache='none')
        with self.assertRaisesRegex(rotation.Refused, '^chain-exists'):
            self.init(plan_only=True)

    def test_an_older_migrator_refuses_home_unverified(self):
        self.home_fail('inspect-repository-home', 'unknown')
        with self.assertRaisesRegex(rotation.Refused, '^home-unverified'):
            self.init(plan_only=True)

    def test_the_confirm_token_covers_the_plan(self):
        planned = self.init(plan_only=True)
        with self.assertRaisesRegex(rotation.Refused, 'does not match'):
            home_chain.init(self.adapter(), 'another reason', confirm=planned['confirm'])
        self.assertFalse(self.cluster()['database'].get('home', {}).get('revisions'))


# --- the set-home marker in every writer (C4) and the N4 refusals ----------------------

class MarkerGateTests(unittest.TestCase):
    """refuse_unbound_cluster reads the home marker (C4)."""

    BOUND = {'metadata': {'annotations': {}}}
    D = 'd' * 64

    def intent(self, digest=None, target=OTHER):
        return {'planDigest': digest or self.D, 'plan': {'operation': 'set-home', 'setHome': True, 'target': target}}

    def test_the_marker_refuses_every_run_but_its_own_set_homes(self):
        rotation.refuse_unbound_cluster(self.BOUND)
        resource = marked(self.BOUND, self.D, OTHER)
        connect = {'planDigest': 'c' * 64, 'plan': {'operation': 'connect', 'connect': True, 'target': OTHER}}
        for rotation_ in (None, connect, {'planDigest': 'e' * 64, 'plan': {'target': OTHER}},
                          {'plan': {'operation': 'set-home', 'setHome': 'true', 'target': OTHER}, 'planDigest': self.D}):
            with self.subTest(rotation=rotation_), self.assertRaisesRegex(rotation.Refused, '^home-plan-active'):
                rotation.refuse_unbound_cluster(resource, rotation_)
        # Its own set-home's run passes (twin), also through a Rotation.
        rotation.refuse_unbound_cluster(resource, self.intent())
        rotation.refuse_unbound_cluster(resource, SimpleNamespace(intent=self.intent()))
        for other in (self.intent('e' * 64), self.intent(target=HOME)):
            with self.subTest(other=other), self.assertRaisesRegex(rotation.Refused, 'marker-changed'):
                rotation.refuse_unbound_cluster(resource, other)
        # A set-home's run without its marker is refused (a local intent admits nothing).
        with self.assertRaisesRegex(rotation.Refused, 'needs its cluster marker'):
            rotation.refuse_unbound_cluster(self.BOUND, self.intent())
        # And never on an unbound or connect-marked installation.
        unbound = marked({'metadata': {'annotations': {rotation.BINDING_STATE_ANNOTATION: 'unbound'}}}, self.D, OTHER)
        with self.assertRaisesRegex(rotation.Refused, 'only on a bound installation'):
            rotation.refuse_unbound_cluster(unbound, self.intent())
        with self.assertRaisesRegex(rotation.Refused, 'Invalid repository set-home marker'):
            rotation.refuse_unbound_cluster({'metadata': {'annotations': {rotation.HOME_PLAN_ANNOTATION: 'x'}}})


class HomeMarkerWritersTests(dbase.__dict__['unittest'].TestCase if False else unittest.TestCase):
    """Every live writer outside install.py local refuses the home marker
    before any effect (C4, C6: runtime-upgrade among them); install.py
    local's WRITES commands too."""

    def setUp(self):
        import test_install_unbound_gate as gate
        self.gate = gate
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.state = Path(self.directory.name) / 'ai-sdlc' / 'rot'
        gate.own(self.state)
        self.calls = []
        environment = patch.dict(os.environ, {'XDG_STATE_HOME': self.directory.name, 'XDG_CACHE_HOME': self.directory.name})
        environment.start()
        self.addCleanup(environment.stop)

    def authority(self):
        return marked(self.gate.authority(), 'd' * 64, OTHER)

    def run_marked(self, args, **kwargs):
        words = [str(a) for a in args]
        self.calls.append(words)
        if words[:1] == ['kubectl'] and words[words.index('get') + 1:words.index('get') + 3] == ['configmap', AUTHORITY]:
            return SimpleNamespace(stdout=json.dumps(self.authority()), returncode=0)
        raise AssertionError('an effect past the home marker: ' + ' '.join(words[:4]))

    def patches(self, module):
        stack = contextlib.ExitStack()
        stack.enter_context(patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}))
        stack.enter_context(patch.object(install, 'run', side_effect=self.run_marked))
        if hasattr(module, 'platform'):
            stack.enter_context(patch.object(module.platform, 'select_provider', return_value='podman'))
        return stack

    def test_each_live_writer_refuses(self):
        import bootstrap_prepare
        import initial_activation
        import prepared_configuration
        import runtime_upgrade_pause
        writers = {
            'runtime-upgrade': (runtime_upgrade_pause, lambda: runtime_upgrade_pause.main(['pause', '--cluster', 'rot'])),
            'initial-runtime': (initial_activation, lambda: initial_activation.main(['activate', '--cluster', 'rot'])),
            'prepare': (bootstrap_prepare, lambda: bootstrap_prepare.main(['--cluster', 'rot', '--images',
                                                                           str(self.state / 'images.json')])),
            'configure-prepared': (prepared_configuration, lambda: prepared_configuration.install_prepared(
                SimpleNamespace(cluster='rot', images=self.state / 'images.json'), self.state,
                {'kubectl': 'kubectl', 'helm': 'helm'}, 'podman', {})),
        }
        for name, (module, call) in writers.items():
            with self.subTest(writer=name):
                self.calls = []
                with self.patches(module), patch.object(install, 'image_lock', return_value={}), \
                        patch.object(bootstrap_prepare, 'Preparation', side_effect=AssertionError('an effect')), \
                        self.assertRaisesRegex(rotation.Refused, '^home-plan-active'):
                    call()
                self.assertTrue(self.calls and all(AUTHORITY in c for c in self.calls), self.calls)

    def test_install_local_writes_refuse(self):
        for command in ('sandbox', 'credentials'):
            with self.subTest(command=command):
                calls = []
                argv = [command, '--cluster', 'rot', '--provider', 'podman', '--repository', self.gate.PARKED, '--profile',
                        'maintenance'] + (['--github-auth', 'gh-cli'] if command == 'credentials' else [])
                runner = self.gate.ClusterLayerTests.cluster_runner(self.state, self.authority(), calls)
                with patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}), \
                        patch.object(install.shutil, 'which', return_value='/usr/bin/podman'), \
                        patch.object(install, 'run', side_effect=runner), \
                        self.assertRaisesRegex(rotation.Refused, '^home-plan-active'):
                    install.main(argv)
                # Twin: without the marker the same read passes the gate (and
                # then reaches the next stubbed call).
                runner = self.gate.ClusterLayerTests.cluster_runner(self.state, self.gate.authority(), [])
                with patch.object(install, 'tools', return_value={'kind': 'kind', 'helm': 'helm', 'kubectl': 'kubectl'}), \
                        patch.object(install.shutil, 'which', return_value='/usr/bin/podman'), \
                        patch.object(install, 'run', side_effect=runner), \
                        self.assertRaisesRegex(AssertionError, 'an effect past the unbound gate'):
                    install.main(argv)


# --- the set-home harness -------------------------------------------------------------

class SetHomeHarness(HomeChainMixin, cbase.ConnectHarness):
    """The connect harness's installation connected to OTHER (allowlisted)
    by the real connect (built once per process), HOME the recorded
    genesis home, and the configuration of OTHER as the new home."""

    with_intake = False
    external_review = '{"actors":["coderabbitai"],"enabled":true}'

    def setUp(self):
        super().setUp()
        if SERVING:
            self.restore_serving()
        else:
            self.allow_other()
            self.connected()
            SERVING.update(self.parked_snapshot())
        self.genesis = self.seed_chain(HOME)
        self.config = local_home(repository=OTHER, projectManifest=str(self.other_manifest))
        self.context = dict(self.context, heartbeat=False, heartbeatTTL=60)

    def restore_serving(self):
        saved = dict(PARKED_BACKUP) if False else None  # noqa: F841 (kept simple)
        old, new = SERVING['root'].encode(), str(self.root).encode()
        for path in sorted(self.state.rglob('*'), reverse=True):
            if path.is_file():
                path.unlink()
        for name, (directory, mode, content) in SERVING['files'].items():
            path = self.state / name
            if directory:
                path.mkdir(exist_ok=True, parents=True)
            else:
                path.parent.mkdir(exist_ok=True, parents=True)
                path.write_bytes(content.replace(old, new))
            os.chmod(path, mode)
        self.fake.write_text(SERVING['cluster'].replace(SERVING['root'], str(self.root)))

    # --- the installer run under the set-home ------------------------------------

    def install(self, document_path, token):
        intent = rotation.read_intent(self.state)
        if not rotation.setting_home(intent):
            return super().install(document_path, token)
        self.installs.append(token)
        if self.install_failure is not None:
            failure, self.install_failure = self.install_failure, None
            raise failure
        document = json.loads(Path(document_path).read_text())
        args = SimpleNamespace(command='local', rotation_intent=token, repository=document['repository'],
                               project_manifest=Path(document['projectManifest']), refresh_github_credential=False)
        gate = rotation.local_gate(self.state, args)
        # install.py's cluster gate (C4) and the barrier, before any apply.
        rotation.refuse_unbound_cluster(self.cluster()['configmaps'][AUTHORITY], gate)
        self.hooks.get('before-barrier', lambda: None)()
        gate.barrier(self.reader(), 'identities')
        self.hooks.get('identities', lambda: None)()
        live = json.loads(self.cluster()['configmaps'][AUTHORITY]['data']['policy.json'])
        self.assertEqual(live['repository'], document['repository'])
        live = dict(live, freeze=gate.policy_freeze(False))
        policy_json = self.policy_json(live)
        gate.identities(policy_json)
        values = copy.deepcopy(self.cluster()['release'])
        values['authority'] = {'policyJSON': policy_json}
        values['runtime'] = dict(values['runtime'], unbound=False)
        if self.external_review:
            values.setdefault('merge', {})['externalReviewJSON'] = self.external_review
        self.tamper_values(values)
        self.hooks.get('release', lambda: None)()
        gate.release(values)
        self.assertIs(values['runtime']['intakePaused'], True)
        self.assertNotIn('externalReviewJSON', values.get('merge') or {}, 'the external review hold')
        with tempfile.NamedTemporaryFile('w', suffix='.json', dir=self.root, delete=False) as handle:
            json.dump(values, handle)
        subprocess.run(base.HELM + ['upgrade', 'ai-sdlc', 'chart', '-f', handle.name], check=True, capture_output=True)
        self.hooks.get('upgraded', lambda: None)()
        if self.with_intake:
            self.apply_intake(gate.intake_hold())
        self.hooks.get('intake', lambda: None)()

    def apply_intake(self, hold):
        """vulnerability_intake_install.install with the hold, on the stubs:
        every rendered kind created, labelled and journaled, the CronJob
        suspended."""
        self.assertIsNotNone(hold)
        kinds = set_home.intake_kinds(OTHER)
        created = {'namespace': [], 'rest': []}

        def apply(cluster):
            objects = cluster.setdefault('namespaceObjects', {})
            if INTAKE_NS not in objects:
                objects[INTAKE_NS] = {'metadata': {'name': INTAKE_NS, 'uid': 'ns-uid-' + hold['label'],
                                                   'labels': {intake_install.HOME_PLAN_LABEL: hold['label']}}}
                created['namespace'].append({'apiVersion': 'v1', 'kind': 'Namespace', 'name': INTAKE_NS,
                                             'uid': objects[INTAKE_NS]['metadata']['uid']})
            store = cluster.setdefault('namespaces', {}).setdefault(INTAKE_NS, {})
            for api_version, kind in kinds:
                if kind == 'Namespace':
                    continue
                name = {'CronJob': set_home.INTAKE_CRONJOB, 'ConfigMap': set_home.INTAKE_SETTINGS}.get(kind, kind.lower())
                key = rotation_fake_kind(kind)
                if name in store.get(key, {}):
                    continue
                item = {'apiVersion': api_version, 'kind': kind,
                        'metadata': {'name': name, 'uid': kind.lower() + '-uid-' + hold['label'],
                                     'labels': {intake_install.HOME_PLAN_LABEL: hold['label']}}}
                if kind == 'CronJob':
                    item['spec'] = {'suspend': True}
                if kind == 'ConfigMap':
                    item['data'] = {'schedule.json': json.dumps({'repository': OTHER})}
                store.setdefault(key, {})[name] = item
                created['rest'].append({'apiVersion': api_version, 'kind': kind, 'name': name,
                                        'uid': item['metadata']['uid']})
        self.update(apply)
        hold['journal'](created['namespace'])
        self.hooks.get('between-batches', lambda: None)()
        hold['journal'](created['rest'])

    # --- running the command ----------------------------------------------------

    def run_set_home(self, **kwargs):
        kwargs.setdefault('context', self.context)
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            try:
                return set_home.set_home(self.adapter(), **kwargs)
            finally:
                self.outputs = getattr(self, 'outputs', '') + stdout.getvalue() + stderr.getvalue()

    def planned_home(self, **kwargs):
        return self.run_set_home(show_plan=True, **kwargs)

    def homed(self, **kwargs):
        token = self.planned_home(**kwargs)['confirm']
        return self.run_set_home(confirm=token, **kwargs)

    def closing_home(self, command, token, **kwargs):
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            return getattr(set_home, command)(self.adapter(), token, dict(self.context, **kwargs))

    def assert_home_refused(self, pattern, **kwargs):
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, pattern):
            self.homed(**kwargs)
        after = self.cluster()
        for document in (before, after):
            for key in ('log', 'offlineCalls', 'homeCalls'):
                document.pop(key, None)
        self.assertEqual(after, before, 'a refusal changed the cluster')
        self.assertIsNone(rotation.read_intent(self.state), 'a refusal left an intent')

    def crash_home(self, phase, after):
        # identities and upgrade are one installer run (execute's identities pass).
        phase = 'identities' if phase == 'upgrade' else phase
        original = set_home.PHASE_FUNCTIONS[phase]

        def crashing(adapter, intent, context, *rest):
            if not after:
                raise Crash(phase)
            intent['completed'][phase if phase not in ('identities', 'upgrade') else 'upgrade'] = original(
                adapter, intent, context, *rest)
            raise Crash(phase)
        return patch.dict(set_home.PHASE_FUNCTIONS, {phase: crashing})

    def interrupted_home(self, phase, after=False, **kwargs):
        token = self.planned_home(**kwargs)['confirm']
        with self.crash_home(phase, after), self.assertRaises(Crash):
            self.run_set_home(confirm=token, **kwargs)
        return token

    def assert_home_set(self, result):
        cluster = self.cluster()
        head = self.head()
        self.assertEqual((head['epoch'], head['repository'], head['kind']), (2, OTHER, 'set-home'))
        self.assertEqual((result['home'], result['previousHome'], result['epoch']), (OTHER, HOME, 2))
        annotations = cluster['configmaps'][AUTHORITY]['metadata']['annotations']
        self.assertFalse(set(rotation.HOME_ANNOTATIONS) & set(annotations), 'the marker is removed')
        live = json.loads(cluster['configmaps'][AUTHORITY]['data']['policy.json'])
        self.assertIs(live['freeze'], False)
        self.assertIs(cluster['release']['runtime']['intakePaused'], False)
        if self.external_review:
            self.assertEqual(cluster['release']['merge']['externalReviewJSON'], self.external_review)
        self.assertEqual(rotation.read_state(self.state / rotation.HOME),
                         {'version': rotation.HOME_VERSION_V2, 'repository': OTHER, 'epoch': 2,
                          'headDigest': head['digest']})
        self.assertEqual([plan['state'] for plan in cluster['database']['home']['plans']], ['done'])
        self.assertIsNone(rotation.read_intent(self.state))

    def unchanged_by(self, call):
        """Run call; the cluster (log aside) and every state file stay as
        they were."""
        def snapshot():
            cluster = self.cluster()
            cluster['log'] = []
            files = {str(path): path.read_bytes() for path in sorted(self.state.rglob('*')) if path.is_file()}
            return cluster, files
        before = snapshot()
        try:
            return call()
        finally:
            # Also (above all) when call refuses: the refusal must come
            # before any effect.
            self.assertEqual(snapshot(), before, 'the call changed the cluster or the state')

    def closed_records(self):
        directory = self.state / set_home.CLOSED
        return sorted(path.name for path in directory.glob('*.json')) if directory.is_dir() else []


def rotation_fake_kind(kind):
    return {'CronJob': 'cronjob', 'ConfigMap': 'configmap', 'Task': 'task', 'Pipeline': 'pipeline',
            'NetworkPolicy': 'networkpolicy', 'ServiceAccount': 'serviceaccount', 'Role': 'role',
            'RoleBinding': 'rolebinding'}[kind]


PARKED_BACKUP = {}


class SetHomeHappyPathTests(SetHomeHarness):
    with_intake = True

    def test_the_home_moves_with_every_hold_released_in_order(self):
        order = []
        original = rotation.apply_values

        def recorded(adapter, values):
            policy = json.loads(values['authority']['policyJSON'])
            order.append(('apply', policy.get('freeze'), bool((values.get('merge') or {}).get('externalReviewJSON')),
                          values['runtime'].get('intakePaused')))
            return original(adapter, values)
        planned = self.planned_home()['plan']
        self.assertEqual((planned['sourceHome'], planned['target'], planned['head']['epoch']), (HOME, OTHER, 1))
        self.assertIn('ai-sdlc-eval-', planned['revokes'])
        with patch.object(rotation, 'apply_values', recorded):
            result = self.homed()
        self.assert_home_set(result)
        # Unfreeze first, then the external review policy, then intake (I2).
        self.assertEqual(order, [('apply', False, False, True), ('apply', False, True, True),
                                 ('apply', False, True, False)])
        # C5: the CronJob stays suspended; the output names B's Secrets.
        cronjob = self.cluster()['namespaces'][INTAKE_NS]['cronjob'][set_home.INTAKE_CRONJOB]
        self.assertIs(cronjob['spec']['suspend'], True)
        history = rotation.read_state(self.state / rotation.HISTORY / (result['planDigest'] + '.json'))
        self.assertEqual(rotation.record_kind(history), 'set-home')
        self.assertTrue(history['intakeJournal'])
        # H10/H15: the new home is built-in; HOME and its evaluation class are not.
        self.assertEqual(rotation.home_of(self.adapter(), OTHER), OTHER)
        self.assertFalse(rotation.built_in(HOME, OTHER), 'the old home leaves the built-in class')
        self.assertTrue(rotation.built_in(TARGET, OTHER), 'an evaluation repository of the new home\'s owner')
        self.assertTrue(home_chain.scoped_intake(self.adapter(), OTHER))

    def test_n3_the_head_decides_the_scoped_intake_names_without_the_cache(self):
        # A plain run with --vulnerability-intake after the set-home: the
        # chain head (epoch 2, OTHER) decides the scoped names; a lost local
        # cache never falls back to the fixed names (CodeRabbit T6).
        self.homed()
        (self.state / rotation.HOME).unlink()
        self.assertEqual(home_chain.intake_scope(None, self.adapter(), OTHER), {'scoped': True})
        self.assertEqual(home_chain.intake_scope(None, self.adapter(), OTHER.upper()), {'scoped': True})
        self.assertEqual(home_chain.intake_scope(None, self.adapter(), HOME), {})
        # The cache stays a cross-check: a disagreeing cache refuses.
        rotation.write_state(self.state / rotation.HOME, {'version': rotation.HOME_VERSION_V2, 'repository': HOME,
                                                          'epoch': 2, 'headDigest': self.head()['digest']})
        with self.assertRaisesRegex(rotation.Refused, '^home-cache-disagrees'):
            home_chain.intake_scope(None, self.adapter(), OTHER)
        # A set-home's own run holds the intake instead.
        hold = {'label': 'x' * 16}
        self.assertEqual(home_chain.intake_scope(SimpleNamespace(intake_hold=lambda: hold), self.adapter(), OTHER),
                         {'hold': hold})

    def test_n3_a_lost_state_directory_still_uses_the_scoped_names(self):
        # The audit of #1820 (P2a): the whole state directory lost (down
        # --forget-state, a new host) and the database kept (H8); the head
        # (epoch 2, OTHER) decides the scoped names, never the local files.
        import shutil
        self.homed()
        self.assertEqual(self.head()['epoch'], 2)
        for name in (rotation.HOME, rotation.INTENT, rotation.SERVED):
            (self.state / name).unlink(missing_ok=True)
        shutil.rmtree(self.state / rotation.HISTORY, ignore_errors=True)
        self.assertEqual(home_chain.intake_scope(None, self.adapter(), OTHER), {'scoped': True})
        self.assertEqual(home_chain.intake_scope(None, self.reader(), OTHER), {'scoped': True})
        # A chain at the genesis (or none) keeps the fixed names.
        self.assertEqual(home_chain.intake_scope(None, self.adapter(), HOME), {})

    def test_a_second_run_is_already_home(self):
        self.homed()
        with self.assertRaisesRegex(rotation.Refused, '^already-home'):
            self.planned_home()

    def test_h9_the_old_home_binding_moves_aside(self):
        # Only a binding a finished rotation recorded (home_binding verifies
        # it) moves.
        rotation.write_state(rotation.binding_path(self.state, HOME), {'version': rotation.BINDING_VERSION})
        with patch.object(rotation, 'home_binding', return_value=(None, {}, None)) as verified:
            result = self.homed()
        self.assertEqual(verified.call_args.args[1:3], (HOME, UID))
        self.assertFalse(rotation.binding_path(self.state, HOME).exists())
        self.assertTrue((self.state / rotation.BINDINGS / 'epoch-1' / rotation.binding_path(self.state, HOME).name).exists())
        self.assertNotIn('bindingNotMoved', result)

    def test_an_unverified_old_home_binding_stays_and_is_reported(self):
        # Fifth delta re-audit of #1820 (LOW-F): a rotation abandoned after
        # its snapshot leaves the home's binding file (its record goes to
        # the abandoned archive, never the history). The set-home does not
        # move it under BINDINGS/epoch-<e>/, where it would refuse every
        # later delivering rotation; it names it for the operator.
        path = rotation.binding_path(self.state, HOME)
        rotation.write_state(path, {'version': rotation.BINDING_VERSION, 'repository': HOME, 'clusterUID': UID})
        before = path.read_bytes()
        result = self.homed()
        self.assertEqual(path.read_bytes(), before)
        self.assertEqual(list((self.state / rotation.BINDINGS).glob('epoch-*/*.json')), [])
        self.assertEqual(result['bindingNotMoved']['path'], str(path))
        self.assertEqual(result['bindingNotMoved']['reason'], set_home.UNVERIFIED_BINDING)
        installed = {'project': {'manifestJSON': json.dumps({'repository': OTHER})}}
        with patch.object(rotation, 'helm_values', return_value=installed):
            self.assertEqual([name for name, _ in rotation.delivered_manifests(self.adapter(), UID, OTHER)],
                             [OTHER.lower()])

    def test_a_delivering_set_home_refuses_an_unverified_old_home_binding(self):
        # LOW-F: the same state refuses a delivering set-home by name, with
        # the operator path, instead of the generic binding refusal.
        rotation.write_state(rotation.binding_path(self.state, HOME), {'version': rotation.BINDING_VERSION})
        with patch.object(rotation.install_rotation, 'DELIVERY_FLAGS', ('--repository',)), \
                patch.object(rotation, 'refuse_delivery_scope'), \
                self.assertRaisesRegex(rotation.Refused, '^unverified-home-binding.*set the home without delivery.*6.13'):
            self.planned_home()
        with patch.object(rotation.install_rotation, 'DELIVERY_FLAGS', ('--repository',)), \
                patch.object(rotation, 'refuse_delivery_scope'), \
                patch.object(rotation, 'home_binding', return_value=(None, {'project': {'manifestJSON': '{}'}}, None)):
            self.planned_home()
        # Sixth delta re-audit of #1820 (LOW-G): moving the file out is not a
        # route when a finished rotation recorded a binding at that path
        # (the delivering plan then refuses it missing); the set-home
        # without delivery is, as the refusal says.
        path = rotation.binding_path(self.state, HOME)
        rotation.write_state(self.state / rotation.HISTORY / ('b' * 64 + '.json'), {
            'version': rotation.VERSION, 'planDigest': 'b' * 64, 'phase': rotation.DONE,
            'finishedAt': '2026-12-01T00:00:00Z', 'plan': {'source': {'repository': HOME}, 'target': OTHER},
            'completed': {'snapshot': {'path': str(path), 'sha256': 'c' * 64}}})
        path.unlink()
        with patch.object(rotation.install_rotation, 'DELIVERY_FLAGS', ('--repository',)), \
                patch.object(rotation, 'refuse_delivery_scope'), \
                self.assertRaisesRegex(rotation.Refused, 'previous home ' + HOME + ' is missing'):
            self.planned_home()
        self.planned_home()

    def test_recover_reports_an_unverified_old_home_binding(self):
        # Sixth delta re-audit of #1820: recover's verify skips the move as
        # well, and its result names the file too.
        path = rotation.binding_path(self.state, HOME)
        rotation.write_state(path, {'version': rotation.BINDING_VERSION, 'repository': HOME, 'clusterUID': UID})
        token = self.interrupted_home('verify', after=True)
        (self.state / rotation.INTENT).unlink()
        result = self.closing_home('recover', token)
        self.assertTrue(result['recovered'])
        self.assertEqual(result['bindingNotMoved']['path'], str(path))
        self.assertTrue(path.exists())


class SetHomeRefusalTests(SetHomeHarness):

    def test_no_chain(self):
        self.update(lambda c: c['database'].pop('home'))
        (self.state / rotation.HOME).unlink()
        self.assert_home_refused('^no-chain')

    def test_already_home(self):
        self.seed_chain(OTHER)
        self.assert_home_refused('^already-home')

    def test_evaluation_home(self):
        with patch.object(rotation, 'evaluation', lambda target: target == OTHER):
            self.assert_home_refused('^evaluation-home')

    def test_not_allowed(self):
        self.record(base.allowlist_document())
        self.assert_home_refused('^not-allowed')

    def test_manifest_pin(self):
        self.allow_other('a' * 64)
        self.assert_home_refused('^manifest-pin')
        self.allow_other()
        self.planned_home()

    def test_configuration_repository(self):
        self.config = local_home(repository=HOME, projectManifest=str(self.other_manifest))
        self.assert_home_refused('^configuration-repository')

    def test_home_work_and_its_twin(self):
        self.update(lambda c: c['database']['busy'].update({HOME: {'executions': 1}}))
        self.assert_home_refused('^home-work.*still has work; end it with --end-home-work')
        # --end-home-work without HOME's recorded binding cannot end it.
        self.assert_home_refused('^home-work.*no recorded home binding', end_home_work=True)
        self.update(lambda c: c['database']['busy'].pop(HOME))
        self.planned_home()

    def test_vulnerability_intake_installed(self):
        self.update(lambda c: c.setdefault('namespaces', {}).setdefault(INTAKE_NS, {}).setdefault('cronjob', {}).update(
            {set_home.INTAKE_CRONJOB: {'metadata': {'name': set_home.INTAKE_CRONJOB}}}))
        self.assert_home_refused('^vulnerability-intake-installed')

    def test_home_cache_disagrees_and_rolled_back(self):
        good = rotation.read_state(self.state / rotation.HOME)
        rotation.write_state(self.state / rotation.HOME, dict(good, repository=TARGET))
        self.assert_home_refused('^home-cache-disagrees')
        rotation.write_state(self.state / rotation.HOME, dict(good, epoch=3))
        self.assert_home_refused('^home-rolled-back')
        rotation.write_state(self.state / rotation.HOME, good)
        self.planned_home()

    def test_reference_installation(self):
        import project_install
        with patch.object(project_install, 'REFERENCES', frozenset({HOME})):
            self.assert_home_refused('^reference-installation')

    def test_not_bound_and_markers(self):
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.CONNECT_PLAN_ANNOTATION: 'c' * 64, rotation.CONNECT_TARGET_ANNOTATION: OTHER}))
        self.assert_home_refused('^not-bound')
        self.update(lambda c: [c['configmaps'][AUTHORITY]['metadata']['annotations'].pop(k)
                               for k in (rotation.CONNECT_PLAN_ANNOTATION, rotation.CONNECT_TARGET_ANNOTATION)])
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.HOME_PLAN_ANNOTATION: 'e' * 64, rotation.HOME_TARGET_ANNOTATION: OTHER}))
        self.assert_home_refused('^home-plan-active')

    def test_connect_plan_active(self):
        self.update(lambda c: c['database'].setdefault('connectPlans', []).append({'planDigest': 'c' * 64, 'state': 'active',
                                                                    'source': OTHER, 'target': OTHER}))
        self.assert_home_refused('^connect-plan-active')

    def test_not_served(self):
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.SERVED_ANNOTATION: TARGET}))
        self.assert_home_refused('^not-served')


class SetHomeBarrierTests(SetHomeHarness):
    """V1: a change injected between the layer check and the barrier's own
    read refuses before the phase's effect; each with its no-change twin."""

    def test_a_head_moved_before_the_record_refuses_home_changed(self):
        token = self.planned_home()['confirm']

        def move():
            moved = dict(genesis(HOME), epoch=2, kind='set-home', planDigest='9' * 64,
                         previousDigest=self.genesis['digest'], repository=TARGET)
            moved['digest'] = home_digest(moved)
            self.update(lambda c: c['database']['home']['revisions'].append(moved))
        self.hooks['upgraded'] = move
        with self.assertRaisesRegex(rotation.Refused, '^home-changed'):
            self.run_set_home(confirm=token)
        self.assertEqual(self.head()['repository'], TARGET, 'nothing recorded over the moved head')

    def test_an_aborted_token_refuses_the_installer_run(self):
        token = self.planned_home()['confirm']
        self.hooks['identities'] = lambda: None

        def abort():
            self.update(lambda c: [plan.update(state='aborted') for plan in c['database']['home']['plans']])
        self.hooks['release'] = abort
        with self.assertRaisesRegex(rotation.Refused, 'plan-aborted'):
            self.run_set_home(confirm=token)
        self.assertEqual(self.head()['epoch'], 1)

    def moved_head(self):
        moved = dict(genesis(HOME), epoch=2, kind='set-home', planDigest='9' * 64,
                     previousDigest=self.genesis['digest'], repository=TARGET)
        moved['digest'] = home_digest(moved)
        self.update(lambda c: c['database']['home']['revisions'].append(moved))

    def assert_no_upgrade(self, pattern, hook):
        """A change injected inside the installer run before its barrier:
        refused there, before any apply (no Helm upgrade, no identities)."""
        token = self.planned_home()['confirm']
        self.hooks['before-barrier'] = hook
        configured = []
        original = rotation.Rotation.identities
        with patch.object(rotation.Rotation, 'identities', lambda gate, *a: configured.append(1) or original(gate, *a)):
            release = self.cluster()['release']
            with self.assertRaisesRegex(rotation.Refused, pattern):
                self.run_set_home(confirm=token)
        self.assertEqual(self.cluster()['release'], release, 'no Helm upgrade')
        self.assertEqual(configured, [], 'no identities configured')
        self.assertNotIn('upgrade', rotation.read_intent(self.state)['completed'])

    def test_audit_a06_an_aborted_token_refuses_before_the_installer_applies(self):
        # The in-installer barrier's own token check (the store's later
        # plan-aborted refusal would mask its loss).
        self.assert_no_upgrade('plan-aborted', lambda: self.update(
            lambda c: [plan.update(state='aborted') for plan in c['database']['home']['plans']]))

    def test_audit_a01_a_head_moved_before_the_upgrade_refuses_before_any_apply(self):
        self.assert_no_upgrade('^home-changed', self.moved_head)

    def test_audit_a45_a_lost_heartbeat_refuses_at_the_barrier(self):
        # Stopped after mark was saved: the next effectful phase's barrier
        # sees the heartbeat lost and runs nothing.
        token = self.interrupted_home('end-home-work')
        self.assertIn('mark', rotation.read_intent(self.state)['completed'])

        class Lost:
            lost = True

            def __init__(self, *args):
                pass

            def start(self):
                return self

            def stop(self):
                pass
        release = self.cluster()['release']
        intent = rotation.read_intent(self.state)
        self.context = dict(self.context, heartbeat=True)
        with patch.object(set_home, 'Heartbeat', Lost), self.assertRaisesRegex(rotation.Refused, '^marker-changed'):
            self.run_set_home(confirm=token, resume=True)
        self.assertEqual(self.cluster()['release'], release, 'no Helm upgrade')
        self.assertEqual(rotation.read_intent(self.state)['completed'], intent['completed'], 'no phase ran')

    @staticmethod
    def rescope(cluster):
        secret = cluster['secrets']['ai-sdlc-github-client']
        document = json.loads(base.base64.b64decode(secret['data']['credential.json']).decode())
        secret['data']['credential.json'] = base.b64(json.dumps(dict(document, repository=HOME), sort_keys=True))

    def test_n4_credentials_moved_inside_the_installer_run_refuses_before_any_apply(self):
        token = self.planned_home()['confirm']
        self.hooks['before-barrier'] = lambda: self.update(self.rescope)
        release = self.cluster()['release']
        with self.assertRaisesRegex(rotation.Refused, '^credentials-moved'):
            self.run_set_home(confirm=token)
        self.assertEqual(self.cluster()['release'], release, 'no upgrade past the installer barrier')

    def test_n4_credentials_moved_before_validate_refuses(self):
        token = self.interrupted_home('validate')
        self.update(self.rescope)
        with self.assertRaisesRegex(rotation.Refused, 'credentials-moved|no longer scoped'):
            self.run_set_home(confirm=token, resume=True)
        self.assertNotIn('mark', rotation.read_intent(self.state)['completed'])

    def test_n4_credentials_moved_refuses_before_the_old_homes_work_ends(self):
        # The host barrier before end-home-work (the installer's own barrier
        # comes only later, inside the installer run).
        rotation.write_state(rotation.binding_path(self.state, HOME), {'version': rotation.BINDING_VERSION, 'repository': HOME})
        self.update(lambda c: c['database']['busy'].update({HOME: {'outbox': 1}}))
        with patch.object(rotation, 'home_binding', SetHomeExitTests.fake_home_binding.__get__(self)):
            token = self.interrupted_home('mark', after=True, end_home_work=True)
            self.update(self.rescope)
            with self.assertRaisesRegex(rotation.Refused, '^credentials-moved'):
                self.run_set_home(confirm=token, resume=True, end_home_work=True)
        self.assertEqual(self.cluster()['database']['busy'].get(HOME), {'outbox': 1}, 'the old home\'s work is not ended')
        self.assertNotIn('end-home-work', rotation.read_intent(self.state)['completed'])

    def test_n4_credentials_moved_refuses(self):
        token = self.interrupted_home('mark', after=True)

        def rescope(cluster):
            secret = cluster['secrets']['ai-sdlc-github-client']
            document = json.loads(base.base64.b64decode(secret['data']['credential.json']).decode())
            secret['data']['credential.json'] = base.b64(json.dumps(dict(document, repository=HOME), sort_keys=True))
        self.update(rescope)
        with self.assertRaisesRegex(rotation.Refused, '^credentials-moved'):
            self.run_set_home(confirm=token, resume=True)

    def test_i2_verify_releases_no_hold_before_the_token_is_done(self):
        # verify_steps itself (its callers check the layers first): with the
        # token still active, nothing is unfrozen or restored.
        self.interrupted_home('record')
        intent = rotation.read_intent(self.state)
        release = self.cluster()['release']
        state = {'planDigest': intent['planDigest'], 'clusterUID': intent['plan']['clusterUID'],
                 'target': intent['plan']['target'], 'sourceHome': intent['plan']['sourceHome'],
                 'policyJSON': intent['completed']['upgrade']['policyJSON'], 'epoch': 2, 'step': 0,
                 'externalReviewJSON': (intent.get('held') or {}).get('externalReviewJSON')}
        with self.assertRaisesRegex(rotation.Refused, 'layers-disagree'):
            set_home.verify_steps(self.adapter(), state, self.context)
        self.assertEqual(self.cluster()['release'], release)

    def test_the_marker_taken_over_refuses(self):
        token = self.interrupted_home('mark', after=True)
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.HOME_PLAN_ANNOTATION: 'e' * 64}))
        with self.assertRaisesRegex(rotation.Refused, 'marker-changed'):
            self.run_set_home(confirm=token, resume=True)


class SetHomeResumeTests(SetHomeHarness):
    with_intake = True

    def test_a_crash_at_each_phase_resumes_to_the_same_end_state(self):
        for phase in set_home.PHASES:
            for after in (False, True):
                with self.subTest(phase=phase, after=after):
                    self.setUp()
                    token = self.interrupted_home(phase, after=after)
                    result = self.run_set_home(confirm=token, resume=True)
                    self.assert_home_set(result)

    def test_audit_a43_a_resume_with_other_inputs_is_refused_and_changes_nothing(self):
        token = self.interrupted_home('mark', after=True)
        with self.assertRaisesRegex(rotation.Refused, 'same inputs'):
            self.unchanged_by(lambda: self.run_set_home(confirm=token, resume=True, end_home_work=True))
        self.config = dict(self.config, reason='another configuration')
        with self.assertRaisesRegex(rotation.Refused, 'same inputs'):
            self.unchanged_by(lambda: self.run_set_home(confirm=token, resume=True))

    def test_a_crash_after_the_marker_removal_before_its_save_resumes(self):
        # CodeRabbit on #1820: verifyStep 4 saved, the marker removed, the
        # process gone before step 5 was saved.
        token = self.planned_home()['confirm']
        original = set_home.remove_marker

        def removed_then_crash(adapter, plan_digest):
            original(adapter, plan_digest)
            if rotation.read_intent(self.state).get('verifyStep') == 4:
                raise Crash('after the marker removal')
        with patch.object(set_home, 'remove_marker', removed_then_crash), self.assertRaises(Crash):
            self.run_set_home(confirm=token)
        self.assertEqual(rotation.read_intent(self.state)['verifyStep'], 4)
        self.assert_home_set(self.run_set_home(confirm=token, resume=True))

    def test_a_crash_between_the_intake_batches_is_rolled_back_by_label(self):
        token = self.planned_home()['confirm']

        def crash():
            raise Crash('between batches')
        self.hooks['between-batches'] = crash
        with self.assertRaises(Crash):
            self.run_set_home(confirm=token)
        self.hooks.pop('between-batches')
        self.closing_home('rollback', token)
        self.assertFalse(self.cluster().get('namespaces', {}).get(INTAKE_NS, {}).get('cronjob'))


class SetHomeExitTests(SetHomeHarness):
    """Every exit writes exactly one terminal state (I5); a second
    invocation is a no-op refusal."""
    with_intake = True

    def test_abandon_before_and_after_mark(self):
        for phase in ('validate', 'snapshot', 'mark'):
            with self.subTest(phase=phase):
                self.setUp()
                token = self.interrupted_home(phase, after=True)
                result = self.closing_home('abandon', token)
                self.assertTrue(result['abandoned'])
                self.assertEqual(len(self.closed_records()), 1)
                plans = self.cluster()['database']['home']['plans']
                self.assertTrue(all(plan['state'] == 'aborted' for plan in plans))
                self.assertFalse(set(rotation.HOME_ANNOTATIONS)
                                 & set(self.cluster()['configmaps'][AUTHORITY]['metadata']['annotations']))
                with self.assertRaisesRegex(rotation.Refused, 'No interrupted repository set-home'):
                    self.closing_home('abandon', token)
                self.assertEqual(len(self.closed_records()), 1)

    def test_c1_abandon_is_refused_after_end_home_work(self):
        rotation.write_state(rotation.binding_path(self.state, HOME), self.home_binding_document())
        # Queued generations: the old home's disconnect stops them.
        self.update(lambda c: c['database']['busy'].update({HOME: {'outbox': 1}}))
        with patch.object(rotation, 'home_binding', self.fake_home_binding):
            token = self.interrupted_home('end-home-work', after=True, end_home_work=True)
            before = self.cluster()
            with self.assertRaisesRegex(rotation.Refused, '^use-rollback'):
                self.closing_home('abandon', token)
            self.assertEqual(self.cluster()['database']['home'], before['database']['home'], 'nothing written')
            result = self.closing_home('rollback', token)
        self.assertTrue(result['rolledBack'])
        record = rotation.read_state(self.state / set_home.CLOSED / self.closed_records()[0])
        self.assertEqual(record['rolledBack']['homeWorkEnded']['repository'], HOME)
        self.assertEqual(len(self.closed_records()), 1)

    def home_binding_document(self):
        return {'version': rotation.BINDING_VERSION, 'repository': HOME}

    def fake_home_binding(self, adapter, home, uid, running=False):
        live = base.policy(HOME)
        return None, {'authority': {'policyJSON': json.dumps(live, sort_keys=True), 'projectSHA256': live['projectSHA256']},
                      'intake': {'configJSON': base.intake_config(HOME)}}, None

    def test_rollback_after_the_upgrade_returns_the_snapshot_and_deletes_the_journaled_objects(self):
        before = self.cluster()['release']
        token = self.interrupted_home('upgrade', after=True)
        self.assertTrue(self.cluster()['namespaces'][INTAKE_NS]['cronjob'])
        result = self.closing_home('rollback', token)
        self.assertTrue(result['rolledBack'])
        after = self.cluster()
        self.assertEqual(after['release'], before, 'I4: exactly the snapshot values')
        self.assertFalse(any(after.get('namespaces', {}).get(INTAKE_NS, {}).values()), 'I4: no journaled object left')
        # The namespace this run created is kept and reported (its deletion
        # would cascade to whatever else it holds).
        self.assertIn(INTAKE_NS, after.get('namespaceObjects', {}))
        self.assertEqual(result['namespaceKept']['name'], INTAKE_NS)
        self.assertIn('kubectl delete namespace ' + INTAKE_NS, result['namespaceKept']['manual'])
        record = rotation.read_state(self.state / set_home.CLOSED / self.closed_records()[0])
        self.assertEqual(record['rolledBack']['namespaceKept']['name'], INTAKE_NS)
        self.assertEqual(self.head()['epoch'], 1)
        self.assertEqual([plan['state'] for plan in after['database']['home']['plans']], ['aborted'])
        self.assertEqual(len(self.closed_records()), 1)
        # Every delete carried the UID precondition (the fake refuses another UID).
        self.assertTrue(after['deletes'])

    def operator_secret(self):
        # An operator's own, unlabelled object added after the run created
        # the namespace (a scoped Secret, N3).
        self.update(lambda c: c['namespaces'][INTAKE_NS].setdefault('secret', {}).update(
            {'operator-own': {'metadata': {'name': 'operator-own', 'uid': 'operator-uid'}}}))

    def test_t2_rollback_never_cascades_to_an_operator_object_in_the_created_namespace(self):
        token = self.interrupted_home('upgrade', after=True)
        self.operator_secret()
        result = self.closing_home('rollback', token)
        self.assertIn('operator-own', self.cluster()['namespaces'][INTAKE_NS]['secret'])
        self.assertNotIn('/api/v1/namespaces/' + INTAKE_NS, self.cluster()['deletes'])
        self.assertEqual(result['namespaceKept']['name'], INTAKE_NS)

    def test_c5_rollback_keeps_a_namespace_this_run_did_not_create(self):
        self.update(lambda c: c.setdefault('namespaceObjects', {}).update(
            {INTAKE_NS: {'metadata': {'name': INTAKE_NS, 'uid': 'pre-existing'}}}))
        token = self.interrupted_home('upgrade', after=True)
        self.closing_home('rollback', token)
        self.assertIn(INTAKE_NS, self.cluster()['namespaceObjects'])

    def test_c5_a_labelled_namespace_this_run_did_not_create_is_kept(self):
        # A namespace that existed before carries this plan's label (copied
        # or forged): only the journal proves creation, so it stays.
        token = self.planned_home()['confirm']
        label = set_home.label_of(token)
        self.update(lambda c: c.setdefault('namespaceObjects', {}).update(
            {INTAKE_NS: {'metadata': {'name': INTAKE_NS, 'uid': 'pre-existing',
                                      'labels': {intake_install.HOME_PLAN_LABEL: label}}}}))
        with self.crash_home('upgrade', True), self.assertRaises(Crash):
            self.run_set_home(confirm=token)
        self.closing_home('rollback', token)
        self.assertIn(INTAKE_NS, self.cluster()['namespaceObjects'])

    def test_i4_a_journaled_object_that_lost_its_label_is_still_deleted(self):
        token = self.interrupted_home('upgrade', after=True)
        self.update(lambda c: c['namespaces'][INTAKE_NS]['cronjob'][set_home.INTAKE_CRONJOB]['metadata'].update(labels={}))
        self.closing_home('rollback', token)
        self.assertFalse(self.cluster().get('namespaces', {}).get(INTAKE_NS, {}).get('cronjob'))

    def test_c5_a_journaled_object_replaced_by_another_uid_is_never_deleted(self):
        token = self.interrupted_home('upgrade', after=True)
        self.update(lambda c: c['namespaces'][INTAKE_NS]['cronjob'][set_home.INTAKE_CRONJOB]['metadata'].update(
            uid='someone-else', labels={}))
        with self.assertRaisesRegex(rotation.Refused, 'UID precondition'):
            self.closing_home('rollback', token)
        self.assertIn(set_home.INTAKE_CRONJOB, self.cluster()['namespaces'][INTAKE_NS]['cronjob'])

    def test_a_rollback_never_applies_its_snapshot_once_closed_elsewhere(self):
        # CodeRabbit on #1820: another workstation cleared the marker
        # (token aborted, marker gone) and a later operation changed the
        # release; this intent's rollback leaves the runtime alone.
        token = self.interrupted_home('upgrade', after=True)
        self.update(lambda c: [plan.update(state='aborted') for plan in c['database']['home']['plans']])
        self.update(lambda c: [c['configmaps'][AUTHORITY]['metadata']['annotations'].pop(k, None)
                               for k in rotation.HOME_ANNOTATIONS])
        values = rotation.helm_values(self.adapter())
        values['runtime']['later'] = 'operation'
        rotation.apply_values(self.adapter(), values)
        release = self.cluster()['release']
        result = self.closing_home('rollback', token)
        self.assertTrue(result['runtimeUntouched'])
        self.assertEqual(self.cluster()['release'], release)
        self.assertEqual(len(self.closed_records()), 1)
        self.assertIsNone(rotation.read_intent(self.state))

    def test_rollback_is_refused_after_the_record(self):
        token = self.interrupted_home('record', after=True)
        with self.assertRaisesRegex(rotation.Refused, 'plan-done'):
            self.closing_home('rollback', token)
        self.assert_home_set(self.run_set_home(confirm=token, resume=True))

    def test_recover_finishes_a_recorded_set_home_whose_intent_is_lost(self):
        token = self.interrupted_home('record', after=True)
        (self.state / rotation.INTENT).unlink()
        with self.assertRaisesRegex(rotation.Refused, 'home-cache-disagrees.*--recover'):
            self.planned_home()
        result = self.closing_home('recover', token)
        self.assertTrue(result['recovered'])
        self.assertEqual(rotation.read_state(self.state / rotation.HOME)['epoch'], 2)
        self.assertFalse(set(rotation.HOME_ANNOTATIONS)
                         & set(self.cluster()['configmaps'][AUTHORITY]['metadata']['annotations']))
        self.assertEqual(len(self.closed_records()), 1)
        # CodeRabbit on #1820: the history records the move, so the delivery
        # gate counts the earlier records (naming HOME) no longer.
        rotation.write_state(self.state / rotation.HISTORY / ('0' * 64 + '.json'),
                             {'planDigest': '0' * 64, 'phase': rotation.DONE, 'finishedAt': '2026-01-01T00:00:00Z',
                              'plan': {'home': HOME, 'target': TARGET, 'source': {'repository': HOME}}})
        history = rotation.read_state(self.state / rotation.HISTORY / (token + '.json'))
        self.assertEqual(rotation.record_kind(history), 'set-home')
        rotation.delivery_gate(self.state, SimpleNamespace(command='local', delivery=True, repository=OTHER), None,
                               self.reader(), UID)
        with self.assertRaisesRegex(rotation.Refused, 'plan-'):
            self.closing_home('recover', 'f' * 64)

    def test_audit_a11_abandon_after_the_upgrade_is_refused_and_changes_nothing(self):
        token = self.interrupted_home('upgrade', after=True)
        with self.assertRaisesRegex(rotation.Refused, '^use-rollback'):
            self.unchanged_by(lambda: self.closing_home('abandon', token))

    def test_audit_a38_a_closed_token_is_never_offered_again(self):
        first = self.interrupted_home('mark', after=True)
        self.closing_home('abandon', first)
        again = self.planned_home()
        self.assertNotEqual(again['confirm'], first)
        self.assertEqual(again['plan']['attempt'], 1)
        with self.assertRaisesRegex(rotation.Refused, 'does not match'):
            self.unchanged_by(lambda: self.run_set_home(confirm=first))

    def lost_after_record(self):
        token = self.interrupted_home('record', after=True)
        (self.state / rotation.INTENT).unlink()
        return token

    def test_audit_a23_to_a26_every_recover_refusal_changes_nothing(self):
        cases = {
            '^credentials-moved': lambda: self.update(SetHomeBarrierTests.rescope),
            '^layers-disagree': lambda: self.update(lambda c: c['configmaps'][AUTHORITY]['data'].update(
                {'policy.json': json.dumps(dict(json.loads(c['configmaps'][AUTHORITY]['data']['policy.json']),
                                                repository=HOME), sort_keys=True)})),
            '^configuration-repository': lambda: setattr(self, 'config', dict(self.config, repository=HOME)),
            '^marker-changed': lambda: self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
                {rotation.HOME_PLAN_ANNOTATION: 'e' * 64})),
        }
        for pattern, change in cases.items():
            with self.subTest(refusal=pattern):
                self.setUp()
                token = self.lost_after_record()
                change()
                with self.assertRaisesRegex(rotation.Refused, pattern):
                    self.unchanged_by(lambda: self.closing_home('recover', token))

    def test_recover_after_the_set_home_finished_writes_nothing(self):
        # CodeRabbit and the audit of #1820: a recover of a finished
        # set-home (marker gone, cache at the head) writes nothing: no
        # history, served or closed record, no runtime change.
        result = self.run_set_home(confirm=self.planned_home()['confirm'])
        path = self.state / rotation.HISTORY / (result['planDigest'] + '.json')
        self.assertIn('intakeJournal', rotation.read_state(path))
        again = self.unchanged_by(lambda: self.closing_home('recover', result['planDigest']))
        self.assertEqual((again['recovered'], again['already']), (False, True))

    def test_recover_refuses_other_home_only_options(self):
        # The external review policy is rendered from the configuration:
        # its home-only options must be the ones the head recorded.
        token = self.interrupted_home('record', after=True)
        (self.state / rotation.INTENT).unlink()
        self.context = dict(self.context)
        with patch.object(home_chain, 'home_options_digest', return_value='e' * 64):
            with self.assertRaisesRegex(rotation.Refused, '^configuration-repository'):
                self.unchanged_by(lambda: self.closing_home('recover', token))

    def test_recover_refuses_an_active_plan(self):
        token = self.interrupted_home('upgrade', after=True)
        (self.state / rotation.INTENT).unlink()
        with self.assertRaisesRegex(rotation.Refused, 'plan-active'):
            self.closing_home('recover', token)


class SetHomeRecoverBoundTests(SetHomeHarness):
    """The audit of #1820 (P1): --recover finishes a set-home only on a bound
    installation whose newest connection record is the plan's (without the
    intake: a disconnect refuses while it is installed)."""

    def test_audit_p1_recover_never_reserves_a_disconnected_installation(self):
        # The audit of #1820 (P1): set-home D finished, then B disconnected
        # (unbound, the parked record kept for connect --restore); a recover
        # of D is refused and changes nothing (no unfreeze, no intake resume,
        # no bound served record).
        result = self.run_set_home(confirm=self.planned_home()['confirm'])
        self.confirmed(end_home_work=True)
        annotations = self.cluster()['configmaps'][AUTHORITY]['metadata']['annotations']
        self.assertEqual(annotations.get(rotation.BINDING_STATE_ANNOTATION), 'unbound')
        with self.assertRaisesRegex(rotation.Refused, '^not-bound'):
            self.unchanged_by(lambda: self.closing_home('recover', result['planDigest']))
        live = json.loads(self.cluster()['configmaps'][AUTHORITY]['data']['policy.json'])
        self.assertIs(live['freeze'], True)
        self.assertEqual(rotation.read_state(self.state / rotation.SERVED)['state'], 'unbound')

    def test_audit_p1_recover_refuses_once_a_newer_connection_record_serves(self):
        # Bound, but the newest connected record is not the one the plan
        # recorded (a later connect): refused, nothing written.
        token = self.interrupted_home('record', after=True)
        (self.state / rotation.INTENT).unlink()
        self.update(lambda c: [plan.update(connectionID='999999') for plan in c['database']['home']['plans']])
        with self.assertRaisesRegex(rotation.Refused, '^not-served'):
            self.unchanged_by(lambda: self.closing_home('recover', token))


    def newer_connection(self):
        """A later operation (another workstation) served another row."""
        def add(cluster):
            row = dict(cluster['database']['connections'][-1], repository=TARGET, state='connected')
            row.pop('id', None)
            cluster['database']['connections'].append(row)
        self.update(add)

    def test_a_done_intent_closes_without_replacing_a_later_served_record(self):
        # CodeRabbit on #1820: the intent saved at done (the process gone
        # before its local close) is resumed after another operation served
        # another row: closed, its history written, the served record left.
        token = self.planned_home()['confirm']
        with patch.object(set_home, 'finish', side_effect=Crash('before the close')), self.assertRaises(Crash):
            self.run_set_home(confirm=token)
        self.assertEqual(rotation.read_intent(self.state)['phase'], rotation.DONE)
        served = (self.state / rotation.SERVED).read_bytes()
        self.newer_connection()
        result = self.run_set_home(confirm=token, resume=True)
        self.assertIn('servedUntouched', result)
        self.assertEqual((self.state / rotation.SERVED).read_bytes(), served)
        self.assertTrue((self.state / rotation.HISTORY / (token + '.json')).exists())
        self.assertIsNone(rotation.read_intent(self.state))

    def test_a_done_intent_still_served_writes_its_served_record(self):
        token = self.planned_home()['confirm']
        with patch.object(set_home, 'finish', side_effect=Crash('before the close')), self.assertRaises(Crash):
            self.run_set_home(confirm=token)
        result = self.run_set_home(confirm=token, resume=True)
        self.assertNotIn('servedUntouched', result)
        self.assertEqual(rotation.read_state(self.state / rotation.SERVED)['planDigest'], token)

    def test_a_done_intent_closes_after_a_later_disconnect_or_connect(self):
        # CodeRabbit on #1820: the done intent's close admits a later
        # operation's binding-state annotation or connect marker (it would
        # otherwise stay on disk forever) and leaves the served record.
        for annotation in (rotation.BINDING_STATE_ANNOTATION, rotation.CONNECT_PLAN_ANNOTATION):
            with self.subTest(annotation=annotation):
                self.setUp()
                token = self.planned_home()['confirm']
                with patch.object(set_home, 'finish', side_effect=Crash('before the close')), self.assertRaises(Crash):
                    self.run_set_home(confirm=token)
                served = (self.state / rotation.SERVED).read_bytes()
                values = ({annotation: 'unbound'} if annotation == rotation.BINDING_STATE_ANNOTATION
                          else {annotation: 'f' * 64, rotation.CONNECT_TARGET_ANNOTATION: OTHER})
                self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(values))
                result = self.run_set_home(confirm=token, resume=True)
                self.assertIn('servedUntouched', result)
                self.assertEqual((self.state / rotation.SERVED).read_bytes(), served)
                self.assertIsNone(rotation.read_intent(self.state))

    def test_recover_retried_after_a_crash_before_the_served_record_writes_it(self):
        # CodeRabbit on #1820: recover wrote the history record, then the
        # process stopped before the served record; the retry completes it
        # instead of answering already.
        token = self.interrupted_home('record', after=True)
        (self.state / rotation.INTENT).unlink()
        with patch.object(rotation, 'write_served', side_effect=Crash('before the served record')), \
                self.assertRaises(Crash):
            self.closing_home('recover', token)
        self.assertTrue((self.state / rotation.HISTORY / (token + '.json')).exists())
        self.assertNotEqual((rotation.served_record(self.state) or {}).get('planDigest'), token)
        again = self.closing_home('recover', token)
        self.assertTrue(again['recovered'])
        self.assertEqual(rotation.served_record(self.state)['planDigest'], token)

    def test_the_collision_inventory_keeps_the_previous_and_moved_home_bindings(self):
        # CodeRabbit on #1820: a set-home installs B and makes it the home,
        # so neither the installed manifest nor the home binding names the
        # old home A; A's binding (when a rotation recorded one) and every
        # binding a set-home moved to BINDINGS/epoch-<e>/ stay in the
        # inventory. A genesis home without a binding needs none.
        manifest = {'repository': HOME, 'delivery': {'modules': [{'name': 'villains', 'deployment': 'villains',
                                                                  'nodePort': 30080}]}}
        binding = {'version': rotation.BINDING_VERSION, 'repository': HOME, 'clusterUID': UID,
                   'project': {'manifestJSON': json.dumps(manifest),
                               'manifestSHA256': rotation.text_digest(json.dumps(manifest))}}
        installed = {'project': {'manifestJSON': json.dumps({'repository': OTHER})}}
        clash = {'repository': OTHER, 'delivery': {'modules': [{'name': 'villains', 'deployment': 'other',
                                                                'nodePort': 30081}]}}
        distinct = {'repository': OTHER, 'delivery': {'modules': [{'name': 'heroes', 'deployment': 'heroes',
                                                                   'nodePort': 30082}]}}

        def names(*previous):
            return [name for name, _ in rotation.delivered_manifests(self.adapter(), UID, OTHER, previous)]

        with patch.object(rotation, 'helm_values', return_value=installed):
            self.assertEqual(names(HOME), [OTHER.lower()])
            rotation.write_state(rotation.binding_path(self.state, HOME), binding)
            with patch.object(rotation, 'home_binding', return_value=(None, binding, None)) as read:
                self.assertEqual(names(HOME), [OTHER.lower(), HOME.lower()])
                self.assertEqual(read.call_args.args[1], HOME)
                self.assertEqual(names(), [OTHER.lower()])
                with self.assertRaisesRegex(rotation.AllowlistRefused, 'module villains that ' + HOME.lower()):
                    rotation.refuse_delivery_collisions(self.adapter(), UID, clash, OTHER, OTHER, (HOME,))
                rotation.refuse_delivery_collisions(self.adapter(), UID, distinct, OTHER, OTHER, (HOME,))
            # Present but not the one a rotation recorded: refused, never
            # read unverified.
            with self.assertRaisesRegex(rotation.Refused, 'does not match the rotation that recorded it'):
                names(HOME)
            path = rotation.binding_path(self.state, HOME)
            path.unlink()
            # Missing, while an archived rotation recorded it and no set-home
            # moved it aside: refused, never skipped.
            rotation.write_state(self.state / rotation.HISTORY / ('b' * 64 + '.json'), {
                'version': rotation.VERSION, 'planDigest': 'b' * 64, 'phase': rotation.DONE,
                'finishedAt': '2026-12-01T00:00:00Z', 'plan': {'source': {'repository': HOME}, 'target': OTHER},
                'completed': {'snapshot': {'path': str(path), 'sha256': rotation.digest(binding)}}})
            with self.assertRaisesRegex(rotation.AllowlistRefused, 'previous home ' + HOME + ' is missing'):
                names(HOME)
            moved = self.state / rotation.BINDINGS / 'epoch-2' / path.name
            rotation.write_state(moved, binding)
            self.assertEqual(names(HOME), [OTHER.lower(), HOME.lower()])
            self.assertEqual(names(), [OTHER.lower(), HOME.lower()])
            with self.assertRaisesRegex(rotation.AllowlistRefused, 'module villains'):
                rotation.refuse_delivery_collisions(self.adapter(), UID, clash, OTHER, OTHER)
            # Another (recreated) cluster's binding: its production does not
            # run here.
            rotation.write_state(moved, dict(binding, clusterUID='another-cluster'))
            self.assertEqual(names(), [OTHER.lower()])
            # CodeRabbit on #1820: a readable but edited moved binding (its
            # manifest emptied, with or without its digest) is not the one a
            # rotation recorded: refused, never read as no modules.
            emptied = dict(binding['project'], manifestJSON='{}')
            for broken in ({'version': 'x'}, dict(binding, version='x'), dict(binding, clusterUID=''),
                           dict(binding, project={}), dict(binding, project=emptied),
                           dict(binding, project=dict(emptied, manifestSHA256=rotation.text_digest('{}')))):
                rotation.write_state(moved, broken)
                with self.assertRaisesRegex(rotation.AllowlistRefused, 'epoch-2/' + path.name + '.*delivery-collision'):
                    names()

    def test_a_delivering_set_home_checks_the_home_it_leaves(self):
        # CodeRabbit on #1820: the plan's collision check names the home it
        # leaves, whose production keeps running.
        with patch.object(rotation.install_rotation, 'DELIVERY_FLAGS', ('--repository',)), \
                patch.object(rotation, 'refuse_delivery_scope'), \
                patch.object(rotation, 'refuse_delivery_collisions') as check:
            self.planned_home()
        check.assert_called_once()
        self.assertEqual([left.lower() for left in check.call_args.args[5]], [HOME.lower()])

    def test_a_crash_after_the_marker_removal_then_a_later_disconnect_still_closes(self):
        # Delta re-audit of #1820 (P2): verify's step 4 saved, the marker
        # removed, the process gone before step 5; another workstation then
        # disconnects or connects. The resume closes the set-home (nothing
        # left changes what that operation owns) and leaves its served
        # record; with the marker still present it refuses as before.
        for annotation in (rotation.BINDING_STATE_ANNOTATION, rotation.CONNECT_PLAN_ANNOTATION):
            with self.subTest(annotation=annotation):
                self.setUp()
                token = self.planned_home()['confirm']
                original = set_home.remove_marker

                def removed_then_crash(adapter, plan_digest):
                    original(adapter, plan_digest)
                    raise Crash('after the marker removal')
                with patch.object(set_home, 'remove_marker', removed_then_crash), self.assertRaises(Crash):
                    self.run_set_home(confirm=token)
                self.assertEqual(rotation.read_intent(self.state)['verifyStep'], 4)
                served = (self.state / rotation.SERVED).read_bytes()
                values = ({annotation: 'unbound'} if annotation == rotation.BINDING_STATE_ANNOTATION
                          else {annotation: 'f' * 64, rotation.CONNECT_TARGET_ANNOTATION: OTHER})
                self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(values))
                result = self.run_set_home(confirm=token, resume=True)
                self.assertIn('servedUntouched', result)
                self.assertEqual((self.state / rotation.SERVED).read_bytes(), served)
                self.assertIsNone(rotation.read_intent(self.state))
                self.assertTrue((self.state / rotation.HISTORY / (token + '.json')).exists())

    def test_a_later_disconnect_before_the_marker_removal_still_refuses_the_resume(self):
        token = self.planned_home()['confirm']
        with patch.object(set_home, 'remove_marker', side_effect=Crash('before the marker removal')), \
                self.assertRaises(Crash):
            self.run_set_home(confirm=token)
        self.assertEqual(rotation.read_intent(self.state)['verifyStep'], 4)
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.BINDING_STATE_ANNOTATION: 'unbound'}))
        with self.assertRaisesRegex(rotation.Refused, '^layers-disagree'):
            self.unchanged_by(lambda: self.run_set_home(confirm=token, resume=True))

    def later_rotation(self, token, served_uid=UID, **plan):
        """A rotation archived done after the set-home, planned under its
        home (OTHER) and ending there, its served record written (a
        rotation away and back writes no connection row)."""
        later = 'a' * 64
        own = rotation.read_state(self.state / rotation.HISTORY / (token + '.json')) or {}
        rotation.write_state(self.state / rotation.HISTORY / (later + '.json'), {
            'version': rotation.VERSION, 'planDigest': later, 'phase': rotation.DONE,
            # The same second as the set-home's (or earlier: a recover
            # writes its history record later): the order is not by clock.
            'finishedAt': own.get('finishedAt', '2026-12-01T00:00:00Z'),
            'plan': dict({'source': {'repository': 'os-santiago/c'}, 'home': OTHER, 'target': OTHER, 'clusterUID': UID},
                         **plan)})
        rotation.write_served(self.state, OTHER, later, served_uid)
        return later

    def test_recover_after_a_later_rotation_rewrote_the_served_record_writes_nothing(self):
        # Delta re-audits of #1820 (LOW-1, LOW-B): a rotation home -> C ->
        # home after the set-home writes no connection row but rewrites the
        # served record with its own digest; a recover of the finished
        # set-home is already finished, also in the same second. Ordered
        # causally: the rotation was planned under the home this set-home
        # recorded.
        token = self.run_set_home(confirm=self.planned_home()['confirm'])['planDigest']
        later = self.later_rotation(token)
        again = self.unchanged_by(lambda: self.closing_home('recover', token))
        self.assertTrue(again['already'])
        history = self.state / rotation.HISTORY
        self.assertTrue(set_home.served_since(history, token, token, OTHER.lower(), UID))
        self.assertTrue(set_home.served_since(history, token, later, OTHER.lower(), UID))
        self.assertFalse(set_home.served_since(history, token, 'd' * 64, OTHER.lower(), UID))
        for name, change in (('planned under the old home', {'home': HOME}), ('ends elsewhere', {'target': HOME}),
                             ('not a rotation', {'operation': 'connect'}),
                             ('of another cluster', {'clusterUID': 'old-cluster-uid'})):
            with self.subTest(name):
                self.later_rotation(token, **change)
                self.assertFalse(set_home.served_since(history, token, later, OTHER.lower(), UID))
        self.later_rotation(token)
        record = rotation.read_state(history / (later + '.json'))
        rotation.write_state(history / (later + '.json'), dict(record, phase='verify'))
        self.assertFalse(set_home.served_since(history, token, later, OTHER.lower(), UID))

    def test_recover_after_the_intent_was_lost_keeps_a_later_rotations_served_record(self):
        # Delta re-audit of #1820 (LOW-B): verify finished on the cluster,
        # the intent lost, a rotation under the new home ran, then recover
        # writes the set-home's history record (later than the rotation's):
        # the rotation's served record is kept, and a repeat is already.
        token = self.interrupted_home('verify', after=True)
        (self.state / rotation.INTENT).unlink()
        later = self.later_rotation(token)
        result = self.closing_home('recover', token)
        self.assertTrue(result['recovered'])
        self.assertIn('servedUntouched', result)
        self.assertEqual(rotation.served_record(self.state)['planDigest'], later)
        self.assertTrue((self.state / rotation.HISTORY / (token + '.json')).exists())
        self.assertTrue(self.unchanged_by(lambda: self.closing_home('recover', token))['already'])

    def test_recover_never_keeps_or_accepts_a_recreated_clusters_served_record(self):
        # Third delta re-audit of #1820 (LOW-E): state kept from a recreated
        # cluster (its served record and a matching rotation record) is
        # stale: recover rewrites this cluster's served record, in the keep
        # path (history absent) and in the already path (history present).
        for history_kept in (False, True):
            for foreign in ('record', 'rotation'):
                with self.subTest(history_kept=history_kept, foreign=foreign):
                    self.setUp()
                    token = self.run_set_home(confirm=self.planned_home()['confirm'])['planDigest']
                    if not history_kept:
                        (self.state / rotation.HISTORY / (token + '.json')).unlink()
                    if foreign == 'record':
                        self.later_rotation(token, served_uid='old-cluster-uid', clusterUID='old-cluster-uid')
                    else:
                        self.later_rotation(token, clusterUID='old-cluster-uid')
                    result = self.closing_home('recover', token)
                    self.assertTrue(result['recovered'])
                    self.assertNotIn('servedUntouched', result)
                    served = rotation.served_record(self.state)
                    self.assertEqual((served['planDigest'], served['clusterUID']), (token, UID))
                    self.assertEqual(rotation.served_repository(self.state).lower(), OTHER.lower())

    def test_a_resumed_installer_run_refuses_changed_home_option_files(self):
        # CodeRabbit on #1820: after validate, an edited intake policy file
        # changes neither the configuration nor the variant document, but
        # the installer would apply its new content while record registers
        # the plan's optionsDigest: the resume hashes the files again first.
        token = self.interrupted_home('identities')
        with patch.object(home_chain, 'home_options_digest', return_value='0' * 64), \
                self.assertRaisesRegex(rotation.Refused, r'or a file they name\) changed since the plan'):
            self.unchanged_by(lambda: self.run_set_home(confirm=token, resume=True))
        self.assert_home_set(self.run_set_home(confirm=token, resume=True))

    def test_a_crash_after_the_marker_removal_then_a_later_set_home_elsewhere_still_closes(self):
        # Delta re-audit of #1820 (LOW-A): verify's step 4 saved, the marker
        # removed, the process gone; another workstation then connects and
        # records a later set-home (the head moves past this plan). The
        # resume closes on the token done and the head the cache recorded.
        token = self.planned_home()['confirm']
        original = set_home.remove_marker

        def removed_then_crash(adapter, plan_digest):
            original(adapter, plan_digest)
            raise Crash('after the marker removal')
        with patch.object(set_home, 'remove_marker', removed_then_crash), self.assertRaises(Crash):
            self.run_set_home(confirm=token)
        epoch = rotation.read_intent(self.state)['completed']['record']['epoch']
        cache = (self.state / rotation.HOME).read_bytes()
        self.later_set_home()
        self.newer_connection()
        result = self.run_set_home(confirm=token, resume=True)
        self.assertEqual(result['epoch'], epoch)
        self.assertIn('servedUntouched', result)
        self.assertIsNone(rotation.read_intent(self.state))
        self.assertEqual((self.state / rotation.HOME).read_bytes(), cache)

    def test_a_later_head_before_the_marker_removal_or_a_changed_cache_still_refuses(self):
        token = self.planned_home()['confirm']
        with patch.object(set_home, 'remove_marker', side_effect=Crash('before the marker removal')), \
                self.assertRaises(Crash):
            self.run_set_home(confirm=token)
        self.later_set_home()
        with self.assertRaisesRegex(rotation.Refused, '^layers-disagree.*home\'s head'):
            self.unchanged_by(lambda: self.run_set_home(confirm=token, resume=True))
        intent = rotation.read_intent(self.state)
        state = {'planDigest': token, 'target': intent['plan']['target'], 'epoch': intent['completed']['record']['epoch']}
        self.assertEqual(set_home.closed_on_cluster(self.adapter(), state)['head']['epoch'], state['epoch'])
        for name, change in (('epoch', dict(state, epoch=state['epoch'] + 1)), ('target', dict(state, target=HOME)),
                             ('token', dict(state, planDigest='e' * 64))):
            with self.subTest(name), self.assertRaisesRegex(rotation.Refused, '^layers-disagree'):
                set_home.closed_on_cluster(self.adapter(), change)
        # The plan row's epoch too (the cache alone could be rewritten).
        self.update(lambda c: [plan.update(homeEpoch=plan['homeEpoch'] + 1)
                               for plan in c['database']['home']['plans'] if plan['planDigest'] == token])
        with self.assertRaisesRegex(rotation.Refused, '^layers-disagree.*at its epoch'):
            set_home.closed_on_cluster(self.adapter(), state)

    def later_set_home(self):
        def later(cluster):
            home = cluster['database']['home']
            head = home['revisions'][-1]
            revision = dict(head, epoch=head['epoch'] + 1, repository='os-santiago/later', planDigest='c' * 64,
                            previousDigest=head['digest'], at='2026-12-28T00:00:00Z')
            revision.pop('digest')
            revision['digest'] = home_digest(revision)
            home['revisions'].append(revision)
            home['plans'].append(dict(home['plans'][-1], planDigest='c' * 64, state='done', epoch=revision['epoch']))
        self.update(later)

    def test_recover_rewrites_a_served_record_of_another_repository(self):
        # Delta re-audit of #1820 (X24): this plan's digest on a served
        # record of another repository is not finished.
        result = self.run_set_home(confirm=self.planned_home()['confirm'])
        token = result['planDigest']
        rotation.write_served(self.state, HOME, token, UID)
        again = self.closing_home('recover', token)
        self.assertTrue(again['recovered'])
        self.assertEqual(rotation.served_record(self.state)['repository'].lower(), OTHER.lower())

    def test_recover_refuses_once_a_connect_marker_holds_the_installation(self):
        # Delta re-audit of #1820 (X4): a connect marker alone refuses.
        result = self.run_set_home(confirm=self.planned_home()['confirm'])
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.CONNECT_PLAN_ANNOTATION: 'f' * 64, rotation.CONNECT_TARGET_ANNOTATION: OTHER}))
        with self.assertRaisesRegex(rotation.Refused, '^not-bound'):
            self.unchanged_by(lambda: self.closing_home('recover', result['planDigest']))

    def test_recover_completes_a_lost_local_close_without_runtime_changes(self):
        # CodeRabbit on #1820: verify finished (marker gone, cache at the
        # head) but the local close did not: recover writes the history
        # record and changes nothing in the cluster.
        result = self.run_set_home(confirm=self.planned_home()['confirm'])
        digest = result['planDigest']
        (self.state / rotation.HISTORY / (digest + '.json')).unlink()
        cluster = self.cluster()
        recovered = self.closing_home('recover', digest)
        self.assertTrue(recovered['recovered'])
        after = self.cluster()
        for document in (cluster, after):
            document['log'] = []
        self.assertEqual(after, cluster, 'no runtime change')
        history = rotation.read_state(self.state / rotation.HISTORY / (digest + '.json'))
        self.assertTrue(history['recovered'])
        self.assertTrue(history['completed']['verify']['runtimeUntouched'])
        # The delivery gate counts the move again.
        self.assertEqual(rotation.record_kind(history), 'set-home')

    def test_the_delivery_gate_reads_the_chain_once_a_runtime_exists(self):
        # CodeRabbit on #1820: the home moved to OTHER, then the local files
        # lost (home, intent, history, served); a local --delivery run for
        # HOME is refused from the chain head, not admitted as a first
        # deployment. With no runtime (no authority ConfigMap) the first
        # deployment's exception still applies.
        import install_repository_allowlist  # noqa: F401
        self.homed()
        import shutil
        for name in (rotation.HOME, rotation.INTENT, rotation.SERVED):
            (self.state / name).unlink(missing_ok=True)
        shutil.rmtree(self.state / rotation.HISTORY, ignore_errors=True)
        args = SimpleNamespace(command='local', delivery=True, repository=HOME)
        live = self.cluster()['configmaps'][AUTHORITY]
        with self.assertRaisesRegex(rotation.Refused, 'not the home repository'):
            rotation.delivery_gate(self.state, args, None, self.reader(), UID, None, live)
        rotation.delivery_gate(self.state, args, None, self.reader(), UID, None, None)


class SetHomeClearMarkerTests(SetHomeHarness):
    """--clear-marker: the C2 order (watch, content, deletions, abort,
    marker), the N1 reference (the token's connection row), N2/N2a."""
    with_intake = True

    def lost_after_upgrade(self):
        token = self.interrupted_home('upgrade', after=True)
        (self.state / rotation.INTENT).unlink()
        return token

    def helm_rollback(self):
        """helm rollback to the revision before the set-home's upgrades
        (--rollback-candidates lists it binding)."""
        candidates = set_home.rollback_candidates(self.adapter())
        revision = [item for item in candidates['candidates'] if item['binds']][-1]['revision']
        values = connection.revision_values(self.adapter(), revision)
        rotation.apply_values(self.adapter(), values)
        return candidates

    def test_n2_a_lost_intent_after_the_upgrade_clears_after_helm_rollback(self):
        token = self.lost_after_upgrade()
        candidates = self.helm_rollback()
        self.assertEqual(sorted(candidates['labelledKinds']), sorted(k for _, k in set_home.intake_kinds(OTHER)))
        result = self.closing_home('clear_marker', token)
        self.assertTrue(result['markerCleared'])
        cluster = self.cluster()
        self.assertEqual([plan['state'] for plan in cluster['database']['home']['plans']], ['aborted'])
        self.assertFalse(any(cluster.get('namespaces', {}).get(INTAKE_NS, {}).values()))
        self.assertIn(INTAKE_NS, cluster.get('namespaceObjects', {}), 'kept and reported, never cascaded')
        self.assertEqual(result['namespaceKept']['name'], INTAKE_NS)
        self.assertFalse(set(rotation.HOME_ANNOTATIONS) & set(cluster['configmaps'][AUTHORITY]['metadata']['annotations']))
        self.assertEqual(self.head()['epoch'], 1)
        self.assertEqual(len(self.closed_records()), 1)

    def test_audit_a17_clear_marker_refuses_a_done_token_and_deletes_nothing(self):
        # A recorded set-home (token done, marker still there) whose intent
        # is lost: --recover finishes it; --clear-marker would delete B's
        # held intake objects.
        token = self.interrupted_home('record', after=True)
        (self.state / rotation.INTENT).unlink()
        self.assertTrue(self.cluster()['namespaces'][INTAKE_NS]['cronjob'])
        with self.assertRaisesRegex(rotation.Refused, 'plan-done'):
            self.unchanged_by(lambda: self.closing_home('clear_marker', token))

    def test_t2_clear_marker_never_cascades_to_an_operator_object(self):
        token = self.lost_after_upgrade()
        self.helm_rollback()
        self.update(lambda c: c['namespaces'][INTAKE_NS].setdefault('secret', {}).update(
            {'operator-own': {'metadata': {'name': 'operator-own', 'uid': 'operator-uid'}}}))
        result = self.closing_home('clear_marker', token)
        self.assertIn('operator-own', self.cluster()['namespaces'][INTAKE_NS]['secret'])
        self.assertEqual(result['namespaceKept']['name'], INTAKE_NS)

    def test_n2_a_runtime_off_the_row_refuses_and_deletes_nothing(self):
        # A home-only value rendered is off B's served binding (freeze is
        # not N1 content).
        token = self.lost_after_upgrade()
        values = rotation.helm_values(self.adapter())
        values.setdefault('merge', {})['externalReviewJSON'] = self.external_review
        rotation.apply_values(self.adapter(), values)
        before = self.cluster()
        with self.assertRaisesRegex(rotation.Refused, '^runtime-not-parked'):
            self.closing_home('clear_marker', token)
        after = self.cluster()
        self.assertEqual(after.get('namespaces'), before.get('namespaces'), 'nothing deleted')
        self.assertEqual(after['database']['home']['plans'], before['database']['home']['plans'], 'C2: not aborted')
        self.assertEqual(after['configmaps'][AUTHORITY]['metadata']['annotations'],
                         before['configmaps'][AUTHORITY]['metadata']['annotations'], 'the marker stays')

    def test_n1_the_held_upgrade_alone_is_not_parked_while_intake_is_paused(self):
        # The held upgrade keeps B's binding digests but pauses the intake:
        # clearing would leave it stopped. Its revision is never listed as
        # binding; the helm rollback to one that is clears.
        token = self.lost_after_upgrade()
        self.assertIs(rotation.helm_values(self.adapter())['runtime']['intakePaused'], True)
        with self.assertRaisesRegex(rotation.Refused, '^runtime-not-parked.*intake paused'):
            self.closing_home('clear_marker', token)
        candidates = set_home.rollback_candidates(self.adapter())['candidates']
        for item in candidates:
            values = connection.revision_values(self.adapter(), item['revision'])
            if (values.get('runtime') or {}).get('intakePaused'):
                self.assertFalse(item['binds'])
                self.assertIn('intake paused', item['differs'])
        self.helm_rollback()
        self.assertTrue(self.closing_home('clear_marker', token)['markerCleared'])

    def test_n1_each_content_check_names_its_mismatch(self):
        token = self.lost_after_upgrade()
        self.helm_rollback()
        cases = {
            'external review policy rendered': lambda v: v.setdefault('merge', {}).update(externalReviewJSON='{}'),
            'delivery without the allowlist grant': lambda v: v.update(delivery={'enabled': True}),
            # CodeRabbit on #1820: the set-home's intake hold still on.
            'intake paused': lambda v: v.setdefault('runtime', {}).update(intakePaused=True),
        }
        for name, change in cases.items():
            with self.subTest(check=name):
                values = rotation.helm_values(self.adapter())
                change(values)
                rotation.apply_values(self.adapter(), values)
                with self.assertRaisesRegex(rotation.Refused, '^runtime-not-parked.*' + name):
                    self.closing_home('clear_marker', token)
                self.helm_rollback()
        with patch.object(connection, 'binding_digests', lambda adapter, p, i: {'revision': 'a' * 64,
                                                                                'intakeDigest': 'b' * 64}):
            with self.assertRaisesRegex(rotation.Refused, 'policy revision; intake digest'):
                self.closing_home('clear_marker', token)
        self.update(lambda c: c['configmaps'][AUTHORITY]['data'].update({'policy.json': json.dumps(
            dict(json.loads(c['configmaps'][AUTHORITY]['data']['policy.json']), projectSHA256='0' * 64), sort_keys=True)}))
        with self.assertRaisesRegex(rotation.Refused, 'project digest'):
            self.closing_home('clear_marker', token)

    def test_the_watch_counts_from_the_last_observed_change(self):
        token = self.lost_after_upgrade()
        self.helm_rollback()
        ticks = []

        def sleep(seconds):
            self.advance(seconds)
            ticks.append(seconds)
            if len(ticks) == 1:
                # A heartbeat lands during the watch: refused, no early clear.
                self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
                    {rotation.HOME_HEARTBEAT_ANNOTATION: '999'}))
        with self.assertRaisesRegex(rotation.Refused, '^home-live'):
            self.closing_home('clear_marker', token, sleep=sleep)
        self.assertEqual([plan['state'] for plan in self.cluster()['database']['home']['plans']], ['active'])

    def test_n2_a_foreign_object_without_the_label_is_never_deleted(self):
        token = self.lost_after_upgrade()
        self.helm_rollback()
        self.update(lambda c: c['namespaces'][INTAKE_NS].setdefault('configmap', {}).update(
            {'operator-notes': {'metadata': {'name': 'operator-notes', 'uid': 'foreign'}}}))
        self.closing_home('clear_marker', token)
        self.assertIn('operator-notes', self.cluster()['namespaces'][INTAKE_NS]['configmap'])


class N4Tests(SetHomeHarness):
    """rotate, disconnect and allowlist --remove refuse while a set-home
    holds the installation; each with its twin once it is done."""

    def test_rotate_disconnect_and_allowlist_remove_refuse_while_marked(self):
        third = 'os-santiago/third-repository'
        self.record(base.allowlist_document(base.allowlist_entry(OTHER, self.other_sha()),
                                            base.allowlist_entry(third, 'b' * 64)))
        token = self.interrupted_home('mark', after=True)
        # The local intent alone refuses every other local operation; move
        # it aside so the cluster marker and the token are what refuse.
        intent_path = self.state / rotation.INTENT
        saved = intent_path.read_bytes()
        intent_path.unlink()
        self.config = local_home()
        commands = {
            'rotate': lambda: rotation.rotate(self.adapter(), TARGET, self.manifest, show_plan=True),
            'disconnect': lambda: disconnection.disconnect(self.adapter(), show_plan=True, end_home_work=True,
                                                           context=self.context),
            'allowlist --remove': lambda: allowlist_command.plan(self.adapter(), 'remove', third, reason='r'),
        }
        for name, command in commands.items():
            with self.subTest(command=name), contextlib.redirect_stderr(io.StringIO()):
                with self.assertRaisesRegex(rotation.Refused, 'home-plan-active'):
                    command()
        # The token alone (marker gone) refuses too.
        self.update(lambda c: [c['configmaps'][AUTHORITY]['metadata']['annotations'].pop(k, None)
                               for k in rotation.HOME_ANNOTATIONS])
        with self.assertRaisesRegex(rotation.Refused, 'home-plan-active'):
            home_chain.refuse_home_plan(self.adapter())
        # Twin: once the set-home is done, no refusal.
        intent_path.write_bytes(saved)
        os.chmod(intent_path, 0o600)
        self.config = local_home(repository=OTHER, projectManifest=str(self.other_manifest))
        self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
            {rotation.HOME_PLAN_ANNOTATION: token, rotation.HOME_TARGET_ANNOTATION: OTHER}))
        self.run_set_home(confirm=token, resume=True)
        home_chain.refuse_home_plan(self.adapter())

    def test_a_marker_appearing_mid_rotation_refuses_its_next_pass(self):
        ran = []

        def validate(adapter, intent, context):
            ran.append('validate')
            # A set-home marks the installation while this rotation runs.
            self.update(lambda c: c['configmaps'][AUTHORITY]['metadata']['annotations'].update(
                {rotation.HOME_PLAN_ANNOTATION: 'e' * 64, rotation.HOME_TARGET_ANNOTATION: OTHER}))
            return {}
        intent = {'planDigest': 'a' * 64, 'phase': 'validate', 'completed': {},
                  'plan': {'phases': list(rotation.PHASES), 'target': TARGET, 'home': HOME,
                           'source': {'repository': OTHER}}}
        phases = {phase: (lambda *a, phase=phase: ran.append(phase) or {}) for phase in rotation.PHASES}
        phases['validate'] = validate
        with patch.dict(rotation.PHASE_FUNCTIONS, phases), patch.object(rotation, 'save', lambda *a: None), \
                contextlib.redirect_stderr(io.StringIO()), self.assertRaisesRegex(rotation.Refused, 'home-plan-active'):
            rotation.execute(self.adapter(), intent)
        self.assertEqual(ran, ['validate'], 'the next pass refuses before its phase')
        # Twin: without the marker the next phase runs.
        self.update(lambda c: [c['configmaps'][AUTHORITY]['metadata']['annotations'].pop(k)
                               for k in (rotation.HOME_PLAN_ANNOTATION, rotation.HOME_TARGET_ANNOTATION)])
        ran.clear()
        intent['phase'] = 'validate'
        phases['validate'] = lambda *a: ran.append('validate') or {}
        with patch.dict(rotation.PHASE_FUNCTIONS, phases), patch.object(rotation, 'save', lambda *a: None), \
                contextlib.redirect_stderr(io.StringIO()), contextlib.suppress(Exception):
            rotation.execute(self.adapter(), intent)
        self.assertGreater(len(ran), 1)


class SuffixMapTests(unittest.TestCase):
    """N5: every store suffix of the home and connect commands is a named
    reason, never the generic refusal."""

    def test_each_suffix_is_read(self):
        for operation, suffixes in (('inspect-repository-home', rotation.HOME_SUFFIXES),
                                    ('register-connect-plan', rotation.CONNECT_SUFFIXES)):
            for suffix in suffixes:
                with self.subTest(operation=operation, suffix=suffix):
                    result = SimpleNamespace(returncode=1, stderr='2026/12/27 x denied: ' + suffix + '\n', stdout='')
                    adapter = SimpleNamespace(helm=['helm'], provider='podman', run=None)
                    with patch.object(rotation, 'helm_values', return_value={
                            'image': {'repository': 'quay.io/os-santiago/ai-sdlc'},
                            'migrator': {'digest': 'sha256:' + 'e' * 64}}), \
                            patch.object(rotation.subprocess, 'run', return_value=result), \
                            self.assertRaises(rotation.MigratorRefusal) as caught:
                        rotation.migrator(adapter, operation, {'databaseURL': 'postgresql://u@127.0.0.1:1/d'})
                    self.assertEqual(caught.exception.suffix, suffix)
        self.assertIn('home-plan-active', rotation.CONNECT_SUFFIXES)
        self.assertIn('connect-plan-active', rotation.HOME_SUFFIXES)


# --- the vulnerability intake -------------------------------------------------------

class IntakeTests(unittest.TestCase):

    def test_n3_scoped_names_for_a_non_genesis_home_and_genesis_names_unchanged(self):
        names = intake_install.scoped_secret_names(OTHER)
        self.assertEqual(sorted(names), sorted(intake_install.SECRET_NAMES))
        for base_name, scoped in names.items():
            self.assertRegex(scoped, '^' + re.escape(base_name) + '-[0-9a-f]{16}$')
            self.assertLessEqual(len(scoped), 63)
        self.assertEqual(names, intake_install.scoped_secret_names(OTHER.upper().replace('/', '/')),
                         'case-insensitive')
        self.assertNotEqual(names, intake_install.scoped_secret_names(HOME))
        text = intake_install.render(OTHER, intake_login='bot', api_endpoints=('10.0.0.1:6443',))
        items = [json.loads(chunk) if chunk.strip().startswith('{') else None for chunk in text.split('---\n')]
        self.assertTrue(items)
        # The genesis render references the fixed names (unchanged).
        for name in intake_install.OPERATOR_SECRETS:
            self.assertIn('secretName: ' + name + '\n', text)
        document = {'spec': {'volumes': [{'secret': {'secretName': 'vulnerability-intake-issues'}},
                                         {'secret': {'secretName': 'unrelated'}}]}}
        self.assertEqual(intake_install.scope_secrets(document, names), 1)
        self.assertEqual(document['spec']['volumes'][0]['secret']['secretName'], names['vulnerability-intake-issues'])
        self.assertEqual(document['spec']['volumes'][1]['secret']['secretName'], 'unrelated')

    def test_n2a_the_listing_kinds_are_exactly_the_rendered_kinds(self):
        text = intake_install.render(OTHER, intake_login='bot', api_endpoints=('10.0.0.1:6443',))
        rendered = sorted({(json.loads(c)['apiVersion'], json.loads(c)['kind']) if c.strip().startswith('{') else
                           (re.search(r'^apiVersion: *(\S+)$', c, re.M).group(1), re.search(r'^kind: *(\S+)$', c, re.M).group(1))
                           for c in re.split(r'^---\s*$', text, flags=re.M) if c.strip()})
        self.assertEqual(set_home.intake_kinds(OTHER), rendered)
        self.assertIn(('batch/v1', 'CronJob'), rendered)
        self.assertTrue({kind for _, kind in rendered} <= set(intake_install.PLURALS))

    def test_the_result_names_the_scoped_secrets_to_create(self):
        with tempfile.TemporaryDirectory() as directory:
            state = Path(directory)
            names = intake_install.scoped_secret_names(OTHER)
            intent = {'planDigest': 'a' * 64, 'completed': {'verify': {'epoch': 2, 'headDigest': 'b' * 64}},
                      'plan': {'target': OTHER, 'sourceHome': HOME, 'clusterUID': UID,
                               'intake': {'secrets': names}}}
            rotation.write_state(state / rotation.INTENT, intent)
            result = set_home.finish(SimpleNamespace(state=state), intent)
        for name in names.values():
            self.assertIn(name, result['intake']['next'])
        self.assertIn(set_home.INTAKE_CRONJOB, result['intake']['next'])

    def test_the_intake_policy_file_is_digested_by_content(self):
        # CodeRabbit on #1820: --vulnerability-intake-policy is a STR option
        # naming a file; the options digest follows its content.
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'policy.json'
            path.write_text('{"maxIssuesPerRun": 5}')
            options = {'--vulnerability-intake': True, '--vulnerability-intake-policy': str(path)}
            first = home_chain.home_options_digest(options)
            path.write_text('{"maxIssuesPerRun": 6}')
            self.assertNotEqual(home_chain.home_options_digest(options), first)
            path.unlink()
            with self.assertRaisesRegex(rotation.Refused, 'cannot be read'):
                home_chain.home_options_digest(options)

    def test_n3_the_installer_grants_itself_no_secret_verb_in_the_intake_namespace(self):
        import openshift_installer_identity as identity
        rules = identity.LOCAL_RULES.get(identity.VULNERABILITY_INTAKE_NAMESPACE, ())
        self.assertFalse([rule for rule in rules if 'secrets' in rule[1]])

    def test_the_hold_suspends_labels_and_journals_only_created_objects(self):
        text = intake_install.render(OTHER, intake_login='bot', api_endpoints=('10.0.0.1:6443',))
        kinds = intake_install.stream_kinds(text)
        existing = {('ConfigMap', 'vulnerability-intake-code')}
        live = {}
        applied = []

        def run(argv, **kwargs):
            words = list(argv)
            if words[1:3] == ['create', '--dry-run=client']:
                items = []
                for api_version, kind in kinds:
                    name = {'Namespace': INTAKE_NS, 'CronJob': 'vulnerability-intake'}.get(kind, kind.lower())
                    item = {'apiVersion': api_version, 'kind': kind, 'metadata': {'name': name}}
                    if kind != 'Namespace':
                        item['metadata']['namespace'] = INTAKE_NS
                    if kind == 'CronJob':
                        item['spec'] = {'suspend': True, 'jobTemplate': {'secretName': 'vulnerability-intake-issues'}}
                    items.append(item)
                items.append({'apiVersion': 'v1', 'kind': 'ConfigMap', 'metadata': {'name': 'vulnerability-intake-code',
                                                                                    'namespace': INTAKE_NS}})
                return SimpleNamespace(stdout=json.dumps({'kind': 'List', 'items': items}), returncode=0)
            if words[1] == 'get':
                name = words[3]
                kind = next((k for _, k in kinds if words[2].split('.')[0] in (intake_install.PLURALS[k], 'cronjob')), None)
                if (kind, name) in existing or (kind, name) in live:
                    return SimpleNamespace(stdout=json.dumps({'metadata': {'name': name, 'uid': 'uid-' + name}}),
                                           returncode=0)
                return SimpleNamespace(stdout='', returncode=0)
            if words[1] == 'apply':
                self.assertEqual(words[-4:-2], ['-o', 'json'], 'the UIDs come from the apply')
                batch = json.loads(kwargs['input'])['items']
                applied.append(batch)
                for item in batch:
                    live[(item['kind'], item['metadata']['name'])] = item
                answered = [dict(item, metadata=dict(item['metadata'], uid='applied-' + item['metadata']['name']))
                            for item in batch]
                # kubectl answers a one-object batch (the Namespace's) with
                # the bare object, a larger one with a List.
                return SimpleNamespace(stdout=json.dumps(answered[0] if len(answered) == 1 else
                                                         {'kind': 'List', 'items': answered}), returncode=0)
            raise AssertionError(words)
        journal = []
        with patch('tekton_ci_install.require_ownership'):
            report = intake_install.install(run, ['kubectl'], UID, OTHER, 'bot', endpoints=['10.0.0.1:6443'],
                                            hold={'label': 'abcdef0123456789', 'journal': journal.append})
        items = [item for batch in applied for item in batch]
        cronjob = next(item for item in items if item['kind'] == 'CronJob')
        self.assertIs(cronjob['spec']['suspend'], True)
        self.assertEqual(cronjob['spec']['jobTemplate']['secretName'],
                         intake_install.scoped_secret_names(OTHER)['vulnerability-intake-issues'])
        code = next(item for item in items if item['metadata']['name'] == 'vulnerability-intake-code')
        self.assertNotIn(intake_install.HOME_PLAN_LABEL, code['metadata'].get('labels', {}), 'pre-existing: not labelled')
        self.assertEqual(len(journal), 2, 'the namespace batch, then the rest')
        self.assertEqual([entry['kind'] for entry in journal[0]], ['Namespace'])
        self.assertNotIn('vulnerability-intake-code', [entry['name'] for entry in journal[1]])
        # CodeRabbit on #1820: the journal holds the UIDs the apply answered,
        # never a later read's (an operator's replacement in between).
        self.assertTrue(all(entry['uid'] == 'applied-' + entry['name'] for batch in journal for entry in batch))
        self.assertEqual(journal[0], [{'apiVersion': 'v1', 'kind': 'Namespace', 'name': INTAKE_NS,
                                       'uid': 'applied-' + INTAKE_NS}], 'the single-object answer')
        self.assertEqual(report['operatorSecrets'], [intake_install.scoped_secret_names(OTHER)[name]
                                                     for name in intake_install.OPERATOR_SECRETS])

    def test_the_hold_journal_never_takes_a_uid_from_a_later_read(self):
        # CodeRabbit on #1820: an apply answer without the UIDs refuses; it
        # is never completed by a read by name.
        text = intake_install.render(OTHER, intake_login='bot', api_endpoints=('10.0.0.1:6443',))
        kinds = intake_install.stream_kinds(text)

        def run(argv, **kwargs):
            words = list(argv)
            if words[1:3] == ['create', '--dry-run=client']:
                items = [dict({'apiVersion': api_version, 'kind': kind, 'metadata': dict(
                    {'name': {'Namespace': INTAKE_NS, 'CronJob': 'vulnerability-intake'}.get(kind, kind.lower())},
                    **({} if kind == 'Namespace' else {'namespace': INTAKE_NS}))},
                    **({'spec': {'suspend': True}} if kind == 'CronJob' else {})) for api_version, kind in kinds]
                return SimpleNamespace(stdout=json.dumps({'kind': 'List', 'items': items}), returncode=0)
            if words[1] == 'get':
                found = applied and {'metadata': {'name': words[3], 'uid': 'operator-replacement'}}
                return SimpleNamespace(stdout=json.dumps(found) if found else '', returncode=0)
            if words[1] == 'apply':
                applied.append(True)
                return SimpleNamespace(stdout=json.dumps({'kind': 'List', 'items': [
                    dict(item, metadata={'name': item['metadata']['name']})
                    for item in json.loads(kwargs['input'])['items']]}), returncode=0)
            raise AssertionError(words)
        applied, journal = [], []
        with patch('tekton_ci_install.require_ownership'), self.assertRaisesRegex(ValueError, 'has no UID after its apply'):
            intake_install.install(run, ['kubectl'], UID, OTHER, 'bot', endpoints=['10.0.0.1:6443'],
                                   hold={'label': 'abcdef0123456789', 'journal': journal.append})
        self.assertEqual(journal, [])

    def test_t7_a_resumed_hold_keeps_the_label_of_objects_its_plan_created(self):
        # CodeRabbit on #1820: a partial apply in a pre-existing namespace,
        # interrupted before its journal; the resume finds the objects and
        # must keep this plan's label (server-side apply drops a label the
        # applied object omits) and journal them; a second interruption
        # leaves every created object findable by label or journal, a
        # pre-existing one never labelled.
        text = intake_install.render(OTHER, intake_login='bot', api_endpoints=('10.0.0.1:6443',))
        kinds = intake_install.stream_kinds(text)
        label = 'abcdef0123456789'
        live = {('Namespace', INTAKE_NS): {'metadata': {'name': INTAKE_NS, 'uid': 'uid-pre-existing'}}}

        def name_of(kind):
            return {'Namespace': INTAKE_NS, 'CronJob': 'vulnerability-intake'}.get(kind, kind.lower())

        def run(argv, **kwargs):
            words = list(argv)
            if words[1:3] == ['create', '--dry-run=client']:
                items = []
                for api_version, kind in kinds:
                    item = {'apiVersion': api_version, 'kind': kind, 'metadata': {'name': name_of(kind)}}
                    if kind != 'Namespace':
                        item['metadata']['namespace'] = INTAKE_NS
                    if kind == 'CronJob':
                        item['spec'] = {'suspend': True}
                    items.append(item)
                return SimpleNamespace(stdout=json.dumps({'kind': 'List', 'items': items}), returncode=0)
            if words[1] == 'get':
                kind = next((k for _, k in kinds if words[2].split('.')[0] in (intake_install.PLURALS[k], 'cronjob')), None)
                found = live.get((kind, words[3]))
                return SimpleNamespace(stdout=json.dumps(found) if found else '', returncode=0)
            if words[1] == 'apply':
                for item in json.loads(kwargs['input'])['items']:
                    key = (item['kind'], item['metadata']['name'])
                    uid = (live.get(key) or {}).get('metadata', {}).get('uid') or 'uid-' + item['metadata']['name']
                    # Server-side apply by the same field manager: the live
                    # labels are the applied ones.
                    live[key] = dict(item, metadata=dict(item['metadata'], uid=uid))
                return SimpleNamespace(stdout=json.dumps({'kind': 'List', 'items': [
                    live[(item['kind'], item['metadata']['name'])] for item in json.loads(kwargs['input'])['items']]}),
                                       returncode=0)
            raise AssertionError(words)
        journal = []

        def interrupted(entries):
            if entries and entries[0]['kind'] != 'Namespace':
                raise Crash('before the journal')
            journal.extend(entries)

        def recorded(entries):
            for entry in entries:
                if entry not in journal:
                    journal.append(entry)
        with patch('tekton_ci_install.require_ownership'):
            for attempt in (interrupted, recorded, interrupted):
                with self.subTest(journal=attempt.__name__):
                    try:
                        intake_install.install(run, ['kubectl'], UID, OTHER, 'bot', endpoints=['10.0.0.1:6443'],
                                               hold={'label': label, 'journal': attempt})
                    except Crash:
                        pass
                    created = {key for key in live if key[0] != 'Namespace'}
                    labelled = {key for key, item in live.items()
                                if (item['metadata'].get('labels') or {}).get(intake_install.HOME_PLAN_LABEL) == label}
                    self.assertTrue(created)
                    self.assertEqual(labelled, created, 'every object this plan created keeps its label')
                    self.assertNotIn(('Namespace', INTAKE_NS), labelled, 'the pre-existing namespace')
        self.assertEqual(sorted((entry['kind'], entry['name']) for entry in journal), sorted(created),
                         'the resume journals them, once each')


class ForgetStateTests(unittest.TestCase):
    def test_forgetting_an_interrupted_set_home_warns(self):
        import openshift_install
        import openshift_up
        with tempfile.TemporaryDirectory() as directory, patch.dict(os.environ, {'XDG_STATE_HOME': directory}):
            config = {'cluster': 'ai-sdlc-beta'}
            state = Path(directory) / 'ai-sdlc' / 'ai-sdlc-beta'
            state.mkdir(parents=True, mode=0o700)
            (state / openshift_install.MARKER).write_text(json.dumps({'clusterUID': UID}))
            plan_ = {'operation': set_home.OPERATION, 'setHome': True, 'phases': list(set_home.PHASES)}
            rotation.save(SimpleNamespace(state=state), {'version': rotation.VERSION, 'planDigest': rotation.digest(plan_),
                                                         'plan': plan_, 'phase': 'upgrade', 'completed': {}})
            with patch.object(openshift_up.bridge_egress, 'settings', return_value=None):
                plan_ = openshift_up.forget_plan(config)
        warning, = plan_['warnings']
        self.assertIn('repository set-home is interrupted', warning)
        self.assertIn('phase upgrade', warning)


if __name__ == '__main__':
    unittest.main()
