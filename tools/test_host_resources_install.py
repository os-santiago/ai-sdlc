"""Host memory, CPU and disk preflight of the local installer
(tools/host_resources.py, docs/operations/kind-node-resources.md#host-resource-budget)."""
import contextlib
from collections import namedtuple
import functools
import io
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import yaml

import host_resources
import install
import kind_nodes
import repository_manager_install

CHART = install.ROOT / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime'
TEKTON = install.ROOT / 'runtime/k8s/deploy/tekton-ci/ci'
QUARKUS_EXAMPLE = install.ROOT / 'deploy/ansible/local-evaluation/examples/quarkus.yml'
QUARKUS_MANIFEST = install.ROOT / 'examples/quarkus-super-heroes-rest-villains.project.json'
MIB = 1024 ** 2
Usage = namedtuple('Usage', 'total used free')
# The quarkus example's planning peak (examples/quarkus.yml with the example
# manifest examples/quarkus-super-heroes-rest-villains.project.json): the
# always-on rows, control-plane node 1536 + runtime 3584 + 2 workers x 512 +
# Tekton controllers 512 + dependency proxy 128 + flow console 256 = 7040,
# plus the largest station, Tekton CI with 2 candidate and 2 fetch pods x
# 3072 = 12288 (verification: 3 x (3Gi + 512Mi) = 10752; executors and
# reviewers: 6144).
QUARKUS_MIB = 19328


def meminfo(directory, total_gib, available_gib):
    path = Path(directory) / 'meminfo'
    path.write_text('MemTotal:       %d kB\nMemFree:          123456 kB\nMemAvailable:   %d kB\n'
                    % (total_gib * 1024 ** 2, available_gib * 1024 ** 2))
    return path


def disk(free_gib):
    return lambda path: Usage(1000 * 1024 ** 3, 0, int(free_gib * 1024 ** 3))


def quantity_mib(value):
    return repository_manager_install.quantity(value) // MIB


def quarkus_flags():
    """The installer flags of the quarkus evaluation example, as the
    local-evaluation cluster role passes them."""
    return yaml.safe_load(QUARKUS_EXAMPLE.read_text())['ai_sdlc_install_flags']


class BudgetTableTests(unittest.TestCase):
    def test_the_table_is_complete_and_strict(self):
        table = host_resources.policy()
        self.assertEqual(tuple(table['components']), host_resources.COMPONENTS)
        # The repository manager's memory is its own budget constant, never a
        # second number in the table.
        self.assertNotIn('memoryMiB', table['components']['repositoryManager'])
        chosen = host_resources.selection(repository_manager=True)
        [row] = [c for c in host_resources.estimate(chosen)['contributors'] if c['component'] == 'repositoryManager']
        self.assertEqual(row['memoryMiB'], repository_manager_install.MEMORY_MIB + repository_manager_install.SIDECAR_MIB)
        broken = dict(table, components=dict(table['components'], runtime=dict(table['components']['runtime'], cpus=-1)))
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'budget.json'
            path.write_text(json.dumps(broken))
            with patch.object(host_resources, 'POLICY', path), self.assertRaisesRegex(ValueError, 'runtime'):
                host_resources.policy()

    def test_rows_follow_the_chart_and_pipeline_bounds(self):
        values = yaml.safe_load((CHART / 'values.yaml').read_text())
        rows = host_resources.policy()['components']
        components = sum(quantity_mib(c['resources']['limits']['memory']) for c in values['components'].values())
        self.assertEqual(rows['runtime']['memoryMiB'], components + 512)
        self.assertEqual(rows['flowConsole']['memoryMiB'], quantity_mib(values['console']['resources']['limits']['memory']))
        self.assertEqual(rows['delivery']['memoryMiB'],
                         quantity_mib(values['delivery']['resources']['limits']['memory']) + 1024)
        self.assertEqual(rows['repositoryManager']['diskGiB'], quantity_mib(values['repositoryManager']['storageSize']) // 1024)
        self.assertEqual(values['repositoryManager']['memoryMiB'], repository_manager_install.MEMORY_MIB)
        self.assertEqual(rows['dependencyProxy']['diskGiB'], quantity_mib(values['dependencyProxy']['storageSize']) // 1024)
        execution = (CHART / 'templates/execution.yaml').read_text()
        self.assertIn('$memory := "%dGi"' % (rows['sandboxExecution']['memoryMiB'] // 1024), execution)
        self.assertIn('$memory = "%dGi"' % (rows['sandboxExecution']['toolchainMemoryMiB'] // 1024), execution)
        review = (CHART / 'templates/review.yaml').read_text()
        self.assertIn('limits.memory: %dGi' % (rows['independentReview']['memoryMiB'] // 1024), review)
        verification = (CHART / 'templates/verification.yaml').read_text()
        self.assertIn('limits.memory: %dGi' % (rows['verificationRuns']['memoryMiB'] // 1024), verification)
        # A Maven CI pod's planning peak lies within its step's request and limit.
        for task, row in (('task-maven-build-test.yaml', 'tektonCandidatePod'), ('task-maven-dependencies.yaml', 'tektonFetchPod')):
            [document] = yaml.safe_load_all((TEKTON / task).read_text())
            [maven] = [s for s in document['spec']['steps'] if s['name'] == 'maven'][:1]
            bounds = maven['computeResources']
            self.assertLessEqual(quantity_mib(bounds['requests']['memory']), rows[row]['memoryMiB'])
            self.assertLessEqual(rows[row]['memoryMiB'], quantity_mib(bounds['limits']['memory']))


class EstimateTests(unittest.TestCase):
    def test_maintenance_counts_only_the_control_plane_and_runtime(self):
        result = host_resources.estimate(host_resources.selection())
        self.assertEqual(result['memoryMiB'], 1536 + 3584)
        self.assertEqual(result['cpus'], 2)
        self.assertEqual(result['diskGiB'], {'containerStorage': 10})
        self.assertEqual([c['component'] for c in result['contributors']], ['runtime', 'controlPlaneNode'])

    def test_a_manifest_sizes_its_three_verification_runs_and_a_toolchain(self):
        manifest = json.loads(QUARKUS_MANIFEST.read_text())
        self.assertEqual(host_resources.verification_memory_mib(manifest, 3), 3 * (3072 + 512))
        chosen = host_resources.selection(profile='verification', project_manifest=dict(manifest, generation={'toolchain': {}}))
        rows = {c['component']: c for c in host_resources.estimate(chosen)['contributors']}
        self.assertEqual(rows['verificationRuns']['memoryMiB'], 10752)
        self.assertEqual(rows['sandboxExecution']['memoryMiB'], 6144)
        # Without a manifest: the default verifier quota.
        rows = {c['component']: c for c in host_resources.estimate(host_resources.selection(profile='verification'))['contributors']}
        self.assertEqual(rows['verificationRuns']['memoryMiB'], 2048)
        self.assertEqual(rows['sandboxExecution']['memoryMiB'], 4096)
        # The candidate profile has executors but no verification runs.
        rows = {c['component'] for c in host_resources.estimate(host_resources.selection(profile='candidate'))['contributors']}
        self.assertIn('sandboxExecution', rows)
        self.assertNotIn('verificationRuns', rows)

    def test_quotas_caches_browser_modules_and_shared_storage(self):
        manifest = {'tekton': {'modules': {'ui': {'browser': True}, 'api': {}}}}
        chosen = host_resources.selection(profile='verification', workers=2, tekton_quotas={'candidate': 2, 'fetch': 3},
                                          tekton_repositories=2, project_manifest=manifest, shared_storage=True,
                                          dependency_overlay_size='4Gi')
        result = host_resources.estimate(chosen)
        rows = {c['component']: c for c in result['contributors']}
        self.assertEqual(rows['tektonCandidatePod']['memoryMiB'], 2 * 3072)
        self.assertEqual(rows['tektonFetchPod']['memoryMiB'], 3 * 3072)
        self.assertEqual(rows['workerNode']['count'], 2)
        self.assertIn('browserPipelines', rows)
        # Caches and overlay claims live in the shared host directory.
        self.assertEqual(result['diskGiB']['caches'], 2 * 10 + 4)
        unshared = host_resources.estimate(dict(chosen, sharedStorage=False))
        self.assertNotIn('caches', unshared['diskGiB'])
        self.assertEqual(unshared['diskGiB']['containerStorage'], result['diskGiB']['containerStorage'] + 24)

    def test_node_memory_caps_bound_the_host_share(self):
        chosen = host_resources.selection(profile='verification', workers=2, tekton_quotas={'candidate': 2, 'fetch': 2},
                                          tekton_repositories=1)
        uncapped = host_resources.estimate(chosen)
        capped = host_resources.estimate(chosen, node_memory=6 * 1024 * MIB)
        control_plane = 1536 + 3584 + 512
        self.assertEqual(capped['memoryMiB'], control_plane + 2 * 6144)
        self.assertEqual(capped['nodeMemoryCap']['uncappedMemoryMiB'], uncapped['memoryMiB'])
        self.assertIn('OOM-killed inside the node', capped['nodeMemoryCap']['warning'])
        stderr = io.StringIO()
        with tempfile.TemporaryDirectory() as directory, contextlib.redirect_stderr(stderr):
            host = host_resources.observe({}, meminfo=meminfo(directory, 64, 48), cpu_count=16)
            report = host_resources.check(chosen, capped, host, 'enforce', 5, True, 6 * 1024 * MIB)
        # Within the host, but the capped nodes are short: a warning, not a refusal.
        self.assertEqual(report['verdict'], 'fits')
        self.assertEqual(report['diskNotObserved'], ['containerStorage'])
        self.assertIn('Warning: the capped nodes hold', stderr.getvalue())
        # A single node is capped as a whole; a cap above the load changes nothing.
        single = host_resources.selection(profile='verification')
        self.assertEqual(host_resources.estimate(single, node_memory=4 * 1024 * MIB)['memoryMiB'], 4096)
        roomy = host_resources.estimate(single, node_memory=64 * 1024 * MIB)
        self.assertEqual(roomy['memoryMiB'], host_resources.estimate(single)['memoryMiB'])
        self.assertNotIn('warning', roomy['nodeMemoryCap'])


class CheckTests(unittest.TestCase):
    def host(self, total=64, available=48, cpus=16, free=500, paths=None):
        with tempfile.TemporaryDirectory() as directory:
            return host_resources.observe(paths or {'containerStorage': Path(directory) / 'storage'},
                                          meminfo=meminfo(directory, total, available), cpu_count=cpus, disk_usage=disk(free))

    def run_check(self, chosen, host, mode='enforce', creating=True, node_memory=None):
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            report = host_resources.check(chosen, host_resources.estimate(chosen, node_memory), host, mode, 5, creating,
                                          node_memory)
        return report, stderr.getvalue()

    def test_meminfo_fixture_is_read(self):
        host = self.host(total=32, available=20, cpus=8, free=100)
        self.assertEqual((host['memTotalMiB'], host['memAvailableMiB'], host['cpus']), (32768, 20480, 8))
        self.assertEqual(host['disk']['containerStorage']['freeGiB'], 100.0)
        with tempfile.TemporaryDirectory() as directory:
            old = Path(directory) / 'meminfo'
            old.write_text('MemTotal: 1048576 kB\nMemFree: 1000 kB\n')
            self.assertEqual(host_resources.observe({}, meminfo=old, cpu_count=1)['memAvailableMiB'], 1024)
            old.write_text('nothing\n')
            self.assertEqual(host_resources.observe({}, meminfo=old, cpu_count=1)['memory'], 'not observed')
            self.assertEqual(host_resources.observe({}, meminfo=Path(directory) / 'absent', cpu_count=1)['memory'],
                             'not observed')

    def test_an_undersized_host_is_refused_with_its_contributors_and_remedies(self):
        chosen = host_resources.selection(profile='verification', workers=2, tekton_quotas={'candidate': 2, 'fetch': 2},
                                          tekton_repositories=1, repository_manager=True)
        with self.assertRaises(ValueError) as refused:
            self.run_check(chosen, self.host(total=32, available=20))
        message = str(refused.exception)
        for text in ('memory: about', 'largest: Tekton CI candidate pods 6.0 GiB', 'has 20.0 GiB available of 32.0 GiB',
                     'stop other workloads', 'lower --workers', 'lower --tekton-ci-candidate-pods',
                     '--repository-manager-url instead of --repository-manager nexus',
                     'set --node-memory, the real protection', '--resource-check warn', 'Nothing was changed'):
            self.assertIn(text, message)

    def test_a_sized_host_fits(self):
        chosen = host_resources.selection(profile='verification')
        report, stderr = self.run_check(chosen, self.host())
        self.assertEqual(report['verdict'], 'fits')
        self.assertEqual(stderr, '')
        self.assertEqual(report['memoryMarginMiB'], 64 * 1024 * 5 // 100)
        self.assertNotIn('device', report['host']['disk']['containerStorage'])

    def test_warn_proceeds_with_a_warning_and_off_skips(self):
        chosen = host_resources.selection(profile='verification', workers=2, tekton_quotas={'candidate': 2, 'fetch': 2})
        report, stderr = self.run_check(chosen, self.host(total=16, available=8), mode='warn')
        self.assertEqual(report['verdict'], 'exceeds')
        self.assertIn('Warning: The host cannot hold this installation', stderr)
        self.assertNotIn('Nothing was changed', stderr)
        report, stderr = self.run_check(chosen, None, mode='off')
        self.assertEqual((report['verdict'], stderr), ('skipped', ''))
        self.assertNotIn('host', report)

    def test_a_reinstall_credits_the_running_cluster(self):
        chosen = host_resources.selection(profile='verification', workers=2, tekton_quotas={'candidate': 2, 'fetch': 2})
        estimated = host_resources.estimate(chosen)
        host = self.host(total=32, available=13, free=1)
        stderr = io.StringIO()
        with contextlib.redirect_stderr(stderr):
            # The running cluster's 8 GiB already hold part of the workload.
            report = host_resources.check(chosen, estimated, host, 'enforce', 5, False, None, 8 * 1024)
        self.assertEqual((report['verdict'], report['clusterMemoryMiB'], report['availableForClusterMiB']),
                         ('fits', 8192, 21504))
        self.assertEqual(stderr.getvalue(), '')
        # Without a reading the reinstall warns, and is never refused.
        with contextlib.redirect_stderr(stderr):
            report = host_resources.check(chosen, estimated, host, 'enforce', 5, False)
        self.assertEqual((report['verdict'], report['clusterMemory']), ('exceeds', 'not observed'))
        self.assertIn('not enforced: the cluster already exists', stderr.getvalue())
        # Disk counts only for a new cluster.
        self.assertFalse(any(s.startswith('disk') for s in report['shortfalls']))

    def test_stats_usage_is_parsed(self):
        for text, mib in (('4.064GB / 58.56GB', 4.064e9 / MIB), ('1.2GiB / 31GiB', 1.2 * 1024), ('512MiB / 2GiB', 512),
                          ('480.4MB / 58.56GB', 480.4e6 / MIB), ('900kB / 1GB', 900e3 / MIB), ('12B / 1GB', 12 / MIB)):
            with self.subTest(text=text):
                self.assertAlmostEqual(host_resources.parse_usage(text), mib)
        for text in ('', '--', 'n/a / 1GB', '1.2 parsecs'):
            self.assertIsNone(host_resources.parse_usage(text))

    def test_cpus_only_warn_and_disk_refuses(self):
        chosen = host_resources.selection(profile='verification', tekton_quotas={'candidate': 1, 'fetch': 1},
                                          tekton_repositories=1)
        report, stderr = self.run_check(chosen, self.host(cpus=2))
        self.assertEqual(report['verdict'], 'fits')
        self.assertIn('plan 4 CPUs and the host has 2', stderr)
        self.assertIn('this never refuses', stderr)
        with self.assertRaisesRegex(ValueError, r'disk: the new cluster needs about 28 GiB plus a 5 GiB margin on .* 20.0 GiB free.*free space there'):
            self.run_check(chosen, self.host(free=20))

    def test_unobserved_memory_warns_or_refuses_with_enforce(self):
        chosen = host_resources.selection()
        with tempfile.TemporaryDirectory() as directory:
            host = host_resources.observe({}, meminfo=Path(directory) / 'absent', cpu_count=4)
        report, stderr = self.run_check(chosen, host, mode='warn')
        self.assertEqual(report['verdict'], 'exceeds')
        self.assertEqual(report['host']['memory'], 'not observed')
        self.assertIn('cannot be observed', stderr)
        with self.assertRaisesRegex(ValueError, 'cannot be observed.*Linux host with /proc/meminfo'):
            self.run_check(chosen, host)
        self.assertIn('host memory not observed', host_resources.summary(report))

    def test_an_unreadable_disk_path_is_reported_not_crashing(self):
        chosen = host_resources.selection(profile='verification', tekton_quotas={'candidate': 1, 'fetch': 1})

        def unreadable(path):
            raise OSError('permission denied')

        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'storage'
            host = host_resources.observe({'containerStorage': path}, meminfo=meminfo(directory, 64, 48),
                                          cpu_count=16, disk_usage=unreadable)
        self.assertNotIn('containerStorage', host['disk'])
        self.assertEqual(host['diskUnreadable'], {'containerStorage': str(path)})
        report, stderr = self.run_check(chosen, host, mode='warn')
        self.assertEqual(report['verdict'], 'exceeds')
        self.assertIn('cannot be read', stderr)
        self.assertIn('containerStorage', report['diskNotObserved'])
        self.assertIn('make the storage path readable', ' '.join(report['remedies']))
        with self.assertRaisesRegex(ValueError, 'cannot be read.*make the storage path readable'):
            self.run_check(chosen, host)
        # A reinstall counts no disk, so an unreadable one is no shortfall.
        report, _ = self.run_check(chosen, host, creating=False)
        self.assertNotIn('cannot be read', ' '.join(report.get('shortfalls', [])))

    def test_an_untraversable_storage_root_is_unreadable_not_substituted(self):
        # Path.exists() returns False on EACCES since Python 3.12, so the
        # ancestor walk must stat each path and climb only while it does not
        # exist: an unreadable root is reported, never silently replaced by
        # its nearest readable ancestor.
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'storage'
            real_stat = os.stat

            def denied(target, *args, **kwargs):
                if Path(target) == path:
                    raise PermissionError(13, 'Permission denied', str(target))
                return real_stat(target, *args, **kwargs)

            with patch.object(host_resources.os, 'stat', side_effect=denied):
                host = host_resources.observe({'containerStorage': path}, meminfo=meminfo(directory, 64, 48),
                                              cpu_count=16, disk_usage=disk(100))
        self.assertNotIn('containerStorage', host['disk'])
        self.assertEqual(host['diskUnreadable'], {'containerStorage': str(path)})

    def test_paths_on_one_filesystem_share_its_free_space(self):
        chosen = host_resources.selection(workers=1, tekton_quotas={'candidate': 1, 'fetch': 1}, tekton_repositories=1,
                                          shared_storage=True)
        estimated = host_resources.estimate(chosen)
        self.assertEqual(estimated['diskGiB'], {'containerStorage': 16, 'caches': 10})
        with tempfile.TemporaryDirectory() as directory:
            paths = {'containerStorage': Path(directory) / 'storage', 'caches': Path(directory) / 'state/shared'}
            # 30 GiB holds either need with its margin, but not both.
            with self.assertRaisesRegex(ValueError, 'needs about 26 GiB plus a 5 GiB margin on .*storage and .*shared'):
                self.run_check(chosen, self.host(free=30, paths=paths))
            report, _ = self.run_check(chosen, self.host(free=31, paths=paths))
            self.assertEqual(report['verdict'], 'fits')

    def test_mode_and_margin_options(self):
        # warn by default for both commands until the figures are calibrated.
        self.assertEqual(host_resources.resolve_mode(None, 'local'), 'warn')
        self.assertEqual(host_resources.resolve_mode(None, 'plan'), 'warn')
        self.assertEqual(host_resources.resolve_mode('enforce', 'local'), 'enforce')
        self.assertEqual(host_resources.margin_percent(None), 5)
        self.assertEqual(host_resources.margin_percent(0), 0)
        for value in (-1, 51, True, '5'):
            with self.subTest(value=value), self.assertRaisesRegex(ValueError, 'percentage'):
                host_resources.margin_percent(value)


class ContainerStorageTests(unittest.TestCase):
    """The runtime's storage root is resolved only on this filesystem
    (install.container_storage)."""

    def info(self, root='/var/lib/containers/storage', code=0):
        def runner(args, **kwargs):
            return subprocess.CompletedProcess([str(a) for a in args], code, root + '\n', '')
        return runner

    def never(self, *args, **kwargs):
        raise AssertionError('a remote endpoint is never asked')

    def test_a_remote_endpoint_is_not_resolved_on_this_filesystem(self):
        for provider, variable in (('docker', 'DOCKER_HOST'), ('podman', 'CONTAINER_HOST')):
            for endpoint in ('ssh://builder.example', 'tcp://10.0.0.2:2375'):
                with self.subTest(provider=provider, endpoint=endpoint), \
                     patch.dict(os.environ, {variable: endpoint}, clear=True):
                    self.assertIsNone(install.container_storage(provider, self.never))

    def test_a_local_endpoint_reads_the_storage_root(self):
        for provider, variable in (('docker', 'DOCKER_HOST'), ('podman', 'CONTAINER_HOST')):
            for endpoint in ('', 'unix:///run/user/1000/podman/podman.sock'):
                with self.subTest(provider=provider, endpoint=endpoint), \
                     patch.dict(os.environ, {variable: endpoint}, clear=True):
                    self.assertEqual(install.container_storage(provider, self.info()),
                                     Path('/var/lib/containers/storage'))


class InstallerPreflightTests(unittest.TestCase):
    """./install.sh local checks before any effect; plan reports the estimate."""

    def local(self, directory, argv, total=64, available=48, clusters='', cpus=16, free=500, stats=None):
        calls, stderr, stdout = [], io.StringIO(), io.StringIO()

        class Stop(Exception):
            pass

        def run(command, **kwargs):
            command = [str(c) for c in command]
            calls.append(command)
            if command[1] == 'template':
                return subprocess.CompletedProcess(command, 0, '', '')
            if command[:2] == ['podman', 'info']:
                return subprocess.CompletedProcess(command, 0, '/var/lib/containers/storage\n' if '--format' in command else '', '')
            if command[1:3] == ['get', 'clusters']:
                return subprocess.CompletedProcess(command, 0, clusters, '')
            if command[1:3] == ['get', 'nodes']:
                return subprocess.CompletedProcess(command, 0, 'ai-sdlc-control-plane\nai-sdlc-worker\n', '')
            if command[:2] == ['podman', 'stats']:
                # Read-only: the node containers' current memory use.
                self.assertEqual(command[-2:], ['ai-sdlc-control-plane', 'ai-sdlc-worker'])
                return subprocess.CompletedProcess(command, 0 if stats else 125, stats or '', '')
            raise AssertionError('unexpected effect: %s' % command)

        def host_prerequisites(*args):
            raise Stop()

        observe = functools.partial(host_resources.observe, meminfo=meminfo(directory, total, available), cpu_count=cpus,
                                    disk_usage=disk(free))
        with patch.dict(os.environ, XDG_STATE_HOME=directory), \
             patch.object(install, 'tools', return_value={'helm': 'helm', 'kind': 'kind', 'kubectl': 'kubectl'}), \
             patch.object(install.shutil, 'which', return_value='/fixture/podman'), \
             patch.object(install, 'run', side_effect=run), \
             patch.object(install, 'host_prerequisites', side_effect=host_prerequisites) as prerequisites, \
             patch.object(install.host_resources, 'observe', side_effect=observe) as observed, \
             patch.object(host_resources, '_existing', side_effect=lambda path: Path(directory)), \
             patch.object(kind_nodes, 'validate_options', return_value=None), \
             contextlib.redirect_stderr(stderr), contextlib.redirect_stdout(stdout):
            error, reached = None, False
            try:
                install.main(['local', '--provider', 'podman', *argv])
            except Stop:
                reached = True
            except ValueError as refused:
                error = refused
        return {'calls': calls, 'stderr': stderr.getvalue(), 'reached': reached, 'error': error,
                'prerequisites': prerequisites.call_count, 'observed': observed.call_count}

    ARGV = ['--profile', 'verification', '--tekton-ci', '--workers', '2']
    ENFORCE = ARGV + ['--resource-check', 'enforce']

    def test_enforce_refuses_an_undersized_host_before_any_effect(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.local(directory, self.ENFORCE, total=16, available=10)
        self.assertRegex(str(result['error']),
                         'cannot hold this installation.*set --node-memory.*lower --workers.*Nothing was changed')
        # Only reads ran: the chart preview, the runtime's info and the
        # cluster list; no host change, throwaway container or cluster.
        self.assertEqual([' '.join(c[:2]) for c in result['calls']],
                         ['helm template', 'podman info', 'kind get', 'podman info'])
        self.assertEqual(result['prerequisites'], 0)

    def test_a_sized_host_proceeds(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.local(directory, self.ENFORCE)
        self.assertTrue(result['reached'])
        self.assertEqual(result['observed'], 1)
        self.assertNotIn('Warning', result['stderr'])

    def test_the_default_warns_and_proceeds(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.local(directory, self.ARGV, total=16, available=10)
        self.assertTrue(result['reached'])
        self.assertIn('Warning: The host cannot hold this installation', result['stderr'])
        self.assertIn('not enforced: --resource-check warn', result['stderr'])

    def test_a_kind_listing_failure_degrades_to_a_warning(self):
        def run(command, **kwargs):
            command = [str(c) for c in command]
            if command[1:3] == ['get', 'clusters']:
                return subprocess.CompletedProcess(command, 1, '', 'error: connection refused')
            if command[:2] == ['podman', 'info']:
                return subprocess.CompletedProcess(command, 0, '/var/lib/containers/storage\n', '')
            raise AssertionError('unexpected effect: %s' % command)

        chosen = host_resources.selection()
        resources = {'selection': chosen, 'estimate': host_resources.estimate(chosen), 'nodeMemory': None}
        stderr = io.StringIO()
        with tempfile.TemporaryDirectory() as directory:
            observe = functools.partial(host_resources.observe, meminfo=meminfo(directory, 64, 48), cpu_count=16,
                                        disk_usage=disk(500))
            with patch.object(install, 'run', side_effect=run), \
                 patch.object(install.host_resources, 'observe', side_effect=observe), \
                 patch.object(host_resources, '_existing', side_effect=lambda path: Path(directory)), \
                 contextlib.redirect_stderr(stderr):
                report = install.resource_preflight('podman', 'kind', 'ai-sdlc', Path(directory), resources, 'warn', 5)
        self.assertTrue(report['newCluster'])
        self.assertEqual(report['verdict'], 'fits')
        self.assertIn('Warning: kind could not list clusters', stderr.getvalue())

    def test_off_reads_nothing(self):
        with tempfile.TemporaryDirectory() as directory:
            result = self.local(directory, self.ARGV + ['--resource-check', 'off'], total=16, available=10)
        self.assertTrue(result['reached'])
        self.assertEqual(result['observed'], 0)
        self.assertNotIn(['kind', 'get', 'clusters'], result['calls'])

    def test_a_reinstall_credits_the_running_nodes(self):
        with tempfile.TemporaryDirectory() as directory:
            # 10 GiB free plus the 5.2 GB the nodes use now hold the 12.5 GiB peak.
            credited = self.local(directory, self.ENFORCE, total=16, available=10, clusters='ai-sdlc\n',
                                  stats='4.064GB / 58.56GB\n1.164GB / 58.56GB\n')
            unread = self.local(directory, self.ENFORCE, total=16, available=10, clusters='ai-sdlc\n')
        self.assertTrue(credited['reached'])
        self.assertNotIn('Warning', credited['stderr'])
        # Without a reading: a warning, never a refusal.
        self.assertTrue(unread['reached'])
        self.assertIn('not enforced: the cluster already exists', unread['stderr'])

    def test_a_larger_margin_can_refuse_a_host_that_fits(self):
        with tempfile.TemporaryDirectory() as directory:
            self.assertTrue(self.local(directory, self.ENFORCE, total=40, available=26)['reached'])
            result = self.local(directory, self.ENFORCE + ['--resource-margin', '40'], total=40, available=26)
        self.assertIn('plus a 16.0 GiB safety margin', str(result['error']))

    def test_options_are_refused_outside_their_scope(self):
        invalid = [(['status', '--resource-check', 'warn'], 'plan or local on the kind platform'),
                   (['sandbox', '--resource-margin', '10'], 'plan or local on the kind platform'),
                   (['plan', '--resource-check', 'off', '--resource-margin', '10'], 'not --resource-check off'),
                   (['plan', '--resource-margin', '60'], 'percentage')]
        with patch.object(install, 'tools') as tools, patch.object(install, 'run') as run:
            for argv, message in invalid:
                with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, message):
                    install.main(argv)
            tools.assert_not_called()
            run.assert_not_called()

    def plan(self, argv, total=64, available=48):
        stdout, stderr = io.StringIO(), io.StringIO()
        with tempfile.TemporaryDirectory() as directory:
            observe = functools.partial(host_resources.observe, meminfo=meminfo(directory, total, available),
                                        cpu_count=16, disk_usage=disk(500))
            with patch.dict(os.environ, XDG_STATE_HOME=directory), \
                 patch.object(install, 'tools', return_value={'helm': 'helm'}), \
                 patch.object(install, 'run', return_value=subprocess.CompletedProcess([], 0, '', '')), \
                 patch.object(install.host_resources, 'observe', side_effect=observe), \
                 patch.object(host_resources, '_existing', side_effect=lambda path: Path(directory)), \
                 patch.object(kind_nodes, 'validate_options', return_value=None), \
                 contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
                self.assertEqual(install.main(['plan', *argv]), 0)
        return json.loads(stdout.getvalue()), stderr.getvalue()

    def quarkus_argv(self, extra=(), manifest=QUARKUS_MANIFEST):
        flags = quarkus_flags()
        # Credentials, the model service and the generation budget do not
        # change the resource estimate; the plan cannot read the host's files.
        ignored = {'codex-auth-file', 'model-upstream', 'project-manifest', 'images', 'generation-seconds',
                   'generation-steps', 'generation-answer-tokens', 'generation-tool-calls', 'generation-tool-seconds',
                   'timeout'}
        argv = ['--project-manifest', str(manifest)]
        for name, value in flags.items():
            if name in ignored:
                continue
            if value is True:
                argv.append('--' + name)
            else:
                argv += ['--' + name, str(value)]
        return argv + list(extra)

    def test_the_quarkus_example_estimate_is_in_the_plan(self):
        plan, stderr = self.plan(self.quarkus_argv())
        budget = plan['resourceBudget']
        self.assertEqual((budget['check'], budget['memoryMarginPercent']), ('warn', 5))
        estimate = budget['estimate']
        self.assertEqual(estimate['memoryMiB'], QUARKUS_MIB)
        self.assertEqual(estimate['peakStation'], 'ci')
        self.assertEqual(estimate['stations'], {'verification': {'memoryMiB': 10752, 'cpus': 1},
                                                'ci': {'memoryMiB': 12288, 'cpus': 2.0},
                                                'execution': {'memoryMiB': 6144, 'cpus': 1.5}})
        self.assertEqual(estimate['cpus'], 5)
        self.assertEqual(estimate['diskGiB'], {'containerStorage': 47, 'caches': 10})
        rows = {c['component']: c for c in estimate['contributors']}
        self.assertFalse(rows['verificationRuns']['counted'])
        self.assertTrue(rows['tektonCandidatePod']['counted'])
        self.assertEqual(rows['verificationRuns']['source'], 'quota')
        self.assertIn('Host resources: planning peak 18.9 GiB of memory', stderr)
        self.assertIn('largest station: ci', stderr)
        self.assertIn(': fits', stderr)
        # The plan stays deterministic: no host observation in its output.
        self.assertNotIn('host', budget)

    def test_the_real_shaped_quarkus_configuration_with_nexus_fits_a_54_gib_host(self):
        # The operating quarkus environment: the example flags plus the
        # in-cluster manager, and a manifest like the one it runs (two
        # PostgreSQL services per verification run, browser CI modules).
        manifest = json.loads(QUARKUS_MANIFEST.read_text())
        heroes = dict(manifest['verification']['services'][0], name='heroes-db', port=5433,
                      env=dict(manifest['verification']['services'][0]['env'], POSTGRES_DB='heroes_database'))
        manifest['verification']['services'].append(heroes)
        manifest['tekton']['modules']['rest-villains']['browser'] = True
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'quarkus.project.json'
            path.write_text(json.dumps(manifest))
            argv = self.quarkus_argv(['--repository-manager', 'nexus', '--repository-manager-accept-terms',
                                      '--resource-check', 'enforce'], manifest=path)
            plan, stderr = self.plan(argv, total=54, available=40)
            # An undersized host still gets the remedies, the manager among them.
            _, small = self.plan(argv[:-2], total=32, available=16)
        estimate = plan['resourceBudget']['estimate']
        # Always-on 7040 + manager 2112, plus the CI station 12288 + browser 2048
        # (verification: 3 x (3Gi + 2 x 512Mi) = 12288).
        self.assertEqual(estimate['memoryMiB'], 7040 + 2112 + 12288 + 2048)
        self.assertEqual(estimate['stations']['verification']['memoryMiB'], 12288)
        self.assertIn(': fits', stderr)
        self.assertNotIn('Warning: The host cannot hold', stderr)
        self.assertIn('--repository-manager-url instead of --repository-manager nexus', small)


if __name__ == '__main__':
    unittest.main()
