"""Playbook guard tests against stub host tools.

The real playbooks run with fake podman, kind, kubectl, systemctl, gh and
dependency_cache_install.py (tests/stub_tool.py), a temporary
XDG_STATE_HOME and a fake installer, so every guard is exercised without a
cluster, a systemd unit or GitHub.

Run from the repository root:
    python3 -m unittest discover -s deploy/ansible/local-evaluation/tests -v
"""
import fcntl
import glob
import hashlib
import http.server
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import threading
import unittest

ROOT = Path(__file__).resolve().parents[1]
REPO = ROOT.parents[2]
TOOLS = ('oc', 'podman', 'kind', 'kubectl', 'systemctl', 'gh', 'rm', 'python3', 'htpasswd', 'skopeo')
CLUSTER = 'stub-test'
PRODUCTION_SMOKE = {'rest-villains': '/api/villains/random', 'rest-heroes': '/api/heroes/random'}
REPOSITORY = 'Example/App'
TEKTON_CLAIM = 'ai-sdlc-ci-maven-cache-' + hashlib.sha256(REPOSITORY.lower().encode()).hexdigest()[:16]
DEPS_CLAIM = 'deps-' + 'a' * 64
SHARED_PATH = '/var/local/ai-sdlc-shared'


def node(name, cluster, address, shared=None, running=True):
    mounts = [{'Source': shared, 'Destination': SHARED_PATH}] if shared else []
    return {'Name': name, 'State': {'Running': running},
            'Config': {'Labels': {'io.x-k8s.kind.cluster': cluster, 'io.x-k8s.kind.role': 'worker'}},
            'NetworkSettings': {'Networks': {'kind': {'IPAddress': address if running else ''}}}, 'Mounts': mounts}


@unittest.skipUnless(shutil.which('ansible-playbook') and shutil.which('flock'), 'ansible-playbook or flock missing')
class PlaybookGuards(unittest.TestCase):
    maxDiff = None

    def setUp(self):
        self.tmp = Path(os.path.realpath(tempfile.mkdtemp(prefix='ai-sdlc-guards-')))
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)
        self.bin = self.tmp / 'bin'
        self.bin.mkdir()
        body = (ROOT / 'tests/stub_tool.py').read_text()
        for tool in TOOLS:
            path = self.bin / tool
            path.write_text('#!' + sys.executable + '\n' + body)
            path.chmod(0o755)
        self.state_root = self.tmp / 'state/ai-sdlc'
        self.state = self.state_root / CLUSTER
        self.shared = self.state / 'shared'
        self.shared.mkdir(parents=True, mode=0o700)
        (self.state / 'kubeconfig').write_text('stub\n')
        self.write_marker()
        self.source = self.tmp / 'src'
        self.source.mkdir()
        installer = self.source / 'install.sh'
        installer.write_text('#!/bin/sh\necho "$@" >> "$STUB_INSTALL_LOG"\necho installer-output\n'
                             'if [ -n "$STUB_INSTALL_SLEEP" ]; then sleep "$STUB_INSTALL_SLEEP"; fi\n')
        installer.chmod(0o755)
        # Tekton CI catalog the cache fill reads: two supported modules (one
        # with browser tests) and one pending module it must skip.
        (self.source / 'catalog.json').write_text(json.dumps({'version': 1, 'repository': REPOSITORY, 'modules': {
            'rest-villains': {'status': 'supported', 'browser': True},
            'rest-heroes': {'status': 'supported'},
            'event-statistics': {'status': 'pending', 'note': 'not yet'}}}))
        self.maas = self.tmp / 'maas.json'
        self.maas.write_text(json.dumps({'port': 1, 'environmentValues': {'X': 'path-only'},
                                         'allowedClients': ['10.89.0.1', '10.89.0.9']}))
        self.maas.chmod(0o640)
        self.calls_file = self.tmp / 'calls.jsonl'
        self.eval_log = self.tmp / 'eval-calls.jsonl'
        self.install_log = self.tmp / 'install-calls.log'
        self.scenario = {
            'clusters': [CLUSTER], 'uid': 'uid-1',
            'containers': {'n1': node(CLUSTER + '-control-plane', CLUSTER, '10.89.0.50', str(self.shared)),
                           'n2': node(CLUSTER + '-worker', CLUSTER, '10.89.0.51', str(self.shared)),
                           'o1': node('other-control-plane', 'other', '10.89.0.60'),
                           's1': node('stopped-control-plane', 'stopped', '', running=False)},
            'network': [{'subnets': [{'subnet': '10.89.0.0/24', 'gateway': '10.89.0.1'}]}],
            'pvcs': {}, 'pvs': {}, 'handed': [], 'dependencyClaim': DEPS_CLAIM,
        }

    # -- helpers -----------------------------------------------------------

    def write_marker(self, **change):
        marker = {'cluster': CLUSTER, 'provider': 'podman', 'clusterUID': 'uid-1'}
        marker.update(change)
        (self.state / 'ownership.json').write_text(json.dumps(marker))

    def claim(self, namespace, name, volume, bound_to=None, directory=True):
        self.scenario['pvcs']['%s/%s' % (namespace, name)] = {'spec': {'volumeName': volume},
                                                              'status': {'phase': 'Bound'}}
        ref_namespace, ref_name = bound_to or (namespace, name)
        child = '%s_%s_%s' % (volume, namespace, name)
        self.scenario['pvs'][volume] = {'metadata': {'name': volume},
                                        'spec': {'hostPath': {'path': SHARED_PATH + '/' + child},
                                                 'claimRef': {'namespace': ref_namespace, 'name': ref_name}}}
        path = self.shared / child
        if directory:
            path.mkdir()
        return path

    def run_playbook(self, playbook, check=False, verbose=False, **variables):
        values = {'ai_sdlc_cluster': CLUSTER, 'ai_sdlc_provider': 'podman', 'ai_sdlc_source_dir': str(self.source),
                  'ai_sdlc_work_dir': str(self.tmp / 'work'), 'ai_sdlc_maas_config': str(self.maas),
                  'ai_sdlc_tool_paths': {'kind': str(self.bin / 'kind'), 'kubectl': str(self.bin / 'kubectl')},
                  'ai_sdlc_tekton_cache_owner': str(os.getuid()), 'ai_sdlc_tekton_cache_group': str(os.getgid()),
                  'ai_sdlc_dependency_cache_owner': str(os.getuid()),
                  'ai_sdlc_dependency_cache_group': str(os.getgid()),
                  'ai_sdlc_install_flags': {'repository': REPOSITORY},
                  'ai_sdlc_tekton_project': 'catalog.json'}
        values.update(variables)
        (self.tmp / 'vars.json').write_text(json.dumps(values))
        (self.tmp / 'scenario.json').write_text(json.dumps(self.scenario))
        environment = dict(os.environ, ANSIBLE_CONFIG=str(ROOT / 'ansible.cfg'), ANSIBLE_NOCOLOR='1',
                           PATH=str(self.bin) + os.pathsep + os.environ['PATH'],
                           XDG_STATE_HOME=str(self.tmp / 'state'), STUB_SCENARIO=str(self.tmp / 'scenario.json'),
                           STUB_CALLS=str(self.calls_file), STUB_INSTALL_LOG=str(self.install_log),
                           STUB_INSTALL_SLEEP=getattr(self, 'install_sleep', ''),
                           STUB_EVAL_LOG=str(self.eval_log))
        self.calls_file.write_text('')
        command = ['ansible-playbook', str(ROOT / playbook), '-e', '@' + str(self.tmp / 'vars.json')]
        verbosity = ['-' + 'v' * verbose] if isinstance(verbose, int) and not isinstance(verbose, bool) and verbose else (['-vv'] if verbose else [])
        result = subprocess.run(command + (['--check'] if check else []) + verbosity, cwd=ROOT, env=environment,
                                capture_output=True, text=True, timeout=600)
        self.output = result.stdout + result.stderr
        self.calls = [json.loads(line) for line in self.calls_file.read_text().splitlines()]
        return result.returncode

    def called(self, tool, *prefix):
        return [c for c in self.calls if c['tool'] == tool and c['argv'][:len(prefix)] == list(prefix)]

    def assert_failed(self, playbook, message, **variables):
        self.assertNotEqual(self.run_playbook(playbook, **variables), 0, self.output[-3000:])
        self.assertIn(message, self.output)

    # -- shared inputs -----------------------------------------------------

    def test_cluster_name_must_be_a_kind_name(self):
        self.assert_failed('measure.yml', 'Set ai_sdlc_cluster (kind name)', ai_sdlc_cluster='Bad_Name')

    def test_state_paths_cannot_be_overridden(self):
        self.assert_failed('cluster.yml', 'derive from ai_sdlc_state_root', ai_sdlc_shared_dir='/etc')

    # -- recreate ------------------------------------------------------------

    def recreate(self, **variables):
        values = {'ai_sdlc_cluster_action': 'recreate', 'ai_sdlc_confirm_destroy': CLUSTER}
        values.update(variables)
        return values

    def assert_nothing_deleted(self):
        self.assertEqual(self.called('kind', 'delete'), [])
        self.assertEqual([c for c in self.called('rm') if str(self.shared) in c['argv']], [])
        self.assertTrue(self.shared.is_dir())
        self.assertFalse(self.install_log.exists())

    def test_recreate_requires_the_confirmation(self):
        self.assert_failed('cluster.yml', 'Confirm with -e ai_sdlc_confirm_destroy=' + CLUSTER,
                           **self.recreate(ai_sdlc_confirm_destroy='yes'))
        self.assert_nothing_deleted()

    def test_recreate_requires_the_ownership_marker(self):
        (self.state / 'ownership.json').unlink()
        self.assert_failed('cluster.yml', 'no matching installer ownership record', **self.recreate())
        self.assert_nothing_deleted()

    def test_recreate_requires_the_recorded_cluster_identity(self):
        self.scenario['uid'] = 'uid-2'
        self.assert_failed('cluster.yml', 'is not the cluster its ownership record names', **self.recreate())
        self.assert_nothing_deleted()

    def test_recreate_refuses_a_foreign_shared_mount(self):
        for key in ('n1', 'n2'):
            self.scenario['containers'][key]['Mounts'][0]['Source'] = str(self.tmp / 'elsewhere')
        self.assert_failed('cluster.yml', 'refusing to delete it', **self.recreate())
        self.assert_nothing_deleted()

    def test_recreate_refuses_a_symlinked_shared_directory(self):
        victim = self.tmp / 'victim'
        victim.mkdir()
        (victim / 'keep').write_text('x')
        self.shared.rmdir()
        self.shared.symlink_to(victim)
        self.scenario['clusters'] = []
        self.assert_failed('cluster.yml', 'a component is a symbolic link', **self.recreate())
        self.assertTrue((victim / 'keep').exists())
        self.assertEqual(self.called('rm', '-rf'), [])

    def test_recreate_refuses_a_symlinked_state_root(self):
        real_root = self.tmp / 'real-root'
        shutil.move(str(self.state_root), str(real_root))
        self.state_root.symlink_to(real_root)
        self.scenario['clusters'] = []
        self.assert_failed('cluster.yml', 'a component is a symbolic link', **self.recreate())
        self.assertTrue((real_root / CLUSTER / 'shared').is_dir())

    def test_recreate_refuses_before_deleting_anything(self):
        for key in ('n1', 'n2'):
            self.scenario['containers'][key]['Mounts'] = []
        self.shared.rmdir()
        self.shared.write_text('not a directory')
        self.assert_failed('cluster.yml', 'is not an installer-owned directory', **self.recreate())
        self.assertEqual(self.called('kind', 'delete'), [])
        self.assertTrue(self.shared.is_file())

    def test_recreate_deletes_on_one_file_system_and_reinstalls(self):
        (self.shared / 'old-volume').mkdir()
        self.assertEqual(self.run_playbook('cluster.yml', **self.recreate()), 0, self.output[-3000:])
        self.assertEqual(len(self.called('kind', 'delete', 'cluster')), 1)
        removals = [c['argv'] for c in self.called('rm') if str(self.shared) in c['argv']]
        self.assertEqual(removals, [['-rf', '--one-file-system', '--', str(self.shared)]])
        self.assertFalse(self.shared.exists())
        self.assertEqual(self.install_log.read_text().split(),
                         ['local', '--cluster', CLUSTER, '--provider', 'podman', '--repository', REPOSITORY])

    def test_recreate_refuses_a_cluster_other_than_the_expected_one(self):
        self.assert_failed('cluster.yml', 'the one this evaluation run recorded', **self.recreate(ai_sdlc_expected_cluster_uid='uid-9'))
        self.assert_nothing_deleted()
        self.assertEqual(self.run_playbook('cluster.yml', **self.recreate(ai_sdlc_expected_cluster_uid='uid-1')), 0,
                         self.output[-3000:])
        self.assertEqual(len(self.called('kind', 'delete', 'cluster')), 1)

    def test_recreate_deletes_nothing_when_the_cluster_changes_before_the_delete(self):
        self.scenario['uidSequence'] = ['uid-1', 'uid-2']
        self.assert_failed('cluster.yml', 'is no longer the verified cluster; nothing was deleted', **self.recreate())
        self.assert_nothing_deleted()

    def test_check_mode_changes_nothing(self):
        self.assertEqual(self.run_playbook('cluster.yml', check=True, **self.recreate()), 0, self.output[-3000:])
        self.assert_nothing_deleted()

    def test_second_installer_is_refused_by_the_lock(self):
        # Held by this process (flock(1) and fcntl.flock share the lock).
        with open(self.state / 'ansible-install.lock', 'w') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.assert_failed('cluster.yml', 'Another installer holds')
        self.assertFalse(self.install_log.exists())
        # A refused run never writes the PID file the running installer owns.
        self.assertFalse((self.tmp / 'work/install.pid').exists())

    def test_rescue_reports_a_running_installer_and_never_signals_it(self):
        # The allowlist wait fails (no node ever appears) while the installer runs.
        self.scenario['containers'] = {}
        self.install_sleep = '30'
        self.assert_failed('cluster.yml', 'the installer is still running as PID', ai_sdlc_allowlist_during_install=True,
                           ai_sdlc_allowlist_wait_retries=1)
        self.assertIn('installer-output', self.output)
        pid_file = self.tmp / 'work/install.pid'
        pid = int(pid_file.read_text())
        os.kill(pid, 0)  # still alive: the playbook did not stop it
        # End the installer (the wrapper's child); the wrapper then removes the PID file.
        children = subprocess.run(['pgrep', '-P', str(pid)], capture_output=True, text=True).stdout.split()
        self.assertTrue(children)
        for child in children:
            os.kill(int(child), 15)
        for _ in range(100):
            if not pid_file.exists():
                break
            subprocess.run(['sleep', '0.1'])
        self.assertFalse(pid_file.exists(), 'the PID file outlived the installer')

    def test_refused_run_never_signals_the_pid_file_process(self):
        # Its command line even mentions install.sh, but not this PID file.
        bystander = subprocess.Popen(['sh', '-c', 'sleep 60; :', 'install.sh'])
        self.addCleanup(bystander.kill)
        (self.tmp / 'work').mkdir()
        (self.tmp / 'work/install.pid').write_text('%d\n' % bystander.pid)
        with open(self.state / 'ansible-install.lock', 'w') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.assert_failed('cluster.yml', 'another install holds the lock')
        self.assertIsNone(bystander.poll())
        self.assertNotIn('PID %d' % bystander.pid, self.output)

    # -- allowlist -----------------------------------------------------------

    def test_allowlist_restarts_only_when_needed_and_keeps_the_mode(self):
        self.assertEqual(self.run_playbook('allowlist.yml'), 0, self.output[-3000:])
        self.assertEqual(len(self.called('systemctl', 'restart')), 1)
        self.assertEqual(json.loads(self.maas.read_text())['allowedClients'],
                         ['10.89.0.1', '10.89.0.9', '10.89.0.50', '10.89.0.51'])
        self.assertEqual(stat.S_IMODE(self.maas.stat().st_mode), 0o640)
        self.assertNotIn('path-only', self.output)
        self.assertEqual(self.run_playbook('allowlist.yml'), 0, self.output[-3000:])
        self.assertEqual(self.called('systemctl', 'restart'), [])
        self.scenario['unit'] = ['ActiveState=failed', 'ActiveEnterTimestamp=@4102444800']
        self.assertEqual(self.run_playbook('allowlist.yml'), 0, self.output[-3000:])
        self.assertEqual(len(self.called('systemctl', 'restart')), 1)
        self.scenario['unit'] = ['ActiveState=active', 'ActiveEnterTimestamp=@1000']
        self.assertEqual(self.run_playbook('allowlist.yml'), 0, self.output[-3000:])
        self.assertEqual(len(self.called('systemctl', 'restart')), 1)

    def test_prune_keeps_live_nodes_and_the_gateway(self):
        self.maas.write_text(json.dumps({'allowedClients': ['10.89.0.1', '10.89.0.9', '10.89.0.60', '192.168.1.9']}))
        self.assertEqual(self.run_playbook('allowlist.yml', ai_sdlc_allowlist_prune=True,
                                           ai_sdlc_allowlist_prune_network='10.89.0.0/24'), 0, self.output[-3000:])
        self.assertEqual(json.loads(self.maas.read_text())['allowedClients'],
                         ['10.89.0.1', '10.89.0.60', '192.168.1.9', '10.89.0.50', '10.89.0.51'])
        self.assertIn('stopped-control-plane', self.output)

    def test_prune_requires_discovery(self):
        self.assert_failed('allowlist.yml', 'needs ai_sdlc_allowlist_discover=true', ai_sdlc_allowlist_prune=True,
                           ai_sdlc_allowlist_prune_network='10.89.0.0/24', ai_sdlc_allowlist_discover=False)

    # -- caches ----------------------------------------------------------------

    def backup(self, files):
        backup = self.tmp / 'backup'
        for name, content in files.items():
            (backup / name).parent.mkdir(parents=True, exist_ok=True)
            (backup / name).write_text(content)
        return backup

    def test_caches_require_shared_storage(self):
        for key in ('n1', 'n2'):
            self.scenario['containers'][key]['Mounts'] = []
        self.assert_failed('caches.yml', 'created without --shared-storage')

    def test_cache_claim_bound_elsewhere_is_refused(self):
        self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t', bound_to=('ai-sdlc-ci', 'another-claim'))
        self.assert_failed('caches.yml', 'is not bound to ai-sdlc-ci/' + TEKTON_CLAIM)

    def test_cache_directory_symlink_is_refused(self):
        path = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t', directory=False)
        (self.tmp / 'victim').mkdir()
        path.symlink_to(self.tmp / 'victim')
        self.assert_failed('caches.yml', 'missing or not a directory', ai_sdlc_tekton_cache_backup=str(self.backup({'repository/a': 'x'})))
        self.assertEqual(list((self.tmp / 'victim').iterdir()), [])

    def test_restore_fills_an_empty_cache_once(self):
        path = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        backup = self.backup({'repository/org/a.jar': 'jar'})
        # Without a catalog a restore needs the opt-out from the top-up fill.
        as_is = {'ai_sdlc_tekton_project': '', 'ai_sdlc_tekton_fill_after_restore': False}
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup), **as_is), 0,
                         self.output[-3000:])
        self.assertEqual((path / 'repository/org/a.jar').read_text(), 'jar')
        (backup / 'repository/org/a.jar').write_text('changed')
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup), **as_is), 0,
                         self.output[-3000:])
        self.assertEqual((path / 'repository/org/a.jar').read_text(), 'jar')
        self.assertEqual(self.fills(), [])

    def test_forced_restore_never_writes_through_planted_links(self):
        path = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        victim = self.tmp / 'victim'
        (victim / 'dir').mkdir(parents=True)
        (victim / 'file').write_text('original')
        (path / 'file').symlink_to(victim / 'file')
        (path / 'dir').symlink_to(victim / 'dir')
        backup = self.backup({'file': 'cache', 'dir/inner': 'cache'})
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup),
                                           ai_sdlc_cache_restore_force=True), 0, self.output[-3000:])
        self.assertEqual((victim / 'file').read_text(), 'original')
        self.assertEqual(list((victim / 'dir').iterdir()), [])
        self.assertFalse((path / 'file').is_symlink())
        self.assertEqual((path / 'dir/inner').read_text(), 'cache')

    def test_chown_changes_links_not_their_targets(self):
        groups = [g for g in ([4242] if os.getuid() == 0 else os.getgroups()) if g != os.getgid()]
        if not groups:
            self.skipTest('no second group to hand the cache to')
        path = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        victim = self.tmp / 'victim-file'
        victim.write_text('outside')
        backup = self.backup({'repository/a.jar': 'jar'})
        (backup / 'repository/link').symlink_to(victim)
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup),
                                           ai_sdlc_tekton_cache_group=str(groups[0])), 0, self.output[-3000:])
        self.assertEqual(victim.stat().st_gid, os.getgid())
        self.assertEqual(os.lstat(path / 'repository/link').st_gid, groups[0])
        self.assertEqual((path / 'repository/a.jar').stat().st_gid, groups[0])

    def test_forced_restore_refuses_a_mount_below_the_cache(self):
        path = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        (path / 'mounted').mkdir()
        (path / 'mounted/keep').write_text('x')
        mountinfo = self.tmp / 'mountinfo'
        mountinfo.write_text('22 1 0:21 / / rw - ext4 /dev/x rw\n'
                             '90 22 0:21 /elsewhere %s rw - ext4 /dev/x rw\n' % (path / 'mounted'))
        self.assert_failed('caches.yml', 'has mount points at or below it',
                           ai_sdlc_tekton_cache_backup=str(self.backup({'a': 'b'})),
                           ai_sdlc_cache_restore_force=True, ai_sdlc_mountinfo=str(mountinfo))
        self.assertTrue((path / 'mounted/keep').exists())

    def test_an_interrupted_restore_is_redone(self):
        path = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        (path / 'partial').write_text('half')
        (path / '.ai-sdlc-restore-incomplete').write_text('restore in progress\n')
        backup = self.backup({'repository/org/a.jar': 'jar'})
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup)), 0, self.output[-3000:])
        self.assertEqual(sorted(p.name for p in path.iterdir()), ['repository'])

    def fills(self):
        return [c['argv'] for c in self.called('python3', 'tools/tekton_ci_run.py', 'maven-dependencies')]

    def seed_variables(self):
        return {'ai_sdlc_dependency_cache': True, 'ai_sdlc_dependency_cache_manifest': 'm.json',
                'ai_sdlc_dependency_cache_source': str(self.tmp), 'ai_sdlc_dependency_cache_revision': 'b' * 40,
                'ai_sdlc_dependency_cache_seed_from_tekton': True}

    def test_a_restored_cache_is_filled_before_the_dependency_cache_is_seeded(self):
        tekton = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        deps = self.claim('ai-sdlc-ci', DEPS_CLAIM, 'pvc-d')
        # A backup taken before the -browser pipelines: the fill adds the rest.
        backup = self.backup({'repository/org/a.jar': 'jar'})
        self.scenario['fillWrites'] = {str(tekton / 'repository/org/browser.jar'): 'browser'}
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup),
                                           **self.seed_variables()), 0, self.output[-3000:])
        fills = self.fills()
        self.assertEqual([argv[argv.index('--module') + 1] for argv in fills], ['rest-villains', 'rest-heroes'])
        for argv in fills:
            self.assertEqual(argv[argv.index('--resolution') + 1], 'verify')
            self.assertEqual(argv[argv.index('--project') + 1], 'catalog.json')
            self.assertNotIn('--maven-mirror-url', argv)
        self.assertFalse((tekton / '.ai-sdlc-fill-pending').exists())
        # The seed copied the filled cache, so it ran after the fill.
        self.assertEqual((deps / 'org/a.jar').read_text(), 'jar')
        self.assertEqual((deps / 'org/browser.jar').read_text(), 'browser')
        order = [i for i, c in enumerate(self.calls) if c['tool'] == 'python3']
        kinds = [self.calls[i]['argv'][:2] for i in order]
        self.assertLess(max(i for i, k in enumerate(kinds) if k == ['tools/tekton_ci_run.py', 'maven-dependencies']),
                        kinds.index(['tools/dependency_cache_install.py', 'prepare']))
        self.assertEqual(len(self.called('python3', 'tools/dependency_cache_install.py', 'seal')), 1)
        # A cache already restored and filled is left alone.
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup)), 0, self.output[-3000:])
        self.assertEqual(self.fills(), [])

    def test_an_interrupted_fill_after_a_restore_reruns_and_blocks_the_seed(self):
        tekton = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        self.claim('ai-sdlc-ci', DEPS_CLAIM, 'pvc-d')
        backup = self.backup({'repository/org/a.jar': 'jar'})
        self.scenario['buildExit'] = 1
        self.assertNotEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup),
                                              **self.seed_variables()), 0, self.output[-3000:])
        self.assertTrue((tekton / '.ai-sdlc-fill-pending').exists())
        self.assertEqual(self.called('python3', 'tools/dependency_cache_install.py', 'prepare'), [])
        # The next run fills the restored cache (not restored again), with
        # the listed modules and resolution, then seeds and seals.
        self.scenario['buildExit'] = 0
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup),
                                           ai_sdlc_tekton_fill_modules=['rest-heroes'],
                                           ai_sdlc_tekton_fill_resolution='no-tests', **self.seed_variables()),
                         0, self.output[-3000:])
        fills = self.fills()
        self.assertEqual([argv[argv.index('--module') + 1] for argv in fills], ['rest-heroes'])
        self.assertEqual(fills[0][fills[0].index('--resolution') + 1], 'no-tests')
        self.assertFalse((tekton / '.ai-sdlc-fill-pending').exists())
        self.assertEqual(len(self.called('python3', 'tools/dependency_cache_install.py', 'seal')), 1)

    def test_a_restore_without_the_fill_uses_the_backup_as_is(self):
        tekton = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        backup = self.backup({'repository/org/a.jar': 'jar'})
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup),
                                           ai_sdlc_tekton_fill_after_restore=False, ai_sdlc_tekton_project=''),
                         0, self.output[-3000:])
        self.assertEqual(self.fills(), [])
        self.assertEqual(sorted(p.name for p in tekton.iterdir()), ['repository'])

    def test_a_restore_to_top_up_requires_the_catalog_before_any_change(self):
        tekton = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        deps = self.claim('ai-sdlc-ci', DEPS_CLAIM, 'pvc-d')
        backup = self.backup({'repository/org/a.jar': 'jar'})
        self.assert_failed('caches.yml', 'ai_sdlc_tekton_fill_after_restore=false',
                           ai_sdlc_tekton_cache_backup=str(backup), ai_sdlc_tekton_project='', **self.seed_variables())
        # Refused before the restore: nothing copied, no pending fill left.
        self.assertEqual(list(tekton.iterdir()), [])
        # The opt-out rerun then restores, seeds and seals the backup as is.
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(backup), ai_sdlc_tekton_project='',
                                           ai_sdlc_tekton_fill_after_restore=False, **self.seed_variables()),
                         0, self.output[-3000:])
        self.assertEqual(self.fills(), [])
        self.assertEqual(sorted(p.name for p in tekton.iterdir()), ['repository'])
        self.assertEqual((deps / 'org/a.jar').read_text(), 'jar')
        self.assertEqual(len(self.called('python3', 'tools/dependency_cache_install.py', 'seal')), 1)

    def test_the_opt_out_drops_a_pending_top_up_and_seeds_the_backup(self):
        tekton = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        deps = self.claim('ai-sdlc-ci', DEPS_CLAIM, 'pvc-d')
        # Left by an earlier run whose top-up fill did not finish.
        (tekton / 'repository/org').mkdir(parents=True)
        (tekton / 'repository/org/a.jar').write_text('jar')
        (tekton / '.ai-sdlc-fill-pending').write_text('fill pending\n')
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_backup=str(self.backup({'repository/b': 'x'})),
                                           ai_sdlc_tekton_fill_after_restore=False, **self.seed_variables()),
                         0, self.output[-3000:])
        self.assertIn('ai_sdlc_cache_restore_force=true', self.output)
        self.assertFalse((tekton / '.ai-sdlc-fill-pending').exists())
        self.assertEqual(self.fills(), [])
        self.assertEqual((deps / 'org/a.jar').read_text(), 'jar')

    def test_a_pending_fill_without_a_backup_is_never_seeded(self):
        tekton = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        self.claim('ai-sdlc-ci', DEPS_CLAIM, 'pvc-d')
        (tekton / 'repository').mkdir()
        (tekton / '.ai-sdlc-fill-pending').write_text('fill pending\n')
        self.assert_failed('caches.yml', 'holds a Tekton cache fill or restore that did not finish', **self.seed_variables())
        self.assertEqual(self.called('python3', 'tools/dependency_cache_install.py', 'seal'), [])

    def test_a_mirror_url_with_a_repository_manager_is_refused_before_the_restore(self):
        tekton = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        self.scenario['taskEgress'] = 'repository-manager'
        self.assert_failed('caches.yml', 'Leave ai_sdlc_tekton_maven_mirror_url empty',
                           ai_sdlc_tekton_cache_backup=str(self.backup({'repository/a': 'x'})),
                           ai_sdlc_tekton_maven_mirror_url='http://proxy.example:8080/maven2')
        self.assertEqual(list(tekton.iterdir()), [])

    def test_an_empty_cache_without_a_backup_is_filled_once(self):
        tekton = self.claim('ai-sdlc-ci', TEKTON_CLAIM, 'pvc-t')
        self.scenario['fillWrites'] = {str(tekton / 'repository/org/a.jar'): 'jar'}
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_fill=True), 0, self.output[-3000:])
        self.assertEqual(len(self.fills()), 2)
        self.assertFalse((tekton / '.ai-sdlc-fill-pending').exists())
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache_fill=True), 0, self.output[-3000:])
        self.assertEqual(self.fills(), [])

    def test_a_partly_restored_dependency_cache_is_never_sealed(self):
        path = self.claim('ai-sdlc-ci', DEPS_CLAIM, 'pvc-d')
        (path / 'org').mkdir()
        (path / '.ai-sdlc-restore-incomplete').write_text('restore in progress\n')
        self.assert_failed('caches.yml', 'holds a restore that did not finish', ai_sdlc_tekton_cache=False,
                           ai_sdlc_dependency_cache=True, ai_sdlc_dependency_cache_manifest='m.json',
                           ai_sdlc_dependency_cache_source=str(self.tmp), ai_sdlc_dependency_cache_revision='b' * 40)
        self.assertEqual(self.called('python3', 'tools/dependency_cache_install.py', 'seal'), [])

    def test_an_empty_dependency_cache_is_never_sealed(self):
        self.claim('ai-sdlc-ci', DEPS_CLAIM, 'pvc-d')
        self.assert_failed('caches.yml', DEPS_CLAIM + ' is empty', ai_sdlc_tekton_cache=False, ai_sdlc_dependency_cache=True,
                           ai_sdlc_dependency_cache_manifest='m.json', ai_sdlc_dependency_cache_source=str(self.tmp),
                           ai_sdlc_dependency_cache_revision='b' * 40)
        self.assertEqual(len(self.called('python3', 'tools/dependency_cache_install.py', 'prepare')), 1)
        self.assertEqual(self.called('python3', 'tools/dependency_cache_install.py', 'seal'), [])

    def test_a_sealed_dependency_cache_is_left_alone(self):
        self.scenario['pvcs']['ai-sdlc-verifiers/' + DEPS_CLAIM] = {'spec': {'volumeName': 'pvc-d'}, 'status': {'phase': 'Bound'}}
        self.assertEqual(self.run_playbook('caches.yml', ai_sdlc_tekton_cache=False, ai_sdlc_dependency_cache=True,
                                           ai_sdlc_dependency_cache_manifest='m.json',
                                           ai_sdlc_dependency_cache_source=str(self.tmp),
                                           ai_sdlc_dependency_cache_revision='b' * 40), 0, self.output[-3000:])
        self.assertEqual(self.called('python3', 'tools/dependency_cache_install.py', 'prepare'), [])
        # seal still runs: it finishes an interrupted hand-over of the sealed claim.
        self.assertEqual(len(self.called('python3', 'tools/dependency_cache_install.py', 'seal')), 1)

    # -- rearm and site ----------------------------------------------------

    def test_rearm_requires_the_opt_in(self):
        self.assert_failed('rearm.yml', 'run with -e ai_sdlc_rearm=true to opt in',
                           ai_sdlc_rearm_repository='example/app', ai_sdlc_rearm_issues=[1])
        self.assertEqual(self.called('gh'), [])

    def test_rearm_skips_removal_where_the_label_is_absent(self):
        self.scenario['issueLabels'] = {'2': ['bug']}
        self.assertEqual(self.run_playbook('rearm.yml', ai_sdlc_rearm=True, ai_sdlc_rearm_repository='example/app',
                                           ai_sdlc_rearm_issues=[14, 2], ai_sdlc_rearm_pause_seconds=0), 0,
                         self.output[-3000:])
        edits = [(c['argv'][2], c['argv'][5]) for c in self.called('gh', 'issue', 'edit')]
        self.assertEqual(edits, [('14', '--remove-label'), ('14', '--add-label'), ('2', '--add-label')])

    def test_rearm_stops_when_a_removal_fails(self):
        self.scenario['failRemove'] = ['14']
        self.assertNotEqual(self.run_playbook('rearm.yml', ai_sdlc_rearm=True, ai_sdlc_rearm_repository='example/app',
                                              ai_sdlc_rearm_issues=[14], ai_sdlc_rearm_pause_seconds=0), 0)
        self.assertEqual([c for c in self.called('gh', 'issue', 'edit') if '--add-label' in c['argv']], [])

    def test_rearm_refuses_issues_given_as_a_string(self):
        self.assert_failed('rearm.yml', 'as a list of numbers', ai_sdlc_rearm=True, ai_sdlc_rearm_repository='example/app',
                           ai_sdlc_rearm_issues='14')
        self.assertEqual(self.called('gh', 'issue'), [])

    def test_rearm_hides_the_session_and_relabels_in_order(self):
        # Verbose output prints command output unless no_log hides it.
        self.assertEqual(self.run_playbook('rearm.yml', verbose=True, ai_sdlc_rearm=True, ai_sdlc_rearm_repository='example/app',
                                           ai_sdlc_rearm_issues=[14, 2], ai_sdlc_rearm_pause_seconds=0), 0,
                         self.output[-3000:])
        self.assertNotIn('gh-session-details-marker', self.output)
        edits = [(c['argv'][2], c['argv'][5]) for c in self.called('gh', 'issue', 'edit')]
        self.assertEqual(edits, [('14', '--remove-label'), ('2', '--remove-label'), ('14', '--add-label'), ('2', '--add-label')])

    def test_site_runs_no_outward_or_cluster_step_unless_enabled(self):
        self.assertEqual(self.run_playbook('site.yml', ai_sdlc_site_images=False, ai_sdlc_site_cluster=False,
                                           ai_sdlc_site_allowlist=False, ai_sdlc_site_caches=False,
                                           ai_sdlc_rearm_repository='example/app', ai_sdlc_rearm_issues=[1]), 0,
                         self.output[-3000:])
        self.assertEqual(self.called('gh'), [])
        self.assertFalse(self.install_log.exists())

    # -- evaluation kit playbooks ----------------------------------------------

    RUN_ID = 'run1'
    EVAL_REPOSITORY = 'os-santiago/ai-sdlc-eval-go-run1'

    def eval_source(self):
        """The evaluation tools of the fake checkout: stubs, plus the real corpus."""
        tools = self.source / 'tools/evaluation'
        (tools / 'corpus/v1').mkdir(parents=True, exist_ok=True)
        shutil.copy(REPO / 'tools/evaluation/corpus/v1/corpus.json', tools / 'corpus/v1/corpus.json')
        body = (ROOT / 'tests/stub_eval_tool.py').read_text()
        for name in ('eval_repos', 'seed', 'run_battery', 'eval_report'):
            (tools / (name + '.py')).write_text(body)
        self.cell = self.tmp / 'out/go'
        self.repos = self.tmp / 'out/repositories'
        self.go_ids = [d['id'] for d in json.loads((tools / 'corpus/v1/corpus.json').read_text())['issues']
                       if d['repository'] == 'go']

    def eval_vars(self, **variables):
        values = {'ai_sdlc_eval_run_id': self.RUN_ID, 'ai_sdlc_eval_role': 'go', 'ai_sdlc_eval_cell': 'hosted-api',
                  'ai_sdlc_eval_cell_dir': str(self.cell), 'ai_sdlc_eval_repos_dir': str(self.repos),
                  'ai_sdlc_images_lock': str(self.tmp / 'images/images.lock.json'), 'ai_sdlc_revision': ''}
        values.update(variables)
        return values

    def eval_calls(self, tool):
        if not self.eval_log.exists():
            return []
        return [c['argv'] for c in map(json.loads, self.eval_log.read_text().splitlines()) if c['tool'] == tool]

    def commit_source(self):
        """Make the fake checkout a repository and return its revision, which the playbooks check."""
        git = ['git', '-C', str(self.source), '-c', 'user.name=t', '-c', 'user.email=t@example.invalid']
        subprocess.run(git + ['init', '--quiet'], check=True)
        subprocess.run(git + ['add', '--all'], check=True)
        subprocess.run(git + ['commit', '--quiet', '-m', 'fixture'], check=True)
        return subprocess.run(git + ['rev-parse', 'HEAD'], check=True, capture_output=True, text=True).stdout.strip()

    def seed_record(self, ids=None):
        self.cell.mkdir(parents=True, exist_ok=True)
        rows = [{'id': i, 'repository': self.EVAL_REPOSITORY, 'action': 'exists', 'number': 10 + n}
                for n, i in enumerate(ids if ids is not None else self.go_ids)]
        (self.cell / 'seed.jsonl').write_text('\n'.join(json.dumps(r) for r in rows) + '\n{"summary": {}}\n')

    def test_corpus_creates_the_repository_once_and_reseeds_idempotently(self):
        self.eval_source()
        self.assertEqual(self.run_playbook('corpus.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.assertEqual(self.eval_calls('eval_repos'), [['create', '--role', 'go', '--run-id', self.RUN_ID, '--work-dir',
                                                          str(self.repos), '--owner', 'os-santiago']])
        seeds = self.eval_calls('seed')
        self.assertEqual(len(seeds), 1)
        self.assertEqual(seeds[0][seeds[0].index('--repository') + 1], 'go=' + self.EVAL_REPOSITORY)
        self.assertEqual(seeds[0][seeds[0].index('--only') + 1].split(','), self.go_ids)
        self.assertEqual(json.loads((self.cell / 'repository.json').read_text())['repository'], self.EVAL_REPOSITORY)
        self.assertEqual(stat.S_IMODE((self.cell / 'seed.jsonl').stat().st_mode), 0o600)
        # A rerun with the same run id reuses the repository and reseeds (seed.py matches by title).
        self.scenario['repos'] = [self.EVAL_REPOSITORY]
        self.eval_log.unlink()
        self.assertEqual(self.run_playbook('corpus.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.assertEqual(self.eval_calls('eval_repos'), [])
        self.assertEqual(len(self.eval_calls('seed')), 1)

    def test_corpus_refuses_an_existing_repository_without_this_runs_record(self):
        self.eval_source()
        self.scenario['repos'] = [self.EVAL_REPOSITORY]
        self.assert_failed('corpus.yml', 'it is not reused', **self.eval_vars())
        self.assertEqual(self.eval_calls('eval_repos'), [])
        self.assertEqual(self.eval_calls('seed'), [])

    def test_corpus_refuses_a_recorded_repository_that_is_gone(self):
        self.eval_source()
        self.assertEqual(self.run_playbook('corpus.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.scenario['repos'] = []
        self.eval_log.unlink()
        self.assert_failed('corpus.yml', 'which no longer exists', **self.eval_vars())
        self.assertEqual(self.eval_calls('seed'), [])

    def test_corpus_refuses_a_record_of_another_repository(self):
        self.eval_source()
        self.assertEqual(self.run_playbook('corpus.yml', **self.eval_vars()), 0, self.output[-3000:])
        record = self.cell / 'repository.json'
        record.write_text(json.dumps(dict(json.loads(record.read_text()), repository='os-santiago/ai-sdlc-eval-go-other')))
        self.scenario['repos'] = [self.EVAL_REPOSITORY]
        self.eval_log.unlink()
        self.assert_failed('corpus.yml', 'does not record ' + self.EVAL_REPOSITORY, **self.eval_vars())
        self.assertEqual(self.eval_calls('seed'), [])

    def test_corpus_refuses_to_guess_when_gh_cannot_answer(self):
        self.eval_source()
        self.scenario['repoViewError'] = 'HTTP 401: Bad credentials'
        self.assert_failed('corpus.yml', 'Could not check ' + self.EVAL_REPOSITORY + ' with gh', **self.eval_vars())
        self.assertIn('Bad credentials', self.output)
        self.assertNotIn('no longer exists', self.output)
        self.assertEqual(self.eval_calls('eval_repos'), [])

    def test_run_keeps_an_unreadable_battery_and_runs_again(self):
        self.eval_source()
        self.seed_record()
        (self.cell / 'battery.json').write_text('{"schemaVersion": 3, "iss')
        self.assertEqual(self.run_playbook('run.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.assertEqual(len(self.eval_calls('run_battery')), 1)
        # Kept as corrupt, never as a partial report the joined report would choke on.
        self.assertEqual(glob.glob(str(self.cell / 'battery-partial-*.json')), [])
        self.assertEqual(len(glob.glob(str(self.cell / 'battery-corrupt-*.json'))), 1)
        self.scenario['tables'] = []
        self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
        self.assertEqual(self.run_playbook('report.yml', **self.eval_vars()), 0, self.output[-3000:])
        argv = self.eval_calls('eval_report')[0]
        # Named as unreadable (the report marks the run resumed), never joined as a battery.
        self.assertEqual([a for a in argv if 'corrupt' in a and not a.startswith('--unreadable-battery=')], [])
        self.assertEqual(len([a for a in argv if a.startswith('--unreadable-battery=')]), 1)

    def test_recreate_refuses_an_existing_cluster_the_kit_did_not_expect(self):
        self.assert_failed('cluster.yml', 'rerun with --confirm %s@uid-1' % CLUSTER, **self.recreate(ai_sdlc_expect_no_cluster=True))
        self.assert_nothing_deleted()
        self.assertTrue((self.state / 'ownership.json').exists())

    def test_a_stale_ownership_record_is_replaced_without_deleting_anything(self):
        # kind delete leaves <state>/<cluster>/ownership.json behind: nothing to delete, no confirmation.
        self.scenario['clusters'] = []
        for key in ('n1', 'n2'):
            self.scenario['containers'].pop(key)
        self.assertEqual(self.run_playbook('cluster.yml', **self.recreate(ai_sdlc_expect_no_cluster=True)), 0,
                         self.output[-3000:])
        self.assertEqual(self.called('kind', 'delete'), [])
        self.assertFalse((self.state / 'ownership.json').exists())
        self.assertTrue(self.install_log.exists())

    def test_recreate_refuses_while_an_installer_holds_the_cluster_lock(self):
        # An installer an interrupted playbook started still runs: its cluster is never deleted under it.
        with open(self.state / 'ansible-install.lock', 'w') as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.assert_failed('cluster.yml', 'An installer still holds', **self.recreate(ai_sdlc_expected_cluster_uid='uid-1'))
        self.assert_nothing_deleted()

    def test_corpus_check_mode_creates_nothing(self):
        self.eval_source()
        self.assertEqual(self.run_playbook('corpus.yml', check=True, **self.eval_vars()), 0, self.output[-3000:])
        self.assertEqual(self.eval_calls('eval_repos'), [])
        self.assertEqual(self.eval_calls('seed'), [])
        self.assertFalse((self.cell / 'repository.json').exists())

    def test_run_scores_the_seeded_issues_once(self):
        self.eval_source()
        self.seed_record()
        revision = self.commit_source()
        self.assertEqual(self.run_playbook('run.yml', **self.eval_vars(ai_sdlc_revision=revision)), 0, self.output[-3000:])
        runs = self.eval_calls('run_battery')
        self.assertEqual(len(runs), 1)
        argv = runs[0]
        value = lambda flag: argv[argv.index(flag) + 1]
        self.assertEqual(value('--repository'), self.EVAL_REPOSITORY)
        self.assertEqual(value('--issues'), ','.join(str(10 + n) for n in range(len(self.go_ids))))
        self.assertEqual(value('--corpus'), str(self.source / 'tools/evaluation/corpus/v1/corpus.json'))
        self.assertEqual((value('--cell-model-path'), value('--attempts'), value('--timeout-minutes'), value('--settle-minutes')),
                         ('hosted-api', '2', '15', '5'))
        self.assertEqual(value('--installation-revision'), revision)
        self.assertEqual(value('--kubeconfig'), str(self.state / 'kubeconfig'))
        self.assertEqual(value('--context'), 'kind-' + CLUSTER)
        # A finished report is never run again.
        self.eval_log.unlink()
        self.assertEqual(self.run_playbook('run.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.assertEqual(self.eval_calls('run_battery'), [])

    def test_run_keeps_a_partial_battery_and_runs_again(self):
        self.eval_source()
        self.seed_record()
        (self.cell / 'battery.json').write_text(json.dumps({'issues': [], 'inProgress': []}))
        self.assertEqual(self.run_playbook('run.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.assertEqual(len(self.eval_calls('run_battery')), 1)
        partial = glob.glob(str(self.cell / 'battery-partial-*.json'))
        self.assertEqual(len(partial), 1)
        self.assertIn('inProgress', json.loads(Path(partial[0]).read_text()))
        # A unique name, not only the second: two interruptions in one second never collide.
        self.assertRegex(Path(partial[0]).name, r'^battery-partial-\d{8}T\d{6}Z-[A-Za-z0-9_]+\.json$')
        (self.cell / 'battery.json').write_text(json.dumps({'issues': [], 'inProgress': [{'second': True}]}))
        self.eval_log.unlink()
        self.assertEqual(self.run_playbook('run.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.assertEqual(len(glob.glob(str(self.cell / 'battery-partial-*.json'))), 2)

    def test_run_requires_every_definition_seeded(self):
        self.eval_source()
        self.seed_record(self.go_ids[:-1])
        self.assert_failed('run.yml', 'lacks issue numbers for ' + self.go_ids[-1], **self.eval_vars())
        self.assertEqual(self.eval_calls('run_battery'), [])

    def test_run_refuses_a_cluster_other_than_the_recorded_one(self):
        self.eval_source()
        self.seed_record()
        self.assert_failed('run.yml', 'the one this evaluation run recorded', **self.eval_vars(ai_sdlc_expected_cluster_uid='uid-9'))
        self.assertEqual(self.eval_calls('run_battery'), [])

    def test_run_refuses_a_cluster_without_its_ownership_record(self):
        self.eval_source()
        self.seed_record()
        (self.state / 'ownership.json').unlink()
        self.assert_failed('run.yml', 'no matching installer ownership record', **self.eval_vars())
        self.assertEqual(self.eval_calls('run_battery'), [])

    # -- evaluation on OpenShift (#1621) ---------------------------------

    def openshift_record(self, **change):
        """An OpenShift installation record in place of the kind marker."""
        (self.state / 'ownership.json').unlink()
        record = {'cluster': CLUSTER, 'platform': 'openshift', 'context': 'admin/api-x:6443', 'clusterUID': 'uid-1'}
        record.update(change)
        (self.state / 'openshift-ownership.json').write_text(json.dumps(record))
        self.scenario['clusters'] = []

    def kubectl_contexts(self):
        return {c['argv'][c['argv'].index('--context') + 1] for c in self.calls if c['tool'] == 'kubectl'}

    def test_run_on_openshift_checks_the_record_and_binds_its_context(self):
        self.eval_source()
        self.seed_record()
        self.openshift_record()
        self.assertEqual(self.run_playbook('run.yml', **self.eval_vars(ai_sdlc_platform='openshift')), 0, self.output[-3000:])
        argv = self.eval_calls('run_battery')[0]
        self.assertEqual(argv[argv.index('--context') + 1], 'admin/api-x:6443')
        self.assertEqual(self.called('kind'), [])
        self.assertEqual(self.kubectl_contexts(), {'admin/api-x:6443'})

    def test_report_on_openshift_measures_and_fetches_through_the_recorded_context(self):
        self.eval_source()
        self.seed_record()
        self.openshift_record()
        self.scenario['tables'] = []
        self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
        self.assertEqual(self.run_playbook('report.yml', **self.eval_vars(ai_sdlc_platform='openshift')), 0, self.output[-3000:])
        argv = self.eval_calls('eval_report')[0]
        self.assertEqual(argv[argv.index('--context') + 1], 'admin/api-x:6443')
        self.assertEqual(self.called('kind'), [])
        self.assertEqual(self.kubectl_contexts(), {'admin/api-x:6443'})
        self.assertTrue([c for c in self.calls if c['tool'] == 'kubectl' and c['stdin']], 'the measurement ran')

    def test_openshift_evaluation_refuses_a_mismatched_or_missing_record(self):
        missing = lambda: (self.state / 'openshift-ownership.json').unlink()
        cases = (('run.yml', dict(clusterUID='uid-9'), {}, None, 'is not the cluster its OpenShift installation record names'),
                 ('report.yml', dict(clusterUID='uid-9'), {}, None, 'is not the cluster its OpenShift installation record names'),
                 ('run.yml', {}, {}, missing, 'is not the OpenShift installation of'),
                 ('report.yml', {}, {}, missing, 'is not the OpenShift installation of'),
                 ('run.yml', dict(platform='kind'), {}, None, 'is not the OpenShift installation of'),
                 ('report.yml', dict(platform='kind'), {}, None, 'is not the OpenShift installation of'),
                 ('report.yml', dict(cluster='other'), {}, None, 'is not the OpenShift installation of'),
                 # A record from before the installer refused such names: named as such, not as missing.
                 ('run.yml', dict(context='equipo a'), {}, None, 'which is not a supported context name'),
                 ('report.yml', dict(context='team+admin'), {}, None, 'which is not a supported context name'),
                 ('report.yml', {}, dict(ai_sdlc_expected_cluster_uid='uid-9'), None, 'the one this evaluation run recorded'),
                 # An extra var outranks the recorded context's set_fact: refused, never used.
                 ('run.yml', {}, dict(ai_sdlc_kube_context='other-ctx'), None, 'is not the context admin/api-x:6443'),
                 ('report.yml', {}, dict(ai_sdlc_kube_context='other-ctx'), None, 'is not the context admin/api-x:6443'))
        for playbook, record, variables, prepare, message in cases:
            with self.subTest(playbook=playbook, record=record, variables=variables, missing=bool(prepare)):
                # A fresh fixture per case: the previous one is removed first.
                self.doCleanups()
                self.setUp()
                self.eval_source()
                self.seed_record()
                self.openshift_record(**record)
                if prepare:
                    prepare()
                self.scenario['tables'] = []
                self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
                self.assert_failed(playbook, message, **self.eval_vars(ai_sdlc_platform='openshift', **variables))
                self.assertEqual(self.eval_calls('run_battery') + self.eval_calls('eval_report'), [])
                self.assertEqual([c for c in self.calls if c['tool'] == 'kubectl' and c['stdin']], [], 'no measurement')
                self.assertNotIn('other-ctx', self.kubectl_contexts())

    def test_tools_before_context_run_on_kind_and_are_refused_on_openshift(self):
        # The worktree flow runs these playbooks with the tools of an older
        # revision, whose parsers lack --context (CodeRabbit on #1633).
        for platform in ('kind', 'openshift'):
            with self.subTest(platform=platform):
                self.doCleanups()
                self.setUp()
                self.eval_source()
                self.seed_record()
                self.scenario['oldEvalTools'] = ['run_battery', 'eval_report']
                self.scenario['tables'] = []
                self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
                if platform == 'openshift':
                    self.openshift_record()
                    for playbook in ('run.yml', 'report.yml'):
                        self.assert_failed(playbook, 'has no --context option', **self.eval_vars(ai_sdlc_platform='openshift'))
                    self.assertEqual(self.eval_calls('run_battery') + self.eval_calls('eval_report'), [])
                    continue
                self.assertEqual(self.run_playbook('run.yml', **self.eval_vars()), 0, self.output[-3000:])
                self.assertEqual(self.run_playbook('report.yml', **self.eval_vars()), 0, self.output[-3000:])
                battery, report = self.eval_calls('run_battery')[0], self.eval_calls('eval_report')[0]
                self.assertIn('--fetch-console', report)
                self.assertNotIn('--context', battery + report)
                self.assertEqual(battery[battery.index('--kubeconfig') + 1], str(self.state / 'kubeconfig'))

    def test_kind_evaluation_ignores_an_openshift_record_and_refuses_an_unknown_platform(self):
        self.eval_source()
        self.seed_record()
        (self.state / 'openshift-ownership.json').write_text(json.dumps(
            {'cluster': CLUSTER, 'platform': 'openshift', 'context': 'admin', 'clusterUID': 'uid-1'}))
        (self.state / 'ownership.json').unlink()
        self.assert_failed('run.yml', 'no matching installer ownership record', **self.eval_vars())
        self.assert_failed('run.yml', 'ai_sdlc_platform (kind or openshift)', **self.eval_vars(ai_sdlc_platform='crc'))
        self.assertEqual(self.eval_calls('run_battery'), [])

    def test_report_joins_the_measurement_and_the_console_once(self):
        self.eval_source()
        self.seed_record()
        self.scenario['tables'] = ['execution_requests']
        self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
        self.assertEqual(self.run_playbook('report.yml', **self.eval_vars()), 0, self.output[-3000:])
        reports = self.eval_calls('eval_report')
        self.assertEqual(len(reports), 1)
        argv = reports[0]
        measured = sorted((self.cell / 'measure').glob('report-*.json'))
        self.assertEqual(len(measured), 1)
        self.assertEqual(argv[argv.index('--measure') + 1], str(measured[0]))
        self.assertIn('--fetch-console', argv)
        self.assertEqual(argv[argv.index('--context') + 1], 'kind-' + CLUSTER)
        expect = {d['id']: d['expect'] for d in json.loads(
            (self.source / 'tools/evaluation/corpus/v1/corpus.json').read_text())['issues']}
        seeded = [argv[i + 1] for i, a in enumerate(argv) if a == '--seeded']
        self.assertEqual(seeded, ['%s#%d=%s' % (self.EVAL_REPOSITORY, 10 + n, expect[i]) for n, i in enumerate(self.go_ids)])
        self.assertTrue((self.cell / 'report/eval-report.md').exists())
        # The report is kept on a rerun.
        self.eval_log.unlink()
        self.assertEqual(self.run_playbook('report.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.assertEqual(self.eval_calls('eval_report'), [])

    def test_report_joins_the_attempts_of_an_interrupted_battery(self):
        self.eval_source()
        self.seed_record()
        self.scenario['tables'] = []
        self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
        for stamp in ('20261201T020000Z', '20261201T010000Z'):
            (self.cell / ('battery-partial-%s.json' % stamp)).write_text('{"issues": []}')
        # An empty reservation and a corrupt report are named as unreadable, never joined.
        (self.cell / 'battery-partial-20261201T030000Z-x.json').write_text('')
        (self.cell / 'battery-corrupt-20261201T040000Z-y.json').write_text('{"iss')
        self.assertEqual(self.run_playbook('report.yml', **self.eval_vars()), 0, self.output[-3000:])
        argv = self.eval_calls('eval_report')[0]
        batteries = [a.split('=', 1)[1] if a.startswith('--battery=') else argv[i + 1]
                     for i, a in enumerate(argv) if a.startswith('--battery')]
        self.assertEqual(batteries, [str(self.cell / 'battery-partial-20261201T010000Z.json'),
                                     str(self.cell / 'battery-partial-20261201T020000Z.json'), str(self.cell / 'battery.json')])
        unreadable = sorted(a.split('=', 1)[1] for a in argv if a.startswith('--unreadable-battery='))
        self.assertEqual(unreadable, [str(self.cell / 'battery-corrupt-20261201T040000Z-y.json'),
                                      str(self.cell / 'battery-partial-20261201T030000Z-x.json')])

    def measured_since(self):
        query = next(c['argv'] for c in self.calls if c['tool'] == 'kubectl' and c['stdin'])
        return next(a.split('=', 1)[1] for a in query if a.startswith('since='))

    def test_report_measures_from_the_first_attempt_and_scopes_to_the_repository(self):
        # A persistent cluster: records before the cell's first attempt and
        # flows of other repositories are not this cell's.
        self.eval_source()
        self.seed_record()
        self.scenario['tables'] = []
        self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
        (self.cell / 'battery.json').write_text(json.dumps({'issues': [
            {'issue': 10, 'attempts': [{'startedAt': '2026-12-01T05:00:00Z'}]}], 'summary': {}}))
        (self.cell / 'battery-partial-20261201T040000Z.json').write_text(json.dumps({'issues': [
            {'issue': 10, 'attempts': [{'startedAt': '2026-12-01T03:00:00Z'}]}],
            'inProgress': [{'issue': 11, 'startedAt': '2026-12-01T02:00:00Z'}]}))
        (self.cell / 'battery-corrupt-20261201T010000Z-x.json').write_text('{"issues": [{"attempts": [{"startedAt": "2026-11-30T00:00:00Z"')
        self.assertEqual(self.run_playbook('report.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.assertEqual(self.measured_since(), '2026-12-01T02:00:00Z')
        argv = self.eval_calls('eval_report')[0]
        self.assertEqual(argv[argv.index('--repository') + 1], self.EVAL_REPOSITORY)

    def test_report_keeps_an_explicit_measure_start_and_counts_all_without_attempts(self):
        self.eval_source()
        self.seed_record()
        self.scenario['tables'] = []
        self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
        self.assertEqual(self.run_playbook('report.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.assertEqual(self.measured_since(), '1970-01-01T00:00:00Z')
        (self.cell / 'battery.json').write_text(json.dumps({'issues': [
            {'issue': 10, 'attempts': [{'startedAt': '2026-12-01T05:00:00Z'}]}], 'summary': {}}))
        shutil.rmtree(self.cell / 'report')
        self.assertEqual(self.run_playbook('report.yml', **self.eval_vars(ai_sdlc_measure_since='2026-11-01T00:00:00Z')), 0,
                         self.output[-3000:])
        self.assertEqual(self.measured_since(), '2026-11-01T00:00:00Z')

    def test_report_rebuilds_from_saved_console_documents(self):
        self.eval_source()
        self.seed_record()
        self.scenario['tables'] = []
        self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
        (self.cell / 'report').mkdir(parents=True)
        for name in ('factory', 'work'):
            (self.cell / 'report' / (name + '.json')).write_text('{}')
        self.assertEqual(self.run_playbook('report.yml', **self.eval_vars()), 0, self.output[-3000:])
        argv = self.eval_calls('eval_report')[0]
        self.assertNotIn('--fetch-console', argv)
        self.assertEqual(argv[argv.index('--factory') + 1], str(self.cell / 'report/factory.json'))

    def test_report_refetches_after_a_half_saved_console_fetch(self):
        self.eval_source()
        self.seed_record()
        self.scenario['tables'] = []
        self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
        (self.cell / 'report').mkdir(parents=True)
        (self.cell / 'report/factory.json').write_text('{"stale": true}')
        self.assertEqual(self.run_playbook('report.yml', **self.eval_vars()), 0, self.output[-3000:])
        self.assertIn('--fetch-console', self.eval_calls('eval_report')[0])
        self.assertEqual(json.loads((self.cell / 'report/factory.json').read_text()), {})

    # -- images: release-lock mode -------------------------------------------

    def release_lock(self, tag, console=None, delivery=None):
        directory = self.tmp / 'release'
        directory.mkdir(exist_ok=True)
        (directory / 'images.lock.json').write_text(json.dumps({'image': {'tag': tag}}))
        if console is not None:
            (directory / 'console-images.json').write_text(json.dumps({'revision': console}))
        if delivery is not None:
            (directory / 'delivery-images.json').write_text(json.dumps({'revision': delivery}))
        return directory / 'images.lock.json'

    def test_images_release_lock_needs_the_delivery_pin_only_with_delivery(self):
        revision = self.commit_source()
        lock = self.release_lock(revision, console=revision)
        # Without the delivery flag no delivery pin is needed.
        self.assertEqual(self.run_playbook('images.yml', ai_sdlc_revision=revision, ai_sdlc_images_mode='release-lock',
                                           ai_sdlc_images_lock=str(lock)), 0, self.output[-3000:])
        # With it, the pin must exist and name the revision.
        self.assert_failed('images.yml', 'delivery-images.json is missing or pins another revision', ai_sdlc_revision=revision,
                           ai_sdlc_images_mode='release-lock', ai_sdlc_images_lock=str(lock),
                           ai_sdlc_install_flags={'delivery': True})
        lock = self.release_lock(revision, console=revision, delivery='e' * 40)
        self.assert_failed('images.yml', 'delivery-images.json is missing or pins another revision', ai_sdlc_revision=revision,
                           ai_sdlc_images_mode='release-lock', ai_sdlc_images_lock=str(lock),
                           ai_sdlc_install_flags={'delivery': True})
        lock = self.release_lock(revision, console=revision, delivery=revision)
        self.assertEqual(self.run_playbook('images.yml', ai_sdlc_revision=revision, ai_sdlc_images_mode='release-lock',
                                           ai_sdlc_images_lock=str(lock), ai_sdlc_install_flags={'delivery': True}), 0,
                         self.output[-3000:])
        self.assertEqual(self.called('gh'), [])

    def test_images_run_refuses_a_reused_set_without_the_delivery_pin(self):
        revision = self.commit_source()
        directory = self.tmp / 'images-run'
        directory.mkdir()
        (directory / 'images.lock.json').write_text(json.dumps({'image': {'tag': revision}}))
        (directory / 'console-images.json').write_text(json.dumps({'revision': revision}))
        variables = {'ai_sdlc_revision': revision, 'ai_sdlc_images_dir': str(directory),
                     'ai_sdlc_images_lock': str(directory / 'images.lock.json')}
        self.assert_failed('images.yml', 'no delivery-images.json', ai_sdlc_install_flags={'delivery': True}, **variables)
        # Without delivery the reused set is used as it is.
        self.assertEqual(self.run_playbook('images.yml', **variables), 0, self.output[-3000:])
        self.assertEqual(self.called('gh'), [])

    def test_images_release_lock_is_used_as_is(self):
        revision = self.commit_source()
        lock = self.release_lock(revision, console=revision)
        self.assertEqual(self.run_playbook('images.yml', ai_sdlc_revision=revision, ai_sdlc_images_mode='release-lock',
                                           ai_sdlc_images_lock=str(lock)), 0, self.output[-3000:])
        self.assertEqual(self.called('gh'), [])
        self.assertIn('Image lock: ' + str(lock), self.output)

    def test_images_release_lock_must_name_the_revision(self):
        revision = self.commit_source()
        lock = self.release_lock('e' * 40, console=revision)
        self.assert_failed('images.yml', 'not ai_sdlc_revision', ai_sdlc_revision=revision,
                           ai_sdlc_images_mode='release-lock', ai_sdlc_images_lock=str(lock))
        lock = self.release_lock(revision, console='e' * 40)
        self.assert_failed('images.yml', 'missing or pins another revision', ai_sdlc_revision=revision,
                           ai_sdlc_images_mode='release-lock', ai_sdlc_images_lock=str(lock))
        self.assertEqual(self.called('gh'), [])

    def test_images_release_lock_refuses_a_symbolic_link(self):
        revision = self.commit_source()
        lock = self.release_lock(revision, console=revision)
        link = self.tmp / 'release/link.json'
        link.symlink_to(lock)
        self.assert_failed('images.yml', 'is not a regular file', ai_sdlc_revision=revision,
                           ai_sdlc_images_mode='release-lock', ai_sdlc_images_lock=str(link))

    # -- cluster: per-run evaluation manifest ----------------------------------

    def test_cluster_installs_through_eval_repos_with_the_manifest(self):
        self.eval_source()
        manifest = str(self.repos / 'ai-sdlc-eval-go-run1.project.json')
        self.assertEqual(self.run_playbook('cluster.yml', ai_sdlc_eval_manifest=manifest,
                                           ai_sdlc_install_flags={'merge': True, 'workers': 2}), 0, self.output[-3000:])
        self.assertEqual(self.install_log.read_text().split(),
                         ['eval_repos.py', 'install', '--manifest', manifest, '--', 'local', '--cluster', CLUSTER,
                          '--provider', 'podman', '--merge', '--workers', '2'])

    def test_cluster_refuses_manifest_flags_beside_the_evaluation_manifest(self):
        manifest = str(self.tmp / 'ai-sdlc-eval-go-run1.project.json')
        self.assert_failed('cluster.yml', 'must not set repository or project-manifest', ai_sdlc_eval_manifest=manifest,
                           ai_sdlc_install_flags={'repository': REPOSITORY})
        self.assert_failed('cluster.yml', 'ai-sdlc-eval-<role>-<run id>.project.json',
                           ai_sdlc_eval_manifest=str(self.tmp / 'other.project.json'), ai_sdlc_install_flags={})
        self.assertFalse(self.install_log.exists())

    def test_site_leaves_the_host_allowlist_off_by_default(self):
        before = self.maas.read_text()
        self.assertEqual(self.run_playbook('site.yml', ai_sdlc_site_images=False, ai_sdlc_site_caches=False), 0,
                         self.output[-3000:])
        self.assertTrue(self.install_log.exists())
        self.assertEqual(self.maas.read_text(), before)
        self.assertEqual(self.called('systemctl'), [])


    # -- measure -------------------------------------------------------------

    def test_measure_reads_in_a_read_only_transaction(self):
        self.scenario['tables'] = ['verification_requests', 'execution_requests']
        self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
        self.assertEqual(self.run_playbook('measure.yml'), 0, self.output[-3000:])
        queries = [c['stdin'] for c in self.calls if c['tool'] == 'kubectl' and c['stdin']]
        self.assertEqual(len(queries), 1)
        self.assertTrue(queries[0].lstrip().split('\n', 2)[2].startswith('BEGIN TRANSACTION READ ONLY;'))
        self.assertTrue(queries[0].rstrip().endswith('ROLLBACK;'))
        self.assertNotIn('FROM tool_calls', queries[0])
        reports = sorted((self.tmp / 'work/measurements').glob('report-*.md'))
        self.assertEqual(len(reports), 1)

    def test_measure_lists_each_execution_with_its_issue(self):
        self.scenario['tables'] = ['execution_requests', 'execution_candidates']
        self.scenario['measurement'] = json.loads((ROOT / 'tests/fixtures/measurement.json').read_text())
        self.assertEqual(self.run_playbook('measure.yml'), 0, self.output[-3000:])
        query = next(c['stdin'] for c in self.calls if c['tool'] == 'kubectl' and c['stdin'])
        listing = query[query.index("'executionList'"):query.index("'reviewRuns'")]
        # The issue comes from the request payload, null unless it is a number.
        self.assertIn("jsonb_typeof(convert_from(e.payload, 'UTF8')::jsonb -> 'issueNumber') = 'number'", listing)
        self.assertIn("(convert_from(e.payload, 'UTF8')::jsonb ->> 'issueNumber') ~ '^[0-9]{1,9}$'", listing)
        self.assertIn('END AS "issueNumber"', listing)


    # -- production ----------------------------------------------------------

    BASE_DIGEST = 'sha256:' + 'e' * 64
    PRODUCTION_REVISION = 'a' * 40

    def serve(self):
        """A local HTTP server in the NodePort range: the smoke checks' target
        and, by HEAD, the registry behind the stub port-forward."""
        test = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_HEAD(self):
                self.send_response(200 if test.served_digest else 404)
                if test.served_digest:
                    self.send_header('Docker-Content-Digest', test.served_digest)
                self.end_headers()

            def do_GET(self):
                test.served_paths.append(self.path)
                body = b'<html>{"status":"UP"}</html>'
                self.send_response(200)
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        for port in range(31500, 32767):
            try:
                server = http.server.ThreadingHTTPServer(('127.0.0.1', port), Handler)
            except OSError:
                continue
            threading.Thread(target=server.serve_forever, daemon=True).start()
            self.addCleanup(server.server_close)
            self.addCleanup(server.shutdown)
            return port
        self.skipTest('no free port in the NodePort range')

    def production(self, **variables):
        self.served_digest = ''
        self.served_paths = []
        ports = [self.serve(), self.serve()]
        self.scenario.update({
            'productionNode': {'metadata': {'name': CLUSTER + '-control-plane'}, 'spec': {},
                               'status': {'addresses': [{'type': 'InternalIP', 'address': '127.0.0.1'}]}},
            'pipelines': ['ai-sdlc-maven-image'], 'registryPort': ports[0], 'pushDigest': self.BASE_DIGEST})
        values = {'ai_sdlc_production_revision': self.PRODUCTION_REVISION, 'ai_sdlc_production_smoke_seconds': 5,
                  'ai_sdlc_production_modules': [
                      {'name': 'rest-villains', 'port': 8084, 'node_port': ports[0], 'database_service': 'villains-db',
                       'database': 'villains_database', 'database_user': 'superbad', 'datasource': 'jdbc',
                       'smoke': PRODUCTION_SMOKE['rest-villains']},
                      {'name': 'rest-heroes', 'port': 8083, 'node_port': ports[1], 'database_service': 'heroes-db',
                       'database': 'heroes_database', 'database_user': 'superman', 'datasource': 'reactive',
                       'smoke': PRODUCTION_SMOKE['rest-heroes']}]}
        values.update(variables)
        return values

    def test_production_deploys_a_root_module_without_a_database(self):
        """Another repository (#otel-example-quarkus): the catalog's root module
        "." built into the image its name names, no database objects, Secret,
        wait or datasource environment, and no page check."""
        values = self.production(
            ai_sdlc_production_repository='os-santiago/otel-example-quarkus',
            ai_sdlc_production_project='runtime/k8s/deploy/tekton-ci/projects/otel-example-quarkus.json')
        port = values['ai_sdlc_production_modules'][0]['node_port']
        values['ai_sdlc_production_modules'] = [
            {'name': 'otel-example-quarkus', 'path': '.', 'port': 8080, 'node_port': port, 'smoke': '/api/users', 'page': ''}]
        self.assertEqual(self.run_production(values), 0, self.output[-3000:])
        (build,) = self.scenario['imageBuilds']
        value = lambda flag: build[build.index(flag) + 1]
        self.assertEqual((value('--module'), value('--image'), value('--repository'), value('--project')),
                         ('.', 'otel-example-quarkus', 'os-santiago/otel-example-quarkus',
                          'runtime/k8s/deploy/tekton-ci/projects/otel-example-quarkus.json'))
        objects = self.applied_objects()
        production = sorted((k[0], k[2]) for k in objects if k[1] == 'ai-sdlc-production')
        self.assertEqual(production, [('Deployment', 'otel-example-quarkus'), ('NetworkPolicy', 'default-deny'),
                                      ('NetworkPolicy', 'otel-example-quarkus'), ('Service', 'otel-example-quarkus')])
        deployment = objects[('Deployment', 'ai-sdlc-production', 'otel-example-quarkus')]
        self.assertEqual(deployment['metadata']['labels']['system'], 'otel-example-quarkus')
        pod = deployment['spec']['template']['spec']
        self.assertNotIn('initContainers', pod)
        (container,) = pod['containers']
        self.assertEqual(container['image'], 'registry.ai-sdlc-delivery.svc.cluster.local:5000/otel-example-quarkus@sha256:%064x' % 1)
        self.assertEqual([e['name'] for e in container['env']], ['KUBERNETES_NAMESPACE', 'QUARKUS_OTEL_SDK_DISABLED'])
        self.assertEqual(container['livenessProbe']['httpGet']['path'], '/api/users')
        policy = objects[('NetworkPolicy', 'ai-sdlc-production', 'otel-example-quarkus')]['spec']
        self.assertEqual(policy['ingress'], [{'ports': [{'protocol': 'TCP', 'port': 8080}]}])
        self.assertEqual([rule['ports'][0]['port'] for rule in policy['egress']], [53], 'cluster DNS only')
        # No database Secret is read or written, and only the application is waited for.
        self.assertEqual(sorted(self.scenario['secrets']), ['ai-sdlc-ci/ai-sdlc-registry-push', 'ai-sdlc-delivery/registry-htpasswd'])
        kubectl = [c['argv'] for c in self.calls if c['tool'] == 'kubectl']
        self.assertFalse([a for a in kubectl if 'pvc' in a or ('secret' in a and 'get' in a and 'ai-sdlc-production' in a)])
        production_rollouts = [a[a.index('status') + 1] for a in kubectl
                               if 'rollout' in a and 'status' in a and a[a.index('-n') + 1] == 'ai-sdlc-production']
        self.assertEqual(production_rollouts, ['deployment/otel-example-quarkus'])
        self.assertEqual(sorted(set(self.served_paths)), ['/api/users', '/q/health/ready'], 'no page check')

    def test_production_keeps_yaml_ambiguous_names_and_labels_strings(self):
        """A module named "true" and the system label "123" stay strings in
        every rendered object: the template quotes each interpolation."""
        values = self.production(
            ai_sdlc_production_repository='os-santiago/otel-example-quarkus', ai_sdlc_production_system='123',
            ai_sdlc_production_project='runtime/k8s/deploy/tekton-ci/projects/otel-example-quarkus.json')
        port = values['ai_sdlc_production_modules'][0]['node_port']
        values['ai_sdlc_production_modules'] = [
            {'name': 'true', 'path': '.', 'port': 8080, 'node_port': port, 'smoke': '/api/users', 'page': ''}]
        self.assertEqual(self.run_production(values), 0, self.output[-3000:])
        objects = self.applied_objects()
        self.assertEqual(sorted((k[0], k[2]) for k in objects if k[1] == 'ai-sdlc-production'),
                         [('Deployment', 'true'), ('NetworkPolicy', 'default-deny'), ('NetworkPolicy', 'true'),
                          ('Service', 'true')])
        deployment = objects[('Deployment', 'ai-sdlc-production', 'true')]
        for labels in (deployment['metadata']['labels'], deployment['spec']['template']['metadata']['labels'],
                       objects[('Service', 'ai-sdlc-production', 'true')]['metadata']['labels']):
            self.assertEqual((labels['system'], labels['app.kubernetes.io/name']), ('123', 'true'))
        self.assertEqual(deployment['spec']['template']['spec']['containers'][0]['name'], 'true')

    def test_production_refuses_partial_databases_and_unsafe_module_paths(self):
        module = {'name': 'otel-example-quarkus', 'port': 8080, 'node_port': 30080, 'smoke': '/api/users'}
        for bad in (dict(path='..'), dict(path='../x'), dict(path='a/../b'), dict(path='./a'), dict(path='/srv'),
                    dict(path=''), dict(database='x'), dict(datasource='jdbc'), dict(database_user='u'),
                    dict(database_service='otel-db'), dict(database_service='otel-db', database='x', database_user='u',
                                                           datasource='h2'),
                    dict(page='index.html')):
            values = self.production()
            values['ai_sdlc_production_modules'] = [dict(module, **bad)]
            self.assertNotEqual(self.run_production(values), 0, bad)
            self.assertIn('Invalid production module otel-example-quarkus', self.output, bad)
            self.assert_no_production_write()
        # The name is an RFC 1035 label (it names the Service) without
        # consecutive hyphens (the maven-image --image name), and the system
        # label a Kubernetes label value.
        for name in ('otel_example', 'otel.example', '1otel', 'a--b', '-otel', 'otel-', 'a' * 64, 'otel\n'):
            values = self.production()
            values['ai_sdlc_production_modules'] = [dict(module, name=name)]
            self.assertNotEqual(self.run_production(values), 0, name)
            self.assertIn('Invalid production module ' + name, self.output, name)
            self.assert_no_production_write()
        for system in ('_app', 'app.', 'a' * 64, 'app\n'):
            self.assertNotEqual(self.run_production(self.production(ai_sdlc_production_system=system)), 0, system)
            self.assertIn('Invalid production inputs', self.output, system)
            self.assert_no_production_write()

    def run_production(self, values, check=False, verbose=False):
        code = self.run_playbook('production.yml', check=check, verbose=verbose, **values)
        self.scenario = json.loads((self.tmp / 'scenario.json').read_text())
        return code

    def kubectl_stdin(self, verb):
        return [c['stdin'] for c in self.calls if c['tool'] == 'kubectl' and verb in c['argv'] and c['stdin'] is not None]

    def applied_objects(self):
        import yaml
        objects = {}
        for document in self.kubectl_stdin('apply'):
            for item in yaml.safe_load_all(document):
                if item:
                    objects[(item['kind'], item['metadata'].get('namespace', ''), item['metadata']['name'])] = item
        return objects

    def credential(self):
        return json.loads((self.state / 'production/registry-push.json').read_text())

    def assert_waits_for_database(self, objects, module, db, database, user, image_pattern):
        """The application pod holds the application until its database accepts
        connections: one bounded pg_isready loop, from the database's own pinned
        image, under the pod's restricted context, and only the application
        container after it (the delivery controller patches it by name)."""
        pod = objects[('Deployment', 'ai-sdlc-production', module)]['spec']['template']['spec']
        database_pod = objects[('Deployment', 'ai-sdlc-production', db)]['spec']['template']['spec']
        self.assertEqual([c['name'] for c in pod['containers']], [module])
        self.assertEqual([c['name'] for c in pod['initContainers']], ['wait-for-database'])
        wait = pod['initContainers'][0]
        self.assertRegex(wait['image'], image_pattern)
        self.assertEqual(wait['image'], database_pod['containers'][0]['image'])
        self.assertEqual(wait['command'], ['sh', '-c'])
        script = wait['args'][0]
        self.assertIn('until pg_isready -q -t 3 -h %s -p 5432 -d %s -U %s; do' % (db, database, user), script)
        self.assertIn('deadline=$(($(date +%s) + 240))', script)
        self.assertIn('exit 1', script)
        # On timeout, one unquiet attempt says why (no response, rejecting, DNS).
        self.assertIn('pg_isready -t 3 -h %s -p 5432 -d %s -U %s >&2' % (db, database, user), script)
        self.assertEqual(wait['securityContext'], {'allowPrivilegeEscalation': False, 'readOnlyRootFilesystem': True,
                                                   'capabilities': {'drop': ['ALL']}})
        self.assertEqual(wait['resources'], {'requests': {'cpu': '10m', 'memory': '16Mi'},
                                             'limits': {'cpu': '100m', 'memory': '64Mi'}})
        self.assertTrue(pod['securityContext']['runAsNonRoot'])
        self.assertEqual(pod['securityContext']['seccompProfile'], {'type': 'RuntimeDefault'})
        # #1256: liveness goes through the module's API, so an application left
        # without its schema (its database recreated alone) is restarted.
        live = pod['containers'][0]['livenessProbe']
        self.assertEqual(live['httpGet']['path'], {'rest-villains': '/api/villains/random',
                                                   'rest-heroes': '/api/heroes/random'}[module])
        self.assertEqual((live['periodSeconds'], live['failureThreshold']), (10, 6))
        # No credential, Secret, volume, port or probe in the wait.
        for field in ('env', 'envFrom', 'volumeMounts', 'ports', 'livenessProbe', 'readinessProbe', 'startupProbe'):
            self.assertNotIn(field, wait)

    def assert_no_production_write(self):
        self.assertEqual(self.kubectl_stdin('apply') + self.kubectl_stdin('create'), [])
        self.assertEqual([c for c in self.called('podman', 'exec') if 'sh' in c['argv']], [])
        self.assertEqual(self.scenario.get('imageBuilds', []), [])

    def assert_legacy_refusal_before_bootstrap(self, values):
        self.scenario['databaseVolumes'] = {
            'villains-db': {'name': 'data', 'persistentVolumeClaim': {'claimName': 'villains-db-data'}},
            'heroes-db': {'name': 'data', 'emptyDir': {}},
        }
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('heroes-db uses emptyDir', self.output)
        self.assert_read_only_preflight(values)

    def assert_orphan_refusal_before_bootstrap(self, values):
        self.scenario['pvcs'] = {'ai-sdlc-production/heroes-db-data': {'status': {'phase': 'Bound'}}}
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('Restore rest-heroes-database', self.output)
        self.assertIn('heroes-db-data', self.output)
        self.assert_read_only_preflight(values, check_claims=True)

    def test_production_kind_refuses_second_module_orphan_before_bootstrap(self):
        self.assert_orphan_refusal_before_bootstrap(self.production())

    def test_production_openshift_refuses_second_module_orphan_before_bootstrap(self):
        self.assert_orphan_refusal_before_bootstrap(self.openshift())

    def assert_read_only_preflight(self, values, check_claims=False):
        # Ignore only Ansible module cleanup and kubectl-read-retry.sh's EXIT trap.
        def cleanup(tool, argv):
            return tool == 'rm' and (
                (len(argv) == 3 and argv[:2] == ['-f', '-r']
                 and re.fullmatch(r'/.*/ansible-tmp-[0-9]+\.[0-9]+-[0-9]+-[0-9]+/', argv[2]))
                or (len(argv) == 2 and argv[0] == '-rf'
                    and re.fullmatch(r'/dev/shm/tmp\.[a-zA-Z0-9]{10}', argv[1])))

        openshift = values.get('ai_sdlc_production_platform') == 'openshift'
        context = 'admin' if openshift else 'kind-' + CLUSTER
        get = ['--kubeconfig', str(self.state / 'kubeconfig'), '--context', context, '--request-timeout=30s', 'get']
        expected = [] if openshift else [('kind', ['get', 'clusters'])]
        expected.append(('kubectl', get + ['namespace', 'kube-system', '-o', 'jsonpath={.metadata.uid}']))
        for database in ('villains-db', 'heroes-db'):
            expected.append(('kubectl', get + [
                'deployment', database, '-n', 'ai-sdlc-production', '--ignore-not-found',
                '-o', 'jsonpath={.spec.template.spec.volumes[?(@.name=="data")]}']))
        if check_claims:
            for module in ('villains', 'heroes'):
                expected.append(('kubectl', get + [
                    'secret', f'rest-{module}-database', '-n', 'ai-sdlc-production', '--ignore-not-found',
                    '--no-headers', '-L', 'ai-sdlc.io/credential-revision']))
                expected.append(('kubectl', get + [
                    'pvc', f'{module}-db-data', '-n', 'ai-sdlc-production', '--ignore-not-found', '-o', 'name']))
        calls = [(c['tool'], c['argv']) for c in self.calls]
        self.assertEqual([call for call in calls if not cleanup(*call)], expected)
        for key in ('builds', 'copies', 'imageBuilds'):
            self.assertFalse(self.scenario.get(key), key)
        self.assertFalse((self.state / 'production/project-manifest.openshift.json').exists())
        self.assertFalse((self.state / 'production').exists())

    def test_production_openshift_refuses_legacy_database_before_bootstrap(self):
        self.assert_legacy_refusal_before_bootstrap(self.openshift())

    def test_production_requires_explicit_reset_before_replacing_legacy_database(self):
        values = self.production()
        self.assert_legacy_refusal_before_bootstrap(values)
        values['ai_sdlc_production_db_legacy_reset'] = True
        self.assertEqual(self.run_production(values), 0)
        self.assertEqual(len(self.scenario['imageBuilds']), 2)

    def test_production_refuses_missing_database_secret_with_retained_claim(self):
        values = self.production()
        self.scenario['pvcs'] = {'ai-sdlc-production/villains-db-data': {'status': {'phase': 'Bound'}}}
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('Restore rest-villains-database', self.output)
        self.assertIn('villains-db-data', self.output)
        self.assertNotIn('ai-sdlc-production/rest-villains-database', self.scenario.get('secrets', {}))
        self.assertFalse(self.scenario.get('imageBuilds'))

    def test_production_accepts_existing_database_claim(self):
        self.scenario['pvcs'] = {'ai-sdlc-production/heroes-db-data': {'status': {'phase': 'Bound'}}}
        self.scenario['secrets'] = {'ai-sdlc-production/rest-heroes-database': True}
        values = self.production()
        self.scenario['databaseVolumes'] = {
            'heroes-db': {'name': 'data', 'persistentVolumeClaim': {'claimName': 'heroes-db-data'}}}
        self.assertEqual(self.run_production(values), 0)
        # The other module has neither a claim nor a Secret on first install.
        self.assertIn('ai-sdlc-production/rest-villains-database', self.scenario['secrets'])
        self.assertEqual(len(self.scenario['imageBuilds']), 2)

    def test_production_bootstraps_once_without_printing_the_credential(self):
        values = self.production()
        # -vvv shows module arguments, so a task that carried the credential without no_log would show it.
        self.assertEqual(self.run_production(values, verbose=3), 0, self.output[-3000:])
        credential = self.credential()
        self.assertEqual(stat.S_IMODE((self.state / 'production/registry-push.json').stat().st_mode), 0o600)
        self.assertEqual(stat.S_IMODE((self.state / 'production').stat().st_mode), 0o700)
        self.assertRegex(credential['password'], r'^[A-Za-z0-9]{40}$')
        auth = __import__('base64').b64encode(('ai-sdlc-ci:' + credential['password']).encode()).decode()
        for secret in (credential['password'], auth):
            self.assertNotIn(secret, self.output)
        # The password reaches only htpasswd, the CI push Secret and podman login, by standard input.
        holders = [c for c in self.calls if c['stdin'] and (credential['password'] in c['stdin'] or auth in c['stdin'])]
        self.assertEqual(sorted((c['tool'], c['argv'][0] if c['tool'] == 'podman' else '') for c in holders),
                         [('kubectl', ''), ('podman', 'login')])
        self.assertTrue(all(credential['password'] not in ' '.join(c['argv']) for c in self.calls))
        self.assertEqual(sorted(self.scenario['secrets']), ['ai-sdlc-ci/ai-sdlc-registry-push', 'ai-sdlc-delivery/registry-htpasswd',
                                                           'ai-sdlc-production/rest-heroes-database',
                                                           'ai-sdlc-production/rest-villains-database'])
        push = next(json.loads(d) for d in self.kubectl_stdin('apply') if '"ai-sdlc-registry-push"' in d)
        self.assertEqual(push['type'], 'kubernetes.io/dockerconfigjson')
        self.assertEqual(list(json.loads(push['stringData']['.dockerconfigjson'])['auths']), ['10.96.200.50:5000'])
        # The node maps the Service name to the fixed cluster IP.
        hosts = self.scenario['nodeFiles']['/etc/containerd/certs.d/registry.ai-sdlc-delivery.svc.cluster.local:5000/hosts.toml']
        self.assertIn('server = "http://10.96.200.50:5000"', hosts)
        self.assertIn('[host."http://10.96.200.50:5000"]', hosts)
        manifests = '\n'.join(self.kubectl_stdin('apply'))
        self.assertIn('clusterIP: 10.96.200.50', manifests)
        self.assertIn('cidr: 127.0.0.1/32', manifests, 'the registry admits the production node')
        self.assertIn('ai-sdlc.io/credential-revision: "%s"' % credential['revision'], manifests)
        # One maven-image run per module, from the pinned base, at the revision.
        base = 'registry.ai-sdlc-delivery.svc.cluster.local:5000/superheroes-jvm-base@' + self.BASE_DIGEST
        builds = self.scenario['imageBuilds']
        self.assertEqual([b[b.index('--module') + 1] for b in builds], ['rest-villains', 'rest-heroes'])
        for build in builds:
            value = lambda flag: build[build.index(flag) + 1]
            self.assertEqual((value('--base-image'), value('--registry-address'), value('--revision'), value('--cluster')),
                             (base, '10.96.200.50:5000', self.PRODUCTION_REVISION, CLUSTER))
        for module, digest in (('rest-villains', '%064x' % 1), ('rest-heroes', '%064x' % 2)):
            self.assertIn('image: registry.ai-sdlc-delivery.svc.cluster.local:5000/%s@sha256:%s' % (module, digest), manifests)
        self.assertIn('QUARKUS_DATASOURCE_REACTIVE_URL', manifests)
        self.assertIn('value: postgresql://heroes-db:5432/heroes_database', manifests)
        self.assertIn('value: jdbc:postgresql://villains-db:5432/villains_database', manifests)
        self.assertEqual(manifests.count('name: QUARKUS_OTEL_SDK_DISABLED'), 2)
        self.assertEqual(manifests.count('kubernetes.io/hostname: ' + CLUSTER + '-control-plane'), 5)
        self.assertNotIn('get-data', manifests)
        self.assertEqual(len(self.scenario['builds']), 1, 'the base is built once')
        # The rendered policies, exactly: who may reach the registry and each database.
        objects = self.applied_objects()
        alpine = r'^docker\.io/library/postgres:18-alpine@sha256:[0-9a-f]{64}$'
        for module, db, database, user in (('rest-villains', 'villains-db', 'villains_database', 'superbad'),
                                           ('rest-heroes', 'heroes-db', 'heroes_database', 'superman')):
            self.assert_waits_for_database(objects, module, db, database, user, alpine)
            # kind keeps the application's fixed UID at the pod level only; the wait inherits it.
            pod = objects[('Deployment', 'ai-sdlc-production', module)]['spec']['template']['spec']
            self.assertEqual(pod['securityContext']['runAsUser'], 185)
        self.assertEqual(manifests.count('initContainers:'), 2, 'only the applications wait')
        policies = {(k[1], k[2]): v['spec'] for k, v in objects.items() if k[0] == 'NetworkPolicy'}
        deny = {'podSelector': {}, 'policyTypes': ['Ingress', 'Egress']}
        self.assertEqual(policies[('ai-sdlc-delivery', 'default-deny')], deny)
        self.assertEqual(policies[('ai-sdlc-production', 'default-deny')], deny)
        self.assertEqual(policies[('ai-sdlc-delivery', 'registry')], {
            'podSelector': {'matchLabels': {'app.kubernetes.io/component': 'delivery-registry'}},
            'policyTypes': ['Ingress', 'Egress'],
            'ingress': [{'from': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-ci'}},
                                   'podSelector': {'matchLabels': {'ai-sdlc.io/ci-egress': 'registry'}}},
                                  # The delivery controller reads (anonymously) to verify a release.
                                  {'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-runtime'}},
                                   'podSelector': {'matchLabels': {'app.kubernetes.io/component': 'delivery-controller'}}},
                                  {'ipBlock': {'cidr': '127.0.0.1/32'}}],
                         'ports': [{'protocol': 'TCP', 'port': 5000}]}]})
        dns = {'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'kube-system'}},
                       'podSelector': {'matchLabels': {'k8s-app': 'kube-dns'}}}],
               'ports': [{'protocol': 'UDP', 'port': 53}, {'protocol': 'TCP', 'port': 53}]}
        for module, port, db in (('rest-villains', 8084, 'villains-db'), ('rest-heroes', 8083, 'heroes-db')):
            self.assertEqual(policies[('ai-sdlc-production', module)], {
                'podSelector': {'matchLabels': {'app.kubernetes.io/name': module}},
                'policyTypes': ['Ingress', 'Egress'],
                'ingress': [{'ports': [{'protocol': 'TCP', 'port': port}]}],
                'egress': [{'to': [{'podSelector': {'matchLabels': {'app.kubernetes.io/name': db}}}],
                            'ports': [{'protocol': 'TCP', 'port': 5432}]}, dns]})
            self.assertEqual(policies[('ai-sdlc-production', db)], {
                'podSelector': {'matchLabels': {'app.kubernetes.io/name': db}},
                'policyTypes': ['Ingress', 'Egress'],
                'ingress': [{'from': [{'podSelector': {'matchLabels': {'app.kubernetes.io/name': module}}}],
                             'ports': [{'protocol': 'TCP', 'port': 5432}]}]})
            labels = objects[('Deployment', 'ai-sdlc-production', db)]['spec']['template']['metadata']['labels']
            self.assertEqual(labels['app.kubernetes.io/name'], db, 'the policy selects the database pods')
        self.assertEqual(len(policies), 7, sorted(policies))
        # kind keeps the fixed identities and the production node (the OpenShift mode drops them).
        for module, db in (('rest-villains', 'villains-db'), ('rest-heroes', 'heroes-db')):
            database = objects[('Deployment', 'ai-sdlc-production', db)]['spec']['template']['spec']
            # #1258: the database's data lives on a claim, so the schema and
            # data survive a recreated pod; kind binds the local-path class.
            claim = objects[('PersistentVolumeClaim', 'ai-sdlc-production', db + '-data')]
            self.assertEqual(claim['spec'], {'accessModes': ['ReadWriteOnce'], 'storageClassName': 'standard',
                                             'resources': {'requests': {'storage': '1Gi'}}})
            volumes = {v['name']: v for v in database['volumes']}
            self.assertEqual(volumes['data'], {'name': 'data', 'persistentVolumeClaim': {'claimName': db + '-data'}})
            self.assertEqual(volumes['run']['emptyDir'], {'sizeLimit': '16Mi'})
            self.assertEqual(volumes['tmp']['emptyDir'], {'sizeLimit': '64Mi'})
            self.assertEqual(database['securityContext'], {'runAsNonRoot': True, 'runAsUser': 70, 'runAsGroup': 70, 'fsGroup': 70,
                                                           'seccompProfile': {'type': 'RuntimeDefault'}})
            self.assertRegex(database['containers'][0]['image'], r'^docker\.io/library/postgres:18-alpine@sha256:')
            application = objects[('Deployment', 'ai-sdlc-production', module)]['spec']['template']['spec']
            self.assertEqual(application['securityContext'], {'runAsNonRoot': True, 'runAsUser': 185,
                                                              'seccompProfile': {'type': 'RuntimeDefault'}})
            for pod in (database, application):
                self.assertEqual(pod['nodeSelector'], {'kubernetes.io/hostname': CLUSTER + '-control-plane'})
        for name in ('ai-sdlc-ci/ai-sdlc-registry-push', 'ai-sdlc-delivery/registry-htpasswd'):
            self.assertEqual(self.scenario['secretLabels'][name], credential['revision'], name)
        self.assertEqual(json.loads((self.state / 'production/base-image.json').read_text())['digest'], self.BASE_DIGEST)

        # A rerun changes nothing: the credential, the base the registry still
        # serves, the images the Deployments run and the node mapping stay.
        self.served_digest = self.BASE_DIGEST
        self.scenario.update({'registryIP': '10.96.200.50', 'diffRc': 0, 'imageBuilds': [], 'builds': [],
                              'deployments': {m: 'registry.ai-sdlc-delivery.svc.cluster.local:5000/%s@sha256:%s' % (m, 'f' * 64)
                                              for m in ('rest-villains', 'rest-heroes')}})
        self.assertEqual(self.run_production(values), 0, self.output[-3000:])
        self.assertEqual(self.credential(), credential)
        self.assert_no_production_write()
        self.assertEqual(self.scenario['builds'], [])
        self.assertEqual(self.kubectl_stdin('diff')[-1].count('@sha256:' + 'f' * 64), 1, 'the running image is kept')
        self.assertRegex(self.output, r'changed=0 ')

    def test_production_rotates_the_credential_when_its_file_is_removed(self):
        values = self.production()
        self.assertEqual(self.run_production(values), 0, self.output[-3000:])
        first = self.credential()
        (self.state / 'production/registry-push.json').unlink()
        self.scenario.update({'registryIP': '10.96.200.50', 'deployments': {
            m: 'registry.ai-sdlc-delivery.svc.cluster.local:5000/%s@sha256:%s' % (m, 'f' * 64) for m in ('rest-villains', 'rest-heroes')}})
        self.assertEqual(self.run_production(values), 0, self.output[-3000:])
        second = self.credential()
        self.assertNotEqual(first['password'], second['password'])
        applied = self.kubectl_stdin('apply')
        self.assertEqual(sum('"registry-htpasswd"' in d for d in applied), 1)
        self.assertEqual(sum('"ai-sdlc-registry-push"' in d for d in applied), 1)
        self.assertIn('ai-sdlc.io/credential-revision: "%s"' % second['revision'], '\n'.join(applied))
        self.assertEqual(self.kubectl_stdin('create'), [], 'database Secrets are kept')

    def test_production_rewrites_whichever_credential_secret_lags(self):
        # A run stopped between the two Secret writes, or Secrets from before
        # the revision label: each Secret is rewritten until both carry the
        # credential's revision, so pushes never stay refused.
        values = self.production()
        self.assertEqual(self.run_production(values), 0, self.output[-3000:])
        revision = self.credential()['revision']
        deployed = {m: 'registry.ai-sdlc-delivery.svc.cluster.local:5000/%s@sha256:%s' % (m, 'f' * 64)
                    for m in ('rest-villains', 'rest-heroes')}
        for lagging in (['ai-sdlc-ci/ai-sdlc-registry-push'], ['ai-sdlc-delivery/registry-htpasswd'],
                        ['ai-sdlc-ci/ai-sdlc-registry-push', 'ai-sdlc-delivery/registry-htpasswd']):
            self.scenario.update({'registryIP': '10.96.200.50', 'deployments': deployed})
            for name in lagging:
                self.scenario['secretLabels'][name] = '0123456789abcdef' if len(lagging) == 1 else ''
            self.assertEqual(self.run_production(values), 0, self.output[-3000:])
            rewritten = sorted(json.loads(d)['metadata']['namespace'] + '/' + json.loads(d)['metadata']['name']
                               for d in self.kubectl_stdin('apply') if '"kind": "Secret"' in d)
            self.assertEqual(rewritten, sorted(lagging))
            self.assertEqual(self.credential()['revision'], revision)
            for name in lagging:
                self.assertEqual(self.scenario['secretLabels'][name], revision)

    def route_attempt(self, values):
        """A route-exposure run: no router answers in the test, so it stops at
        the first module's smoke check, after that module was applied."""
        self.assertNotEqual(self.run_production(values), 0)
        objects = self.applied_objects()
        return {k: v for k, v in objects.items() if k[1] == 'ai-sdlc-production'}

    def test_production_route_exposure_renders_a_tls_route_and_no_node_port(self):
        values = self.production(ai_sdlc_production_exposure='route', ai_sdlc_production_apps_domain='apps.example.test')
        for module in values['ai_sdlc_production_modules']:
            del module['node_port']
        # The router admits the configured host as spec.host.
        self.scenario['routeHosts'] = {'rest-villains': 'rest-villains-ai-sdlc-production.apps.example.test'}
        objects = self.route_attempt(values)
        service = objects[('Service', 'ai-sdlc-production', 'rest-villains')]['spec']
        self.assertEqual(service['type'], 'ClusterIP')
        self.assertEqual(service['ports'], [{'name': 'http', 'port': 8084, 'targetPort': 'http'}])
        self.assertNotIn('nodePort', '\n'.join(self.kubectl_stdin('apply')))
        self.assertNotIn('NodePort', '\n'.join(self.kubectl_stdin('apply')))
        route = objects[('Route', 'ai-sdlc-production', 'rest-villains')]
        self.assertEqual(route['apiVersion'], 'route.openshift.io/v1')
        self.assertEqual(route['spec'], {'host': 'rest-villains-ai-sdlc-production.apps.example.test',
                                         'to': {'kind': 'Service', 'name': 'rest-villains', 'weight': 100},
                                         'port': {'targetPort': 'http'},
                                         'tls': {'termination': 'edge', 'insecureEdgeTerminationPolicy': 'Redirect'},
                                         'wildcardPolicy': 'None'})
        policy = objects[('NetworkPolicy', 'ai-sdlc-production', 'rest-villains')]['spec']
        self.assertEqual(policy['ingress'], [{'from': [
            {'namespaceSelector': {'matchLabels': {'network.openshift.io/policy-group': 'ingress'}}},
            {'namespaceSelector': {'matchLabels': {'policy-group.network.openshift.io/ingress': ''}}},
            {'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'ai-sdlc-runtime'}},
             'podSelector': {'matchLabels': {'app.kubernetes.io/component': 'delivery-controller'}}}],
            'ports': [{'protocol': 'TCP', 'port': 8084}]}])
        self.assertEqual(policy['egress'][1], {
            'to': [{'namespaceSelector': {'matchLabels': {'kubernetes.io/metadata.name': 'openshift-dns'}},
                    'podSelector': {'matchLabels': {'dns.operator.openshift.io/daemonset-dns': 'default'}}}],
            'ports': [{'protocol': 'UDP', 'port': 5353}, {'protocol': 'TCP', 'port': 5353}]})
        # The smoke check goes to the Route host over HTTPS, never the node address.
        self.assertIn('https://rest-villains-ai-sdlc-production.apps.example.test/q/health/ready', self.output)
        self.assertNotIn('http://127.0.0.1:', self.output)

    def test_production_route_exposure_reads_back_an_assigned_host(self):
        values = self.production(ai_sdlc_production_exposure='route')
        self.scenario['routeHosts'] = {'rest-villains': 'rest-villains-ai-sdlc-production.apps.assigned.test'}
        objects = self.route_attempt(values)
        self.assertNotIn('host', objects[('Route', 'ai-sdlc-production', 'rest-villains')]['spec'])
        self.assertIn('https://rest-villains-ai-sdlc-production.apps.assigned.test/q/health/ready', self.output)

    def test_production_refuses_bad_route_inputs_before_any_change(self):
        for change in (dict(ai_sdlc_production_exposure='ingress'),
                       dict(ai_sdlc_production_exposure='route', ai_sdlc_production_apps_domain='Apps.Example'),
                       dict(ai_sdlc_production_exposure='route', ai_sdlc_production_route_ca_file='ca.pem')):
            with self.subTest(change=change):
                self.assertNotEqual(self.run_production(self.production(**change)), 0)
                self.assertIn('Invalid production inputs', self.output)
                self.assert_no_production_write()
        # A Route host over 253 characters (name-namespace label of 63 plus a
        # 200-character apps domain) is refused before any change.
        domain = '.'.join(['a' * 63, 'b' * 63, 'c' * 63, 'd' * 8])
        values = self.production(ai_sdlc_production_exposure='route', ai_sdlc_production_apps_domain=domain)
        values['ai_sdlc_production_modules'][0]['name'] = 'v' * 44
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('over 253 characters', self.output)
        self.assert_no_production_write()
        # nodeport (the default) still requires every module's NodePort.
        values = self.production()
        del values['ai_sdlc_production_modules'][0]['node_port']
        self.assertNotEqual(self.run_production(values), 0)
        self.assert_no_production_write()

    # -- production on OpenShift ------------------------------------------

    OPENSHIFT_REGISTRY = 'image-registry.openshift-image-registry.svc:5000/ai-sdlc-production'
    TOKEN = 'stub-pusher-token-must-never-be-printed'

    def openshift(self, **variables):
        """An OpenShift installation record (and no kind marker), the delivery
        pusher, the real manifest tool, and route exposure."""
        (self.state / 'ownership.json').unlink()
        (self.state / 'openshift-ownership.json').write_text(json.dumps(
            {'cluster': CLUSTER, 'platform': 'openshift', 'context': 'admin', 'clusterUID': 'uid-1'}))
        (self.source / 'tools').symlink_to(REPO / 'tools')
        values = self.production(ai_sdlc_production_platform='openshift', ai_sdlc_production_exposure='route',
                                 ai_sdlc_production_apps_domain='apps.example.test', ai_sdlc_production_runtime_class='kata',
                                 ai_sdlc_production_project_manifest=str(REPO / 'examples/quarkus-super-heroes-rest-villains.project.json'))
        values.update(variables)
        if values['ai_sdlc_production_exposure'] == 'route':
            for module in values['ai_sdlc_production_modules']:
                del module['node_port']
        del self.scenario['productionNode']
        self.scenario.update({'serviceAccounts': ['ai-sdlc-delivery-pusher'], 'token': self.TOKEN,
                              'pusherFills': {'ai-sdlc-ci/ai-sdlc-delivery-pusher-token': 0},
                              'routeHosts': {'rest-villains': 'rest-villains-ai-sdlc-production.apps.example.test'}})
        return values

    def assert_no_openshift_write(self):
        self.assert_no_production_write()
        self.assertEqual(self.scenario.get('copies', []), [])
        self.assertEqual(self.called('kubectl', 'create'), [])

    def test_production_openshift_uses_the_selected_database_storage_class(self):
        objects = self.route_attempt(self.openshift(ai_sdlc_production_database_storage_class='gp3-csi'))
        claim = objects[('PersistentVolumeClaim', 'ai-sdlc-production', 'villains-db-data')]
        self.assertEqual(claim['spec']['storageClassName'], 'gp3-csi')

    def test_production_openshift_seeds_the_base_and_renders_no_fixed_identity(self):
        values = self.openshift()
        # The token controller fills the pusher's token Secret one poll late.
        self.scenario['pusherFills']['ai-sdlc-ci/ai-sdlc-delivery-pusher-token'] = 1
        objects = self.route_attempt(values)
        # The preflight asks only for the type and whether the token key is
        # present (never .data.token itself), once more after the first miss.
        checks = [c['argv'] for c in self.calls if c['tool'] == 'kubectl' and 'ai-sdlc-delivery-pusher-token' in c['argv']]
        self.assertEqual(len(checks), 2)
        argv = checks[0][checks[0].index('get'):]
        self.assertEqual(argv[:-1], ['get', 'secret', 'ai-sdlc-delivery-pusher-token', '-n', 'ai-sdlc-ci', '--ignore-not-found', '-o'])
        self.assertTrue(argv[-1].startswith('go-template-file=') and argv[-1].endswith('/roles/production/files/pusher-token.gotmpl'))
        with open(argv[-1].split('=', 1)[1]) as template:
            self.assertEqual(template.read(), '{{.type}} {{with .metadata.annotations}}{{index . "kubernetes.io/service-account.name"}}{{end}}{{with .data}}{{if .token}} token{{end}}{{end}}')
        self.assertNotIn('jsonpath', ' '.join(checks[0]))
        # The token reaches only skopeo login, on standard input; never an argument or the output.
        self.assertNotIn(self.TOKEN, self.output)
        holders = [c for c in self.calls if c['stdin'] and self.TOKEN in c['stdin']]
        self.assertEqual([(c['tool'], c['argv'][0]) for c in holders], [('skopeo', 'login')])
        self.assertTrue(all(self.TOKEN not in ' '.join(c['argv']) for c in self.calls))
        token = self.called('kubectl', '--kubeconfig')
        token = [c for c in token if 'token' in c['argv']]
        self.assertEqual(len(token), 1)
        self.assertEqual(token[0]['argv'][token[0]['argv'].index('token'):],
                         ['token', 'ai-sdlc-delivery-pusher', '-n', 'ai-sdlc-ci', '--duration', '600s'])
        # Every kubectl call uses the recorded context, never kind-<cluster>.
        contexts = {c['argv'][c['argv'].index('--context') + 1] for c in self.calls if c['tool'] == 'kubectl' and '--context' in c['argv']}
        self.assertEqual(contexts, {'admin'})
        # No kind step: no node mapping, zot, push credential or node pull.
        self.assertEqual(self.called('podman', 'exec'), [])
        self.assertEqual(self.called('htpasswd'), [])
        self.assertEqual([c for c in self.calls if c['tool'] == 'kind' and c['argv'][:2] == ['get', 'clusters']], [])
        self.assertFalse((self.state / 'production/registry-push.json').exists())
        self.assertEqual(sorted(self.scenario['secrets']), ['ai-sdlc-production/rest-villains-database'])
        applied = '\n'.join(self.kubectl_stdin('apply'))
        self.assertNotIn('ai-sdlc-delivery', applied.replace('ai-sdlc-delivery-pusher', ''))
        # The base: built once, written in Docker schema 2 to a local dir: copy (the integrated
        # registry may refuse OCI manifests), copied with its digest preserved, then verified.
        self.assertEqual(len(self.scenario['builds']), 1)
        push = self.called('podman', 'push')[0]['argv']
        self.assertIn('--format', push)
        self.assertEqual(push[push.index('--format') + 1], 'v2s2')
        self.assertRegex(push[-1], r'^dir:/.+/image$')
        copies = self.scenario['copies']
        self.assertEqual(len(copies), 1)
        tag = push[-2].rsplit(':', 1)[1]
        self.assertIn('--preserve-digests', copies[0])
        self.assertIn('--dest-tls-verify=false', copies[0], 'the loopback port-forward hop')
        self.assertEqual(copies[0][-2], push[-1])
        self.assertEqual(copies[0][-1], 'docker://127.0.0.1:%d/ai-sdlc-production/superheroes-jvm-base:%s'
                         % (self.scenario['registryPort'], tag))
        forward = [c for c in self.calls if c['tool'] == 'kubectl' and 'port-forward' in c['argv']]
        self.assertEqual(forward[0]['argv'][-3:], ['openshift-image-registry', 'service/image-registry', ':5000'])
        base = self.OPENSHIFT_REGISTRY + '/superheroes-jvm-base@' + self.BASE_DIGEST
        record = json.loads((self.state / 'production/base-image.json').read_text())
        self.assertEqual((record['digest'], record['registry'], record['tag']), (self.BASE_DIGEST, self.OPENSHIFT_REGISTRY, tag))
        # The bootstrap image run targets the integrated registry on restricted-v2.
        build = self.scenario['imageBuilds'][0]
        value = lambda flag: build[build.index(flag) + 1]
        self.assertEqual((value('--base-image'), value('--registry-address'), value('--platform'), value('--delivery-registry'),
                          value('--delivery-namespace'), value('--runtime-class')),
                         (base, 'image-registry.openshift-image-registry.svc:5000', 'openshift', 'internal',
                          'ai-sdlc-production', 'kata'))
        # The project manifest names the integrated registry and the seeded base.
        manifest = json.loads((self.state / 'production/project-manifest.openshift.json').read_text())
        self.assertEqual((manifest['delivery']['registry'], manifest['delivery']['baseImage']), (self.OPENSHIFT_REGISTRY, base))
        self.assertNotIn('nodePort', manifest['delivery']['modules'][0])
        # The module: no fixed identity or node, the arbitrary-UID database image, the Route.
        for name in ('rest-villains', 'villains-db'):
            pod = objects[('Deployment', 'ai-sdlc-production', name)]['spec']['template']['spec']
            self.assertEqual(pod['securityContext'], {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}}, name)
            self.assertNotIn('nodeSelector', pod)
            for container in pod['containers'] + pod.get('initContainers', []):
                self.assertEqual(container['securityContext'], {'allowPrivilegeEscalation': False, 'readOnlyRootFilesystem': True,
                                                                'capabilities': {'drop': ['ALL']}})
        self.assert_waits_for_database(objects, 'rest-villains', 'villains-db', 'villains_database', 'superbad',
                                       r'^docker\.io/library/postgres:18-trixie@sha256:[0-9a-f]{64}$')
        for word in ('runAsUser', 'runAsGroup', 'fsGroup', 'nodeSelector', 'NodePort', 'nodePort'):
            self.assertNotIn(word, applied)
        # #1258: the database's claim names no class, so the cluster's
        # default StorageClass binds it.
        claim = objects[('PersistentVolumeClaim', 'ai-sdlc-production', 'villains-db-data')]
        self.assertEqual(claim['spec'], {'accessModes': ['ReadWriteOnce'],
                                         'resources': {'requests': {'storage': '1Gi'}}})
        volumes = {v['name']: v for v in objects[('Deployment', 'ai-sdlc-production', 'villains-db')]['spec']['template']['spec']['volumes']}
        self.assertEqual(volumes['data'], {'name': 'data', 'persistentVolumeClaim': {'claimName': 'villains-db-data'}})
        database = objects[('Deployment', 'ai-sdlc-production', 'villains-db')]['spec']['template']['spec']['containers'][0]
        self.assertRegex(database['image'], r'^docker\.io/library/postgres:18-trixie@sha256:[0-9a-f]{64}$')
        application = objects[('Deployment', 'ai-sdlc-production', 'rest-villains')]['spec']['template']['spec']['containers'][0]
        self.assertEqual(application['image'], self.OPENSHIFT_REGISTRY + '/rest-villains@sha256:%064x' % 1)
        self.assertEqual(objects[('Route', 'ai-sdlc-production', 'rest-villains')]['spec']['host'],
                         'rest-villains-ai-sdlc-production.apps.example.test')
        self.assertIn('https://rest-villains-ai-sdlc-production.apps.example.test/q/health/ready', self.output)

        # A rerun keeps the base the registry still serves and the running image. It reads the
        # variant itself as the source (install.projectManifest after up's next step) and
        # leaves it unchanged.
        variant = self.state / 'production/project-manifest.openshift.json'
        written = variant.read_text()
        values['ai_sdlc_production_project_manifest'] = str(variant)
        self.scenario.update({'imageBuilds': [], 'builds': [], 'copies': [], 'deployments': {
            'rest-villains': self.OPENSHIFT_REGISTRY + '/rest-villains@sha256:' + 'f' * 64}})
        self.route_attempt(values)
        self.assertEqual(variant.read_text(), written)
        self.assertRegex(self.output, r'TASK \[production : Write the project manifest for the integrated registry\] \**\nok:')
        self.assertEqual((self.scenario['builds'], self.scenario['copies'], self.scenario['imageBuilds']), ([], [], []))
        self.assertEqual(len(self.called('skopeo', 'inspect')), 1, 'the served digest is checked')
        self.assertNotIn(self.TOKEN, self.output)
        self.assertIn('@sha256:' + 'f' * 64, self.kubectl_stdin('diff')[-1])

    def test_production_openshift_refuses_a_base_the_registry_does_not_serve(self):
        values = self.openshift()
        self.scenario['copyDigest'] = 'sha256:' + '9' * 64
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('not the copied ' + self.BASE_DIGEST, self.output)
        self.assertNotIn(self.TOKEN, self.output)
        self.assertEqual(self.scenario.get('imageBuilds', []), [])
        self.assertEqual(self.kubectl_stdin('apply') + self.kubectl_stdin('create'), [])

    def test_production_openshift_refuses_before_any_change(self):
        cases = (
            (dict(ai_sdlc_production_exposure='nodeport'), None, 'Invalid production inputs'),
            (dict(ai_sdlc_production_platform='crc'), None, 'Invalid production inputs'),
            (dict(ai_sdlc_production_openshift_postgres_image='docker.io/library/postgres:18'), None, 'Invalid production inputs'),
            (dict(ai_sdlc_production_image_registry_endpoint='https://registry.example'), None, 'Invalid production inputs'),
            (dict(ai_sdlc_production_project_manifest='manifest.json'), None, 'Invalid production inputs'),
            ({}, lambda: (self.state / 'openshift-ownership.json').unlink(), 'is not the OpenShift installation of'),
            ({}, lambda: (self.state / 'openshift-ownership.json').write_text(json.dumps(
                {'cluster': CLUSTER, 'platform': 'openshift', 'context': 'admin', 'clusterUID': 'uid-9'})),
             'is not the cluster its OpenShift installation record names'),
            ({}, lambda: self.scenario.update(serviceAccounts=[]), 'Require the delivery pusher'),
            ({}, lambda: self.scenario.update(pipelines=[]), 'Require the image pipeline'),
            # The pusher's token Secret (#1207): missing, never filled within
            # the bounded wait, or not a service-account token.
            ({}, lambda: self.scenario.update(pusherFills={}),
             'Secret ai-sdlc-ci/ai-sdlc-delivery-pusher-token does not exist after 2s'),
            ({}, lambda: self.scenario.update(pusherFills={'ai-sdlc-ci/ai-sdlc-delivery-pusher-token': 5}),
             'is not a filled kubernetes.io/service-account-token of ai-sdlc-delivery-pusher after 2s'),
            ({}, lambda: self.scenario.update(pusherFillType='Opaque'),
             'is not a filled kubernetes.io/service-account-token'),
            # A filled token of another ServiceAccount under the pusher's name.
            ({}, lambda: self.scenario.update(pusherFillAccount='default'),
             'is not a filled kubernetes.io/service-account-token of ai-sdlc-delivery-pusher'),
            (dict(ai_sdlc_production_pusher_token_wait_seconds=601), None, 'Invalid production inputs'),
        )
        for change, prepare, message in cases:
            with self.subTest(change=change, message=message):
                self.setUp()
                values = self.openshift(**dict({'ai_sdlc_production_pusher_token_wait_seconds': 2}, **change))
                if prepare:
                    prepare()
                self.assertNotEqual(self.run_production(values), 0)
                self.assertIn(message, self.output)
                if 'pusher-token' in message:
                    self.assertIn('Remedy: rerun ./install.sh openshift up', self.output)
                self.assert_no_openshift_write()

    # -- the base image seed before the installer (#1210) ------------------

    SEEDER = 'ai-sdlc-base-seeder'

    def seed(self, **variables):
        """production-seed.yml as ./install.sh openshift up runs it before
        the installer: no installation record, no delivery pusher and no
        image pipeline yet; the administrator kubeconfig and context, the
        cluster UID up read and up's seeder account."""
        values = self.openshift()
        (self.state / 'openshift-ownership.json').unlink()
        self.scenario.update({'serviceAccounts': [self.SEEDER], 'pipelines': [], 'pusherFills': {}})
        admin = self.tmp / 'admin-kubeconfig'
        admin.write_text('placeholder\n')
        values.pop('ai_sdlc_production_project_manifest')
        values.update(ai_sdlc_production_seed_kubeconfig=str(admin), ai_sdlc_production_seed_context='beta-admin',
                      ai_sdlc_production_seed_cluster_uid='uid-1',
                      ai_sdlc_production_base_pusher='ai-sdlc-production/' + self.SEEDER)
        values.update(variables)
        return values

    def run_seed(self, values):
        code = self.run_playbook('production-seed.yml', **values)
        self.scenario = json.loads((self.tmp / 'scenario.json').read_text())
        return code

    def test_production_seed_pushes_as_the_seeder_with_the_administrator_kubeconfig(self):
        values = self.seed()
        self.assertEqual(self.run_seed(values), 0, self.output[-3000:])
        # Every kubectl call: the administrator kubeconfig and context, never the state copy.
        kubectl = [c['argv'] for c in self.calls if c['tool'] == 'kubectl']
        self.assertTrue(kubectl)
        self.assertEqual({a[a.index('--context') + 1] for a in kubectl}, {'beta-admin'})
        self.assertEqual({a[a.index('--kubeconfig') + 1] for a in kubectl}, {values['ai_sdlc_production_seed_kubeconfig']})
        # The token: the seeder's, from the production namespace, only to skopeo login on standard input.
        token = [a for a in kubectl if 'token' in a]
        self.assertEqual(len(token), 1)
        self.assertEqual(token[0][token[0].index('token'):],
                         ['token', self.SEEDER, '-n', 'ai-sdlc-production', '--duration', '600s'])
        self.assertNotIn(self.TOKEN, self.output)
        holders = [c for c in self.calls if c['stdin'] and self.TOKEN in c['stdin']]
        self.assertEqual([(c['tool'], c['argv'][0]) for c in holders], [('skopeo', 'login')])
        self.assertTrue(all(self.TOKEN not in ' '.join(c['argv']) for c in self.calls))
        # The base: built, copied with its digest, recorded with the pinned image up installs.
        self.assertEqual(len(self.scenario['builds']), 1)
        self.assertEqual(len(self.scenario['copies']), 1)
        record = json.loads((self.state / 'production/base-image.json').read_text())
        self.assertEqual(record['image'], self.OPENSHIFT_REGISTRY + '/superheroes-jvm-base@' + self.BASE_DIGEST)
        self.assertEqual(record['digest'], self.BASE_DIGEST)
        # Nothing else of the role: no pusher check, image run, module, Route or manifest.
        self.assertEqual(self.called('kubectl', 'get', 'serviceaccount'), [])
        self.assertEqual(self.scenario.get('imageBuilds', []), [])
        self.assertEqual(self.kubectl_stdin('apply') + self.kubectl_stdin('create'), [])
        self.assertFalse((self.state / 'production/project-manifest.openshift.json').exists())
        self.assertFalse((self.state / 'openshift-ownership.json').exists())

        # A rerun copies nothing while the registry serves the recorded digest.
        self.scenario.update({'builds': [], 'copies': []})
        self.assertEqual(self.run_seed(values), 0, self.output[-3000:])
        self.assertEqual((self.scenario['builds'], self.scenario['copies']), ([], []))
        # Without the record (down removed the state directory), the digest the
        # variant names is tried the same way: still nothing to copy.
        (self.state / 'production/base-image.json').unlink()
        self.assertEqual(self.run_seed(dict(values, ai_sdlc_production_base_known_digest=self.BASE_DIGEST)), 0,
                         self.output[-3000:])
        self.assertEqual((self.scenario['builds'], self.scenario['copies']), ([], []))
        self.assertEqual(json.loads((self.state / 'production/base-image.json').read_text())['digest'], self.BASE_DIGEST)
        # A known digest the registry does not serve under the tag: built and copied.
        (self.state / 'production/base-image.json').unlink()
        self.assertEqual(self.run_seed(dict(values, ai_sdlc_production_base_known_digest='sha256:' + '1' * 64)), 0,
                         self.output[-3000:])
        self.assertEqual(len(self.scenario['copies']), 1)
        # The token is requested after the build, right before the copy.
        order = [(c['tool'], c['argv'][0]) for c in self.calls if c['tool'] in ('podman', 'skopeo')
                 or (c['tool'] == 'kubectl' and 'token' in c['argv'])]
        self.assertLess(order.index(('podman', 'push')), max(i for i, o in enumerate(order) if o[0] == 'kubectl'))
        self.assertLess(max(i for i, o in enumerate(order) if o[0] == 'kubectl'), order.index(('skopeo', 'copy')))

    def test_production_seed_keeps_an_installed_base_by_digest(self):
        values = self.seed()
        self.assertEqual(self.run_seed(values), 0, self.output[-3000:])
        # An installation binds this digest; the tag now serves another
        # (another Containerfile was pushed): kept, nothing built, stale reported.
        self.scenario.update({'builds': [], 'copies': [], 'servedBase': 'sha256:' + '7' * 64})
        keep = dict(values, ai_sdlc_production_base_keep_digest=self.BASE_DIGEST)
        self.assertEqual(self.run_seed(keep), 0, self.output[-3000:])
        self.assertEqual((self.scenario['builds'], self.scenario['copies']), ([], []))
        self.assertIn('WARNING: kept the installed base ' + self.BASE_DIGEST, self.output)
        record = json.loads((self.state / 'production/base-image.json').read_text())
        self.assertEqual((record['digest'], record['kept'], record['stale']), (self.BASE_DIGEST, True, True))
        self.assertEqual((record['tag'], record['from']), ('', ''), 'a stale kept base names no current tag')
        self.assertEqual(record['image'], self.OPENSHIFT_REGISTRY + '/superheroes-jvm-base@' + self.BASE_DIGEST)
        inspected = [c['argv'][-1] for c in self.called('skopeo', 'inspect')]
        self.assertTrue(any(i.endswith('/ai-sdlc-production/superheroes-jvm-base@' + self.BASE_DIGEST) for i in inspected))
        self.assertNotIn(self.TOKEN, self.output)
        # The tag serving the kept digest: current, no warning.
        self.scenario['servedBase'] = self.BASE_DIGEST
        self.assertEqual(self.run_seed(keep), 0, self.output[-3000:])
        self.assertNotIn('WARNING: kept the installed base', self.output)
        current = json.loads((self.state / 'production/base-image.json').read_text())
        self.assertFalse(current['stale'])
        self.assertRegex(current['tag'], r'^[0-9a-f]{16}$')
        # The registry no longer holds it: refused, nothing built.
        self.assertNotEqual(self.run_seed(dict(values, ai_sdlc_production_base_keep_digest='sha256:' + '2' * 64)), 0)
        self.assertIn('the registry no longer serves the installed base', self.output)
        self.assertEqual((self.scenario['builds'], self.scenario['copies']), ([], []))

    def test_production_seed_refuses_before_any_change(self):
        cases = (
            (dict(ai_sdlc_production_seed_cluster_uid='uid-9'), 'does not reach the cluster up checked'),
            (dict(ai_sdlc_production_seed_kubeconfig='kubeconfig'), 'The base image seed runs on OpenShift'),
            (dict(ai_sdlc_production_seed_context=''), 'The base image seed runs on OpenShift'),
            (dict(ai_sdlc_production_base_pusher='ai-sdlc-ci/ai-sdlc-delivery-pusher'), 'The base image seed runs on OpenShift'),
            (dict(ai_sdlc_production_base_pusher='no-namespace'), 'Invalid production inputs'),
            (dict(ai_sdlc_production_base_known_digest='sha256:short'), 'Invalid production inputs'),
            (dict(ai_sdlc_production_base_keep_digest='latest'), 'Invalid production inputs'),
            (dict(ai_sdlc_production_platform='kind', ai_sdlc_production_exposure='nodeport'),
             'The base image seed runs on OpenShift'),
        )
        for change, message in cases:
            with self.subTest(change=change):
                self.setUp()
                values = self.seed(**change)
                if change.get('ai_sdlc_production_platform') == 'kind':
                    for port, module in enumerate(values['ai_sdlc_production_modules']):
                        module['node_port'] = 30090 + port
                self.assertNotEqual(self.run_seed(values), 0)
                if message:
                    self.assertIn(message, self.output)
                self.assertEqual(self.scenario.get('copies', []), [])
                self.assertEqual(self.scenario.get('builds', []), [])
                self.assertEqual(self.called('kubectl', 'create'), [])
                self.assertFalse((self.state / 'production/base-image.json').exists())

    def test_production_seed_refuses_check_mode(self):
        self.assertNotEqual(self.run_playbook('production-seed.yml', check=True, **self.seed()), 0)
        self.assertIn('production-seed.yml has no preview mode', self.output)

    def test_production_refuses_check_mode(self):
        self.assertNotEqual(self.run_production(self.production(), check=True), 0)
        self.assertIn('no preview mode', self.output)
        self.assert_no_production_write()

    def test_production_refuses_unpinned_images_and_bad_addresses_before_any_change(self):
        for change, message in ((dict(ai_sdlc_production_registry_cluster_ip='10.96.300.1'), 'Invalid production inputs'),
                                (dict(ai_sdlc_production_postgres_image='docker.io/library/postgres:18'), 'Invalid production inputs'),
                                (dict(ai_sdlc_production_registry_host='registry.example.com'), 'Invalid production inputs'),
                                (dict(ai_sdlc_production_revision='main'), 'Invalid production inputs')):
            self.assertNotEqual(self.run_production(self.production(**change)), 0)
            self.assertIn(message, self.output)
            self.assert_no_production_write()
        values = self.production()
        values['ai_sdlc_production_modules'][1]['datasource'] = 'mongodb'
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('Invalid production module rest-heroes', self.output)
        values = self.production()
        values['ai_sdlc_production_modules'][0]['node_port'] = 8080
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('Invalid production module rest-villains', self.output)
        self.assert_no_production_write()
        self.assertFalse((self.state / 'production').exists())

    def test_production_refuses_a_cluster_it_does_not_own(self):
        values = self.production()
        self.write_marker(clusterUID='uid-9')
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('is not the cluster its ownership record names', self.output)
        self.assert_no_production_write()

    def test_production_refuses_a_tainted_node_and_a_missing_pipeline(self):
        values = self.production()
        self.scenario['productionNode']['spec']['taints'] = [{'key': 'ai-sdlc.io/sandbox', 'value': 'true', 'effect': 'NoSchedule'}]
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('is tainted', self.output)
        self.assert_no_production_write()
        self.scenario['productionNode']['spec'] = {}
        self.scenario['pipelines'] = []
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('Require the image pipeline', self.output)
        self.assert_no_production_write()

    def test_production_refuses_a_registry_at_another_address_before_writing_secrets(self):
        values = self.production()
        self.scenario['registryIP'] = '10.96.7.7'
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('already has cluster IP 10.96.7.7', self.output)
        self.assertEqual([d for d in self.kubectl_stdin('apply') if '"kind": "Secret"' in d], [])

    def test_production_refuses_a_readable_or_linked_credential_file(self):
        values = self.production()
        directory = self.state / 'production'
        directory.mkdir(mode=0o700)
        credential = directory / 'registry-push.json'
        credential.write_text(json.dumps({'user': 'ai-sdlc-ci', 'password': 'p' * 40, 'revision': 'a' * 16}))
        credential.chmod(0o644)
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('must be a regular file with mode 0600', self.output)
        credential.unlink()
        elsewhere = self.tmp / 'elsewhere.json'
        elsewhere.write_text('{}')
        elsewhere.chmod(0o600)
        credential.symlink_to(elsewhere)
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('must be a regular file with mode 0600', self.output)
        self.assertEqual([d for d in self.kubectl_stdin('apply') if '"kind": "Secret"' in d], [])

    def test_production_refuses_a_failed_build_and_deploys_nothing(self):
        values = self.production()
        self.scenario['buildPasses'] = False
        self.assertNotEqual(self.run_production(values), 0)
        self.assertEqual(len(self.scenario['imageBuilds']), 1)
        self.assertEqual([d for d in self.kubectl_stdin('apply') if 'kind: Deployment' in d and 'rest-villains' in d], [])
        # A tool result that does not pass, or names another module's image,
        # is refused even when the tool exits 0.
        for change in ({'buildExit': 0}, {'buildPasses': True, 'imageModule': 'rest-heroes'}):
            self.scenario.update(dict({'imageBuilds': []}, **change))
            self.assertNotEqual(self.run_production(values), 0)
            self.assertIn('rest-villains was not built and pushed', self.output)
            self.assertEqual([d for d in self.kubectl_stdin('apply') if 'kind: Deployment' in d and 'rest-villains' in d], [])

    def test_production_refuses_a_node_that_cannot_pull_from_the_registry(self):
        values = self.production()
        self.scenario['pullFails'] = True
        self.assertNotEqual(self.run_production(values), 0)
        self.assertIn('Pull the base image on the production node', self.output)
        self.assertEqual(self.scenario.get('imageBuilds', []), [])

class ProductionDeliveryManifestTests(unittest.TestCase):
    def assert_smoke_coverage(self, modules, expected):
        self.assertCountEqual([m['deployment'] for m in modules], expected.keys())
        for module in modules:
            self.assertIn(expected[module['deployment']], module['smoke'], module['name'])

    def test_delivery_smoke_lists_cover_the_production_role(self):
        # Readiness can stay green after the database loses its schema (#1258).
        import yaml
        role = {m['name']: m['smoke'] for m in yaml.safe_load(
            (ROOT / 'roles/production/defaults/main.yml').read_text())['ai_sdlc_production_modules']}
        self.assertEqual(role, PRODUCTION_SMOKE)
        fixture = ROOT / 'tests/fixtures/production-delivery.json'
        modules = json.loads(fixture.read_text())['delivery']['modules']
        self.assert_smoke_coverage(modules, role)
        for incomplete in ([], [m for m in modules if m['deployment'] != 'rest-heroes']):
            with self.subTest(modules=incomplete), self.assertRaises(AssertionError):
                self.assert_smoke_coverage(incomplete, role)

    def test_villains_only_example_smokes_villains(self):
        example = REPO / 'examples/quarkus-super-heroes-rest-villains.project.json'
        self.assert_smoke_coverage(json.loads(example.read_text())['delivery']['modules'],
                                   {'rest-villains': PRODUCTION_SMOKE['rest-villains']})


if __name__ == '__main__':
    unittest.main()
