"""An unsupported native host gets the documented platform diagnostic before
any platform-specific import or effect (#1368)."""
import contextlib
import importlib.abc
import importlib.util
import io
import os
from pathlib import Path
import platform
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

TOOLS = Path(__file__).resolve().parent
INSTALL = TOOLS / 'install.py'

# Every module install.py imports at module level. The in-process test evicts
# them first, so without the platform guard exec'ing install.py would import
# them again and hit the simulated missing fcntl.
TOOL_IMPORTS = ('github_client', 'network_probe', 'install_config', 'install_container_run',
                'project_install', 'github_merge_policy', 'konflux_runtime_install', 'openshift_install',
                'build_runtime_install', 'kind_nodes', 'host_resources', 'install_model_bridge',
                'install_model_probe', 'tekton_ci_install', 'delivery_registry', 'storage_options',
                'console_route_options')

# Replays the reported environment (#1368): native Windows CPython (no fcntl)
# running `python tools/install.py quickstart ... --plan-only`.
WINDOWS_DRIVER = """\
import importlib.abc
import platform
import runpy
import sys

platform.system = lambda: 'Windows'
platform.machine = lambda: 'AMD64'


class NoFcntl(importlib.abc.MetaPathFinder):
    def find_spec(self, name, path=None, target=None):
        if name == 'fcntl':
            raise ModuleNotFoundError("No module named 'fcntl'")


sys.meta_path.insert(0, NoFcntl())
sys.path.insert(0, sys.argv[1])
sys.argv = [sys.argv[2], 'quickstart', '--cluster', 'tiamos-eval', '--profile', 'delivery',
            '--repository', 'scanalesespinoza/tiamos', '--plan-only']
runpy.run_path(sys.argv[0], run_name='__main__')
"""


class NoFcntl(importlib.abc.MetaPathFinder):
    """Blocks fcntl, which a native Windows interpreter does not provide."""

    def find_spec(self, name, path=None, target=None):
        if name == 'fcntl':
            raise ModuleNotFoundError("No module named 'fcntl'")


def exec_installer():
    spec = importlib.util.spec_from_file_location('installer_platform_gate', INSTALL)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class PlatformGateTests(unittest.TestCase):
    def test_windows_host_gets_the_diagnostic_before_any_unix_only_import(self):
        blocker = NoFcntl()
        evicted = {name: sys.modules.pop(name) for name in TOOL_IMPORTS if name in sys.modules}
        sys.meta_path.insert(0, blocker)
        stderr = io.StringIO()
        try:
            with patch.object(platform, 'system', return_value='Windows'), \
                    patch.object(platform, 'machine', return_value='AMD64'), \
                    contextlib.redirect_stderr(stderr), \
                    self.assertRaises(SystemExit) as stopped:
                exec_installer()
        finally:
            sys.meta_path.remove(blocker)
            sys.modules.update(evicted)
        self.assertEqual(stopped.exception.code, 1)
        output = stderr.getvalue()
        self.assertIn('platform-unsupported', output)
        self.assertIn('Windows AMD64', output)
        self.assertIn('Linux amd64', output)
        self.assertIn('quickstart.md#prerequisites', output)
        self.assertNotIn('Traceback', output)
        self.assertNotIn('fcntl', output)
        self.assertNotIn('ModuleNotFoundError', output)

    def test_windows_quickstart_plan_only_prints_diagnostic_and_changes_nothing(self):
        with tempfile.TemporaryDirectory() as tmp:
            env = {**os.environ, 'XDG_CONFIG_HOME': tmp, 'XDG_STATE_HOME': tmp, 'XDG_CACHE_HOME': tmp}
            result = subprocess.run(
                [sys.executable, '-c', WINDOWS_DRIVER, str(TOOLS), str(INSTALL)],
                check=False, capture_output=True, text=True, stdin=subprocess.DEVNULL, env=env, timeout=60)
            written = list(Path(tmp).iterdir())
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn('platform-unsupported', result.stderr)
        self.assertIn('Linux amd64', result.stderr)
        self.assertIn('quickstart.md#prerequisites', result.stderr)
        self.assertNotIn('Traceback', result.stderr)
        self.assertNotIn('fcntl', result.stderr)
        self.assertNotIn('ModuleNotFoundError', result.stderr)
        self.assertEqual(written, [])

    def test_linux_host_still_reaches_the_quickstart_preflight(self):
        with tempfile.TemporaryDirectory() as tmp:
            env = {**os.environ, 'XDG_CONFIG_HOME': tmp, 'XDG_STATE_HOME': tmp, 'XDG_CACHE_HOME': tmp}
            result = subprocess.run(
                [sys.executable, str(INSTALL), 'quickstart', '--check'],
                check=False, capture_output=True, text=True, stdin=subprocess.DEVNULL, env=env, timeout=120)
        self.assertNotIn('Traceback', result.stderr)
        self.assertIn('Checking prerequisites', result.stderr)
        self.assertIn('platform-supported', result.stderr)
        # Required values were not passed: a failed check, like any other.
        self.assertEqual(result.returncode, 1)


if __name__ == '__main__':
    unittest.main()
