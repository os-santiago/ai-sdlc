"""The pinned bootstrap get.sh and its release stamping (epic #1113 Q8).

A local bare repository stands in for GitHub: it holds a stub install.sh
that records its arguments, an annotated release tag and a later commit.
"""
import contextlib
import hashlib
import io
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

import install_bootstrap_release


def stamp_main(argv):
    with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
        return install_bootstrap_release.main(argv)

ROOT = Path(__file__).resolve().parents[1]
GET = ROOT / 'get.sh'
IDENTITY = ['-c', 'user.name=fixture', '-c', 'user.email=fixture@example.invalid']


def git(*args, cwd=None):
    return subprocess.run(['git', *IDENTITY, *args], cwd=cwd, check=True, capture_output=True, text=True,
                          stdin=subprocess.DEVNULL).stdout.strip()


class Fixture:
    def __init__(self, base):
        self.base = base
        source = base / 'source'
        git('init', '-q', '-b', 'main', str(source))
        (source / 'install.sh').write_text('#!/usr/bin/env bash\nprintf "%s\\n" "$@" > "$GET_SH_RECORD"\n'
                                           'printf "%s %s\\n" "$PYTHONDONTWRITEBYTECODE" "$PYTHONPYCACHEPREFIX" '
                                           '> "$GET_SH_RECORD.env"\n')
        (source / '.gitignore').write_text('__pycache__/\n*.log\n')
        shutil.copy(GET, source / 'get.sh')
        git('add', '.', cwd=source)
        git('commit', '-qm', 'release', cwd=source)
        git('tag', '-a', 'v1.2.3', '-m', 'release', cwd=source)
        self.release = git('rev-parse', 'HEAD', cwd=source)
        (source / 'later.txt').write_text('later\n')
        git('add', '.', cwd=source)
        git('commit', '-qm', 'later', cwd=source)
        git('tag', 'v9.9.9', cwd=source)
        self.later = git('rev-parse', 'HEAD', cwd=source)
        self.source = source
        self.bare = base / 'remote.git'
        git('clone', '-q', '--bare', str(source), str(self.bare))
        self.record = base / 'record'
        self.data = base / 'data'

    def env(self, **extra):
        env = {key: value for key, value in os.environ.items() if not key.startswith(('AI_SDLC_', 'GIT_'))}
        env.update(AI_SDLC_GET_REPOSITORY_URL='file://' + str(self.bare), XDG_DATA_HOME=str(self.data),
                   GET_SH_RECORD=str(self.record), HOME=str(self.base))
        env.update(extra)
        return env

    def run(self, *args, script=GET, stdin=None, **env):
        if stdin is None:
            return subprocess.run(['bash', str(script), *args], env=self.env(**env), capture_output=True, text=True,
                                  stdin=subprocess.DEVNULL)
        return subprocess.run(['bash', '-s', '--', *args], env=self.env(**env), capture_output=True, text=True,
                              input=stdin)

    def recorded(self):
        return self.record.read_text().splitlines() if self.record.exists() else None

    def sources(self):
        root = self.data / 'ai-sdlc' / 'source'
        return sorted(p.name for p in root.iterdir()) if root.exists() else []


class GetShTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.fx = Fixture(Path(self.tmp.name))

    def tearDown(self):
        self.tmp.cleanup()

    def test_tag_with_matching_commit_is_fetched_verified_and_runs_the_installer(self):
        result = self.fx.run('--ref', 'v1.2.3', '--commit', self.fx.release, 'quickstart', '--yes')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.fx.recorded(), ['quickstart', '--yes'])
        self.assertEqual(self.fx.sources(), [self.fx.release])
        checkout = self.fx.data / 'ai-sdlc' / 'source' / self.fx.release
        self.assertEqual(git('-C', str(checkout), 'rev-parse', 'HEAD'), self.fx.release)
        self.assertFalse((checkout / 'later.txt').exists())
        self.assertIn('verified commit ' + self.fx.release, result.stderr)

    def test_full_commit_ref_is_its_own_pin_and_works_piped_through_bash(self):
        result = self.fx.run('--ref', self.fx.later, 'doctor', stdin=GET.read_text())
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.fx.recorded(), ['doctor'])
        self.assertEqual(self.fx.sources(), [self.fx.later])

    def test_mismatched_commit_is_refused_and_leaves_nothing(self):
        result = self.fx.run('--ref', 'v9.9.9', '--commit', self.fx.release, 'quickstart')
        self.assertEqual(result.returncode, 1)
        self.assertIn('refused (commit-mismatch)', result.stderr)
        self.assertIsNone(self.fx.recorded())
        root = self.fx.data / 'ai-sdlc' / 'source'
        self.assertEqual(list(root.iterdir()) if root.exists() else [], [])

    def test_moving_or_unpinned_references_are_refused_before_any_fetch(self):
        cases = {('--ref', 'main'): 'ref-not-pinned', ('--ref', 'v1.2.3'): 'commit-missing', (): 'ref-missing',
                 ('--ref', self.fx.release[:12]): 'ref-not-pinned',
                 ('--ref', 'v1.2.3', '--commit', 'abc'): 'commit-invalid',
                 ('--ref', self.fx.release, '--commit', self.fx.later): 'commit-mismatch',
                 ('--bogus',): 'usage'}
        for args, reason in cases.items():
            with self.subTest(args=args):
                result = self.fx.run(*args, 'quickstart')
                self.assertEqual(result.returncode, 1)
                self.assertIn('refused (%s)' % reason, result.stderr)
                self.assertIsNone(self.fx.recorded())
                self.assertEqual(self.fx.sources(), [])

    def test_existing_source_is_reused_only_when_exact_and_unmodified(self):
        args = ('--ref', 'v1.2.3', '--commit', self.fx.release)
        self.assertEqual(self.fx.run(*args, '--verify-only').returncode, 0)
        self.assertIsNone(self.fx.recorded())
        again = self.fx.run(*args, 'status')
        self.assertEqual(again.returncode, 0, again.stderr)
        self.assertIn('reusing verified source', again.stderr)
        checkout = self.fx.data / 'ai-sdlc' / 'source' / self.fx.release
        (checkout / 'install.sh').write_text('#!/usr/bin/env bash\necho tampered\n')
        tampered = self.fx.run(*args, 'status')
        self.assertEqual(tampered.returncode, 1)
        self.assertIn('refused (source-dir-modified)', tampered.stderr)
        other = Path(self.tmp.name) / 'other'
        other.mkdir()
        foreign = self.fx.run(*args, '--dir', str(other), 'status')
        self.assertIn('refused (source-dir-foreign)', foreign.stderr)
        wrong = self.fx.run('--ref', self.fx.later, '--dir', str(checkout), 'status')
        self.assertIn('refused (source-dir-mismatch)', wrong.stderr)

    def test_python_never_uses_bytecode_inside_the_checkout(self):
        result = self.fx.run('--ref', self.fx.release, 'quickstart')
        self.assertEqual(result.returncode, 0, result.stderr)
        checkout = self.fx.data / 'ai-sdlc' / 'source' / self.fx.release
        self.assertEqual(Path(str(self.fx.record) + '.env').read_text().split(),
                         ['1', str(checkout / '.git' / 'ai-sdlc-no-pycache')])

    def test_trailing_slashes_and_links_at_the_source_path(self):
        args = ('--ref', self.fx.release)
        checkout = Path(self.tmp.name) / 'src'
        self.assertEqual(self.fx.run(*args, '--dir', str(checkout) + '//', '--verify-only').returncode, 0)
        self.assertTrue((checkout / '.git').is_dir())
        reuse = self.fx.run(*args, '--dir', str(checkout) + '/', 'status')
        self.assertEqual(reuse.returncode, 0, reuse.stderr)
        link = Path(self.tmp.name) / 'link'
        link.symlink_to(checkout)
        for target in (link, Path(str(link) + '/')):
            with self.subTest(target=target):
                refused = self.fx.run(*args, '--dir', str(target), 'status')
                self.assertIn('refused (source-dir-foreign)', refused.stderr)
        dangling = Path(self.tmp.name) / 'dangling'
        dangling.symlink_to(Path(self.tmp.name) / 'nowhere')
        self.fx.record.unlink()
        refused = self.fx.run(*args, '--dir', str(dangling), 'status')
        self.assertEqual(refused.returncode, 1)
        self.assertIn('refused (source-dir-foreign)', refused.stderr)
        self.assertFalse((Path(self.tmp.name) / 'nowhere').exists())
        self.assertIsNone(self.fx.recorded())

    def test_a_parent_other_users_can_write_must_be_sticky(self):
        shared = Path(self.tmp.name) / 'shared'
        shared.mkdir()
        shared.chmod(0o777)
        refused = self.fx.run('--ref', self.fx.release, '--dir', str(shared / 'src'), 'status')
        self.assertIn('refused (source-dir-unsafe)', refused.stderr)
        self.assertEqual(list(shared.iterdir()), [])
        shared.chmod(0o1777)
        allowed = self.fx.run('--ref', self.fx.release, '--dir', str(shared / 'src'), 'status')
        self.assertEqual(allowed.returncode, 0, allowed.stderr)

    def test_a_symlinked_parent_owned_by_the_user_is_followed(self):
        real = Path(self.tmp.name) / 'real-share'
        real.mkdir()
        link = Path(self.tmp.name) / 'share-link'
        link.symlink_to(real)
        result = self.fx.run('--ref', self.fx.release, 'status', XDG_DATA_HOME=str(link))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((real / 'ai-sdlc' / 'source' / self.fx.release / '.git').is_dir())

    def test_an_ancestor_owned_by_another_user_is_refused(self):
        if os.geteuid() != 0:
            self.skipTest('needs root to give a directory to another user')
        other = Path(self.tmp.name) / 'other-owned'
        other.mkdir()
        os.chown(other, 65534, 65534)
        mine = other / 'mine'
        mine.mkdir()
        refused = self.fx.run('--ref', self.fx.release, '--dir', str(mine / 'src'), 'status')
        self.assertIn('refused (source-dir-unsafe)', refused.stderr)
        self.assertIn('owned by another user', refused.stderr)
        self.assertEqual(list(mine.iterdir()), [])
        self.assertIsNone(self.fx.recorded())

    def test_a_planted_bytecode_prefix_in_a_reused_checkout_is_refused(self):
        args = ('--ref', self.fx.release)
        self.assertEqual(self.fx.run(*args, '--verify-only').returncode, 0)
        checkout = self.fx.data / 'ai-sdlc' / 'source' / self.fx.release
        (checkout / '.git' / 'ai-sdlc-no-pycache').mkdir()
        refused = self.fx.run(*args, 'status')
        self.assertIn('refused (source-dir-modified)', refused.stderr)
        self.assertIsNone(self.fx.recorded())

    def test_ignored_files_in_a_reused_checkout_are_refused_except_pycache(self):
        args = ('--ref', self.fx.release)
        self.assertEqual(self.fx.run(*args, '--verify-only').returncode, 0)
        checkout = self.fx.data / 'ai-sdlc' / 'source' / self.fx.release
        (checkout / '__pycache__').mkdir()
        (checkout / '__pycache__' / 'install.cpython-312.pyc').write_bytes(b'x')
        self.assertEqual(self.fx.run(*args, 'status').returncode, 0)
        (checkout / 'planted.log').write_text('x')
        refused = self.fx.run(*args, 'status')
        self.assertIn('refused (source-dir-modified)', refused.stderr)

    def test_only_https_or_file_urls_and_credentials_are_never_printed(self):
        for url in ('ext::sh -c touch% /tmp/x', 'ssh://git@example.invalid/x.git', 'http://example.invalid/x.git'):
            with self.subTest(url=url):
                refused = self.fx.run('--ref', self.fx.release, 'status', AI_SDLC_GET_REPOSITORY_URL=url)
                self.assertIn('refused (url-refused)', refused.stderr)
        secret = self.fx.run('--ref', self.fx.release, 'status',
                             AI_SDLC_GET_REPOSITORY_URL='https://user:hunter2@127.0.0.1:9/x.git')
        self.assertEqual(secret.returncode, 1)
        self.assertNotIn('hunter2', secret.stderr)
        self.assertIn('REDACTED@', secret.stderr)

    def test_environment_variables_select_the_pin(self):
        result = self.fx.run('quickstart', AI_SDLC_REF='v1.2.3', AI_SDLC_COMMIT=self.fx.release)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.fx.recorded(), ['quickstart'])

    def test_a_truncated_download_runs_nothing(self):
        text = GET.read_text()
        cut = text[:text.index('\nmain "$@"')]
        result = self.fx.run('--ref', self.fx.later, 'quickstart', stdin=cut[:len(cut) // 2])
        self.assertIsNone(self.fx.recorded())
        self.assertEqual(self.fx.sources(), [])
        self.assertNotIn('fetched', result.stderr)

    def test_stamped_release_copy_needs_no_arguments_and_still_refuses_a_moved_tag(self):
        out = Path(self.tmp.name) / 'asset'
        status = stamp_main(['--tag', 'v1.2.3', '--commit', self.fx.release, '--output', str(out),
                                                 '--repo', str(self.fx.source)])
        self.assertEqual(status, 0)
        stamped = (out / 'get.sh').read_text()
        self.assertIn("PINNED_REF='v1.2.3'", stamped)
        self.assertEqual((out / 'SHA256SUMS').read_text(),
                         hashlib.sha256(stamped.encode()).hexdigest() + '  get.sh\n')
        result = self.fx.run('quickstart', stdin=stamped)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.fx.recorded(), ['quickstart'])
        # The tag moves on the remote: the stamped commit no longer matches.
        git('-C', str(self.fx.bare), 'tag', '-f', 'v1.2.3', self.fx.later)
        shutil.rmtree(self.fx.data)
        self.fx.record.unlink()
        moved = self.fx.run('quickstart', stdin=stamped)
        self.assertEqual(moved.returncode, 1)
        self.assertIn('refused (commit-mismatch)', moved.stderr)
        self.assertIsNone(self.fx.recorded())

    def test_shellcheck_clean(self):
        shellcheck = shutil.which('shellcheck')
        if not shellcheck:
            self.skipTest('shellcheck is not installed (the CI runner has it)')
        result = subprocess.run([shellcheck, str(GET)], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)


class StampTests(unittest.TestCase):
    def test_stamp_refuses_bad_values_and_an_already_stamped_source(self):
        text = GET.read_text()
        sha = 'a' * 40
        for tag, commit in (('main', sha), ('v1', 'A' * 40), ('v1', sha[:39]), ("v1'x", sha)):
            with self.subTest(tag=tag, commit=commit), self.assertRaises(ValueError):
                install_bootstrap_release.stamp(text, tag, commit)
        stamped = install_bootstrap_release.stamp(text, 'v1.0.0', sha)
        self.assertIn("PINNED_COMMIT='%s'" % sha, stamped)
        with self.assertRaisesRegex(ValueError, 'already stamped'):
            install_bootstrap_release.stamp(stamped, 'v1.0.0', sha)

    def test_the_repository_copy_carries_no_pin(self):
        text = GET.read_text()
        self.assertIn("\nPINNED_REF=''\n", text)
        self.assertIn("\nPINNED_COMMIT=''\n", text)

    def test_tag_must_name_the_commit_and_output_must_be_new(self):
        with tempfile.TemporaryDirectory() as tmp:
            fx = Fixture(Path(tmp))
            out = Path(tmp) / 'asset'
            self.assertEqual(stamp_main(['--tag', 'v1.2.3', '--commit', fx.later, '--output',
                                                             str(out), '--repo', str(fx.source)]), 1)
            self.assertEqual(stamp_main(['--tag', 'v7.0.0', '--commit', fx.later, '--output',
                                                             str(out), '--repo', str(fx.source)]), 1)
            self.assertFalse(out.exists())
            out.mkdir()
            (out / 'x').write_text('x')
            self.assertEqual(stamp_main(['--tag', 'v1.2.3', '--commit', fx.release, '--output',
                                                             str(out), '--repo', str(fx.source)]), 1)


if __name__ == '__main__':
    unittest.main()
