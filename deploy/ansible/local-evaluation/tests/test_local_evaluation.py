"""Tests of the local-evaluation playbooks' modules, filter and allowlist role.

Run from the repository root:
    python3 -m unittest discover -s deploy/ansible/local-evaluation/tests -v
"""
import importlib.util
import json
import os
from pathlib import Path
import shutil
import stat
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]


def load(relative):
    spec = importlib.util.spec_from_file_location(Path(relative).stem, ROOT / relative)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


allowlist = load('library/ai_sdlc_allowlist.py')
kind_nodes = load('library/ai_sdlc_kind_nodes.py')
claim_directory = load('library/ai_sdlc_claim_directory.py')
filters = load('filter_plugins/ai_sdlc.py')


class AllowlistMerge(unittest.TestCase):
    def test_adds_missing_addresses_once_in_order(self):
        result, added, removed = allowlist.merge(['10.89.0.1'], ['10.89.0.7', '10.89.0.6', '10.89.0.7', '10.89.0.1'])
        self.assertEqual(result, ['10.89.0.1', '10.89.0.7', '10.89.0.6'])
        self.assertEqual((added, removed), (['10.89.0.7', '10.89.0.6'], []))

    def test_rerun_is_unchanged(self):
        first, _, _ = allowlist.merge(['10.89.0.1'], ['10.89.0.7'])
        second, added, removed = allowlist.merge(first, ['10.89.0.7'])
        self.assertEqual((second, added, removed), (first, [], []))

    def test_prune_stays_inside_the_network_and_spares_protected(self):
        current = ['10.89.0.1', '10.89.0.5', '10.89.0.9', '192.168.1.9', 'not-an-address', '10.89.0.20']
        result, added, removed = allowlist.merge(current, ['10.89.0.30'], keep=['10.89.0.1'], live=['10.89.0.20'],
                                                 prune=True, prune_network='10.89.0.0/24')
        self.assertEqual(result, ['10.89.0.1', '192.168.1.9', 'not-an-address', '10.89.0.20', '10.89.0.30'])
        self.assertEqual((added, removed), (['10.89.0.30'], ['10.89.0.5', '10.89.0.9']))

    def test_prune_needs_a_network(self):
        with self.assertRaises(ValueError):
            allowlist.merge(['10.89.0.5'], prune=True)

    def test_rejects_invalid_addresses(self):
        for bad in (['10.89.0.300'], ['host; rm -rf /']):
            with self.assertRaises(ValueError):
                allowlist.merge([], bad)

    def test_rejects_a_non_list_allowlist(self):
        with self.assertRaises(ValueError):
            allowlist.merge('10.89.0.1', ['10.89.0.2'])


def inspect(name, cluster, address, source=None, network='kind'):
    mounts = [{'Source': '/var/lib/x', 'Destination': '/var'}]
    if source is not None:
        mounts.append({'Source': source, 'Destination': '/var/local/ai-sdlc-shared'})
    return {'Name': name, 'State': {'Running': True},
            'Config': {'Labels': {'io.x-k8s.kind.cluster': cluster, 'io.x-k8s.kind.role': 'worker'}},
            'NetworkSettings': {'Networks': {network: {'IPAddress': address}}}, 'Mounts': mounts}


class KindNodes(unittest.TestCase):
    def test_summarizes_one_cluster(self):
        docs = [inspect('a-worker', 'a', '10.89.0.3', '/s'), inspect('/a-control-plane', 'a', '10.89.0.2', '/s'),
                inspect('b-control-plane', 'b', '10.89.0.9')]
        result = kind_nodes.summarize(docs, 'a')
        self.assertEqual([n['name'] for n in result['nodes']], ['a-control-plane', 'a-worker'])
        self.assertEqual(result['addresses'], ['10.89.0.2', '10.89.0.3'])
        self.assertEqual(result['shared_source'], '/s')
        self.assertEqual(result['all_kind_addresses'], ['10.89.0.2', '10.89.0.3', '10.89.0.9'])

    def test_stopped_nodes_are_reported_not_used(self):
        stopped = inspect('a-worker2', 'a', '', '/s')
        stopped['State'] = {'Running': False}
        result = kind_nodes.summarize([inspect('a-control-plane', 'a', '10.89.0.2', '/s'), stopped], 'a')
        self.assertEqual([n['name'] for n in result['nodes']], ['a-control-plane'])
        self.assertEqual(result['stopped_nodes'], ['a-worker2'])

    def test_reads_podman_and_docker_gateways(self):
        self.assertEqual(kind_nodes.gateways([{'subnets': [{'gateway': '10.89.0.1'}, {'gateway': 'fc00::1'}]}]),
                         ['10.89.0.1', 'fc00::1'])
        self.assertEqual(kind_nodes.gateways([{'IPAM': {'Config': [{'Gateway': '172.18.0.1'}]}}]), ['172.18.0.1'])

    def test_other_networks_are_ignored(self):
        result = kind_nodes.summarize([inspect('a-control-plane', 'a', '172.18.0.2', network='podman')], 'a')
        self.assertEqual(result['addresses'], [])
        # Still protected from pruning.
        self.assertEqual(result['all_kind_addresses'], ['172.18.0.2'])

    def test_refuses_a_partial_shared_mount(self):
        with self.assertRaises(ValueError):
            kind_nodes.summarize([inspect('a-1', 'a', '10.89.0.2', '/s'), inspect('a-2', 'a', '10.89.0.3')], 'a')

    def test_refuses_different_shared_mounts(self):
        with self.assertRaises(ValueError):
            kind_nodes.summarize([inspect('a-1', 'a', '10.89.0.2', '/s'), inspect('a-2', 'a', '10.89.0.3', '/t')], 'a')


def volume(name, path):
    return {'metadata': {'name': name}, 'spec': {'hostPath': {'path': path}}}


class ClaimDirectory(unittest.TestCase):
    def test_maps_the_volume_path_onto_the_host(self):
        pv = volume('pvc-1', '/var/local/ai-sdlc-shared/pvc-1_ai-sdlc-ci_cache')
        self.assertEqual(claim_directory.host_directory(pv, '/var/local/ai-sdlc-shared', '/host/shared'),
                         '/host/shared/pvc-1_ai-sdlc-ci_cache')

    def test_reads_local_volumes(self):
        pv = {'metadata': {'name': 'pvc-2'}, 'spec': {'local': {'path': '/var/local/ai-sdlc-shared/pvc-2_ns_c'}}}
        self.assertEqual(claim_directory.host_directory(pv, '/var/local/ai-sdlc-shared', '/h'), '/h/pvc-2_ns_c')

    def test_refuses_paths_outside_shared_storage_or_of_another_volume(self):
        for pv in (volume('pvc-1', '/var/local-path-provisioner/pvc-1_ns_c'),
                   volume('pvc-1', '/var/local/ai-sdlc-shared/pvc-1_ns_c/nested'),
                   volume('pvc-1', '/var/local/ai-sdlc-shared/pvc-9_ns_c'),
                   volume('pvc-1', '/var/local/ai-sdlc-shared/..'),
                   volume('', '/var/local/ai-sdlc-shared/_x'),
                   {'metadata': {'name': 'pvc-1'}, 'spec': {}}):
            with self.assertRaises(ValueError):
                claim_directory.host_directory(pv, '/var/local/ai-sdlc-shared', '/h')


class BackupPruning(unittest.TestCase):
    def test_keeps_only_the_newest_copies(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory, 'config.json')
            path.write_text('{}')
            names = ['config.json.%d.2026-11-30@08:00:%02d~' % (100 + i, i) for i in range(4)]
            for i, name in enumerate(names):
                Path(directory, name).write_text('x')
                os.utime(Path(directory, name), (1000 + i, 1000 + i))
            Path(directory, 'config.json.unrelated~').write_text('x')
            removed = allowlist.prune_backups(str(path), 2)
            self.assertEqual(sorted(Path(r).name for r in removed), names[:2])
            self.assertTrue(Path(directory, 'config.json.unrelated~').exists())


class CachedTools(unittest.TestCase):
    def test_maps_pinned_versions_to_cache_paths(self):
        lock = {'kind': {'version': '0.33.0'}, 'kubectl': {'version': '1.35.8'}, 'bad': {'version': '../x'}}
        self.assertEqual(filters.cached_tools(lock, '/c'), {'kind': '/c/kind-0.33.0', 'kubectl': '/c/kubectl-1.35.8'})


class AdmittedRouteHost(unittest.TestCase):
    def route(self, *ingress, spec='m-ns.apps.example'):
        return json.dumps({'kind': 'Route', 'spec': {'host': spec}, 'status': {'ingress': list(ingress)}})

    def test_only_a_host_a_router_admitted(self):
        admitted = {'host': 'm-ns.apps.example', 'conditions': [{'type': 'Admitted', 'status': 'True', 'lastTransitionTime': 'x'}]}
        rejected = {'host': 'other.apps.example', 'conditions': [{'type': 'Admitted', 'status': 'False', 'reason': 'HostAlreadyClaimed'}]}
        self.assertEqual(filters.admitted_route_host(self.route(rejected, admitted)), 'm-ns.apps.example')
        # Not admitted, not yet seen by a router, absent, or an invalid host: none.
        self.assertEqual(filters.admitted_route_host(self.route(rejected)), '')
        self.assertEqual(filters.admitted_route_host(self.route()), '')
        self.assertEqual(filters.admitted_route_host(json.dumps({'spec': {'host': 'spec.apps.example'}})), '')
        self.assertEqual(filters.admitted_route_host(''), '')
        self.assertEqual(filters.admitted_route_host(self.route(dict(admitted, host='Evil/x'), spec='Evil/x')), '')
        # A status left from an earlier host (spec.host changed, the router has
        # not admitted the new one yet) never counts.
        old = dict(admitted, host='m-ns.apps.old.example')
        changed = json.dumps({'spec': {'host': 'm-ns.apps.example'}, 'status': {'ingress': [old]}})
        self.assertEqual(filters.admitted_route_host(changed), '')
        self.assertEqual(filters.admitted_route_host(changed, 'm-ns.apps.example'), '')
        self.assertEqual(filters.admitted_route_host(self.route(admitted, spec='spec.apps.example')), '')
        current = json.dumps({'spec': {'host': 'm-ns.apps.example'}, 'status': {'ingress': [old, admitted]}})
        self.assertEqual(filters.admitted_route_host(current, 'm-ns.apps.example'), 'm-ns.apps.example')
        # A spec.host other than the desired one is not yet the desired Route.
        self.assertEqual(filters.admitted_route_host(current, 'other.apps.example'), '')


class MountsUnder(unittest.TestCase):
    def test_finds_mounts_at_or_below_and_decodes_escapes(self):
        table = ('1 0 0:1 / / rw - ext4 a rw\n2 1 0:1 / /data/claim rw - ext4 a rw\n'
                 '3 1 0:1 / /data/claim\\040x/sub rw - ext4 a rw\n4 1 0:1 / /data/claimant rw - ext4 a rw\n')
        self.assertEqual(filters.mounts_under(table, '/data/claim'), ['/data/claim'])
        self.assertEqual(filters.mounts_under(table, '/data/claim x/'), ['/data/claim x/sub'])
        self.assertEqual(filters.mounts_under(table, '/other'), [])


class InstallArgv(unittest.TestCase):
    def test_renders_flags_in_order(self):
        argv = filters.install_argv({'workers': 2, 'shared-storage': True, 'merge': False, 'publication': None,
                                     'tekton-ci-repository': ['a/b', 'c/d'], 'timeout': '25m'})
        self.assertEqual(argv, ['--workers', '2', '--shared-storage', '--tekton-ci-repository', 'a/b',
                                '--tekton-ci-repository', 'c/d', '--timeout', '25m'])

    def test_rejects_reserved_and_malformed_flags(self):
        for flags in ({'cluster': 'x'}, {'provider': 'docker'}, {'--workers': 2}, {'Workers': 2}, {'a b': 1},
                      {'workers': {'n': 2}}, {'images': [True]}):
            with self.assertRaises(ValueError):
                filters.install_argv(flags)


@unittest.skipUnless(shutil.which('ansible-playbook'), 'ansible-playbook is not installed')
class SeededIssues(unittest.TestCase):
    DEFINITIONS = [{'id': 'a', 'expect': 'delivered'}, {'id': 'b', 'expect': 'refused'}, {'id': 'c', 'expect': 'delivered'}]

    def test_orders_by_corpus_and_keeps_only_this_repository(self):
        record = '\n'.join(json.dumps(r) for r in [
            {'id': 'b', 'repository': 'o/r', 'action': 'created', 'number': 7},
            {'id': 'a', 'repository': 'o/other', 'action': 'exists', 'number': 3},
            {'id': 'a', 'repository': 'o/r', 'action': 'exists', 'number': 5},
            {'id': 'c', 'repository': 'o/r', 'action': 'conflict', 'numbers': [8, 9]},
            {'id': 'c', 'repository': 'o/r', 'action': 'exists', 'number': True},
            ['not', 'a', 'row'],
            {'summary': {}, 'changes': 0}]) + '\n\n'
        issues = filters.seeded_issues(self.DEFINITIONS, record, 'o/r')
        self.assertEqual(issues, [{'id': 'a', 'number': 5, 'expect': 'delivered'}, {'id': 'b', 'number': 7, 'expect': 'refused'}])
        self.assertEqual(filters.seeded_args(issues, 'o/r'), ['--seeded', 'o/r#5=delivered', '--seeded', 'o/r#7=refused'])


class BatteryState(unittest.TestCase):
    def test_finished_partial_and_corrupt_reports_are_told_apart(self):
        self.assertEqual(filters.battery_state('{"summary": {"issues": 1}}'), 'finished')
        for text in ('{"issues": []}', '{"summary": null}'):
            self.assertEqual(filters.battery_state(text), 'partial', text)
        for text in ('{"schemaVersion": 3, "iss', '', '[]'):
            self.assertEqual(filters.battery_state(text), 'corrupt', text)


class FirstAttemptStart(unittest.TestCase):
    def test_earliest_start_across_finished_and_partial_reports(self):
        finished = json.dumps({'issues': [{'issue': 1, 'attempts': [{'startedAt': '2026-12-01T03:00:00Z'}]},
                                          {'issue': 2, 'attempts': [{'startedAt': '2026-12-01T02:00:00Z'}]}],
                               'summary': {}})
        partial = json.dumps({'issues': [], 'inProgress': [{'issue': 1, 'startedAt': '2026-12-01T01:00:00Z'}]})
        self.assertEqual(filters.first_attempt_start([finished]), '2026-12-01T02:00:00Z')
        self.assertEqual(filters.first_attempt_start([finished, partial]), '2026-12-01T01:00:00Z')

    def test_unreadable_reports_and_malformed_starts_are_skipped(self):
        odd = json.dumps({'issues': [{'attempts': [{'startedAt': '2026-12-01 00:00'}, {'startedAt': 5}, 'x']}, 'x'],
                          'inProgress': {'startedAt': '2026-11-01T00:00:00Z'}})
        self.assertEqual(filters.first_attempt_start(['{"iss', '', '[]', odd]), '')
        self.assertEqual(filters.first_attempt_start([]), '')


class AllowlistRole(unittest.TestCase):
    """Runs the allowlist role against a temporary file, never /etc."""

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.config = Path(self.directory.name, 'config.json')
        self.original = {'address': '10.89.0.1', 'port': 18090, 'environmentValues': {'X': 'path-only'},
                         'allowedClients': ['10.89.0.1', '10.89.0.5', '192.168.1.9']}
        self.config.write_text(json.dumps(self.original))
        # Not mkstemp's 0600, so a lost mode is detected.
        self.config.chmod(0o640)

    def tearDown(self):
        self.directory.cleanup()

    def play(self, *extra):
        environment = dict(os.environ, ANSIBLE_CONFIG=str(ROOT / 'ansible.cfg'), ANSIBLE_NOCOLOR='1')
        return subprocess.run(['ansible-playbook', str(ROOT / 'tests/allowlist-idempotency.yml'),
                               '-e', 'config=' + str(self.config), *extra],
                              cwd=ROOT, env=environment, capture_output=True, text=True, timeout=300)

    def test_add_rerun_and_prune(self):
        result = self.play()
        self.assertEqual(result.returncode, 0, result.stdout[-3000:] + result.stderr[-2000:])
        written = json.loads(self.config.read_text())
        self.assertEqual(written['allowedClients'], ['10.89.0.1', '10.89.0.5', '192.168.1.9', '10.89.0.40', '10.89.0.41'])
        backups = sorted(Path(self.directory.name).glob('config.json.*~'))
        self.assertEqual(len(backups), 1)
        self.assertEqual({k: v for k, v in written.items() if k != 'allowedClients'},
                         {k: v for k, v in self.original.items() if k != 'allowedClients'})
        self.assertEqual(stat.S_IMODE(self.config.stat().st_mode), 0o640)
        self.assertNotIn('path-only', result.stdout)

    def test_check_mode_writes_nothing(self):
        before = self.config.read_bytes()
        result = self.play('--check')
        self.assertEqual(result.returncode, 0, result.stdout[-3000:] + result.stderr[-2000:])
        self.assertEqual(self.config.read_bytes(), before)


@unittest.skipUnless(shutil.which('ansible-playbook'), 'ansible-playbook is not installed')
class MeasurementReport(unittest.TestCase):
    def test_renders_every_section(self):
        with tempfile.TemporaryDirectory() as output:
            environment = dict(os.environ, ANSIBLE_CONFIG=str(ROOT / 'ansible.cfg'), ANSIBLE_NOCOLOR='1')
            result = subprocess.run(['ansible-playbook', str(ROOT / 'tests/measure-report.yml'),
                                     '-e', 'measurement=' + str(ROOT / 'tests/fixtures/measurement.json'),
                                     '-e', 'output=' + output],
                                    cwd=ROOT, env=environment, capture_output=True, text=True, timeout=300)
            self.assertEqual(result.returncode, 0, result.stdout[-3000:] + result.stderr[-2000:])
            report = Path(output, 'report.md').read_text()
        for expected in ('- Pull requests created: 1', '## Review runs\n\nNone.', '| failed | comparison-failed | 1 |',
                         '| execution-a | example/app | 14 | 1 | stopped | candidate-captured | 6 | 2 |',
                         '| execution-b | example/app | - | 1 | claimed | - | - | - |', '| claimed | - | 1 |',
                         '## Tool calls\n\nNot recorded by this schema.', '- Tables absent from this schema: tool_calls'):
            self.assertIn(expected, report)


if __name__ == '__main__':
    unittest.main()
