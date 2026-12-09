import hashlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest
from unittest.mock import patch
import urllib.error
import zipfile

import install_images
import install_images_auto as auto

SHA = 'a' * 40      # requested revision with its own publication
DOCS = '1' * 40     # docs-only main commit without a publication
OTHER = '2' * 40    # a publication built from other container inputs
FEATURE = '3' * 40  # a commit that is not on main
RUN = 4242
COMMITTED = '2026-12-01T10:00:00Z'
EXPECTED = install_images.ARTIFACT_COMPONENTS | {'flow-console'}


def run_record(run_id, revision, status='completed', conclusion='success', branch='main', event='push'):
    return {'id': run_id, 'head_sha': revision, 'head_branch': branch, 'event': event, 'status': status,
            'conclusion': conclusion, 'path': auto.WORKFLOW_PATH,
            'repository': {'full_name': auto.REPOSITORY}, 'head_repository': {'full_name': auto.REPOSITORY}}


def publication(run_id, revision, components):
    """GitHub responses for one complete containers publication."""
    responses = {'actions/runs/' + str(run_id): json.dumps(run_record(run_id, revision)).encode()}
    artifacts = []
    for index, component in enumerate(sorted(components), 1):
        identity = {'component': component, 'digest': 'sha256:' + hashlib.sha256(component.encode()).hexdigest(),
                    'repository': install_images.REGISTRY, 'revision': revision, 'platform': 'linux/amd64'}
        stream = io.BytesIO()
        with zipfile.ZipFile(stream, 'w', compression=zipfile.ZIP_DEFLATED) as archive:
            archive.writestr(component + '.json', json.dumps(identity))
        data = stream.getvalue()
        prefix = 'console-image-' if component == 'flow-console' else 'delivery-image-' if component == 'delivery-controller' else 'image-'
        artifact_id = run_id * 100 + index
        artifacts.append({'id': artifact_id, 'name': prefix + component, 'digest': 'sha256:' + hashlib.sha256(data).hexdigest(),
                          'size_in_bytes': len(data), 'expired': False,
                          'workflow_run': {'id': run_id, 'head_sha': revision}})
        responses['actions/artifacts/' + str(artifact_id) + '/zip'] = data
    responses['actions/runs/' + str(run_id) + '/artifacts?per_page=100'] = json.dumps(
        {'total_count': len(artifacts), 'artifacts': artifacts}).encode()
    return responses


def runs_listing(*runs):
    return json.dumps({'total_count': len(runs), 'workflow_runs': list(runs)}).encode()


def own_runs(revision, *runs):
    return {'actions/workflows/containers.yml/runs?head_sha=' + revision + '&per_page=100': runs_listing(*runs)}


def tree(sha, entries):
    return json.dumps({'sha': sha, 'truncated': False, 'tree': entries}).encode()


def commit_tree(revision, tools_sha):
    """Git objects of a commit whose tools/ tree is tools_sha (other inputs fixed)."""
    root = hashlib.sha1(('root' + revision).encode()).hexdigest()
    runtime, github, workflows = 'b' * 40, 'c' * 40, 'd' * 40
    return {'git/commits/' + revision: json.dumps({'sha': revision, 'tree': {'sha': root},
                                                   'committer': {'date': COMMITTED}}).encode(),
            'git/trees/' + root: tree(root, [
                {'path': '.github', 'mode': '040000', 'type': 'tree', 'sha': github},
                {'path': 'README.md', 'mode': '100644', 'type': 'blob', 'sha': hashlib.sha1(revision.encode()).hexdigest()},
                {'path': 'install.sh', 'mode': '100755', 'type': 'blob', 'sha': 'e' * 40},
                {'path': 'runtime', 'mode': '040000', 'type': 'tree', 'sha': runtime},
                {'path': 'tools', 'mode': '040000', 'type': 'tree', 'sha': tools_sha}]),
            'git/trees/' + runtime: tree(runtime, [{'path': 'k8s', 'mode': '040000', 'type': 'tree', 'sha': 'f' * 40}]),
            'git/trees/' + github: tree(github, [{'path': 'workflows', 'mode': '040000', 'type': 'tree', 'sha': workflows}]),
            'git/trees/' + workflows: tree(workflows, [
                {'path': 'containers.yml', 'mode': '100644', 'type': 'blob', 'sha': '9' * 40}])}


class API:
    def __init__(self, responses):
        self.responses = responses
        self.requested = []

    def get(self, path):
        self.requested.append(path)
        if path not in self.responses:
            raise ValueError('GitHub publication read failed')
        value = self.responses[path]
        if isinstance(value, Exception):
            raise value
        return value


class NoNetwork:
    def get(self, path):
        raise AssertionError('unexpected GitHub read: ' + path)


class Verifier:
    def __init__(self, outcomes=None):
        self.outcomes = outcomes or {}
        self.calls = []

    def verify(self, component, digest, revision):
        self.calls.append((component, digest, revision))
        if component in self.outcomes:
            raise self.outcomes[component](component)


class Base(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        environment = patch.dict(os.environ, {'XDG_STATE_HOME': self.directory.name})
        environment.start()
        self.addCleanup(environment.stop)

    def exact(self, **changes):
        responses = {**own_runs(SHA, run_record(RUN, SHA)), **publication(RUN, SHA, EXPECTED)}
        responses.update(changes)
        return API(responses)


class ResolveImageLockTests(Base):
    def test_checkout_revision_resolves_verifies_and_caches(self):
        api, verifier = self.exact(), Verifier()
        with patch.object(auto, 'checkout_revision', return_value=SHA):
            path = auto.resolve_image_lock(include_console=True, api=api, cosign=verifier)
        self.assertEqual(path, auto.state_root() / (SHA + '-console') / 'images.lock.json')
        self.assertEqual({call[0] for call in verifier.calls}, EXPECTED)
        self.assertTrue(all(call[2] == SHA for call in verifier.calls))
        # Strict: the unsigned-legacy cutover lookup is never made.
        self.assertFalse([path for path in api.requested if path.startswith('git/')])
        lock = json.loads(path.read_text())
        self.assertEqual(lock['image']['tag'], SHA)
        evidence = json.loads((path.parent / 'images.evidence.json').read_text())
        self.assertIs(evidence['signatures']['legacyAccepted'], False)
        self.assertEqual(evidence['run'], RUN)
        console = json.loads((path.parent / 'console-images.json').read_text())
        self.assertEqual(console, {'version': 'ai-sdlc.console-images/v1', 'revision': SHA,
                                   'digest': evidence['images']['flow-console']['digest']})
        resolution = json.loads((path.parent / auto.RESOLUTION).read_text())
        self.assertEqual((resolution['match'], resolution['imageRevision'], resolution['requestedTag']), ('exact', SHA, None))
        self.assertEqual(path.parent.stat().st_mode & 0o077, 0)
        self.assertFalse(path.parent.with_name(path.parent.name + '.partial').exists())
        # Lock and pins are what `./install.sh local` validates.
        import install
        install.image_lock(path)
        install.console_images(path.parent / 'console-images.json', lock)
        # A re-run reads the cached set without any network access.
        with patch.object(auto, 'checkout_revision', return_value=SHA):
            self.assertEqual(auto.resolve_image_lock(include_console=True, api=NoNetwork()), path)

    def test_variants_are_cached_separately(self):
        first = auto.resolve_image_lock(SHA, False, api=self.exact(), cosign=Verifier())
        self.assertEqual(first.parent.name, SHA + '-core')
        self.assertFalse((first.parent / 'console-images.json').exists())
        responses = {**own_runs(SHA, run_record(RUN, SHA)),
                     **publication(RUN, SHA, install_images.ARTIFACT_COMPONENTS | {'flow-console', 'delivery-controller'})}
        both = auto.resolve_image_lock(SHA, True, include_delivery=True, api=API(responses), cosign=Verifier())
        self.assertEqual(both.parent.name, SHA + '-console-delivery')
        self.assertTrue((both.parent / 'delivery-images.json').is_file())

    def test_explicit_output_directory(self):
        output = Path(self.directory.name) / 'images'
        path = auto.resolve_image_lock(SHA, True, output, api=self.exact(), cosign=Verifier())
        self.assertEqual(path, output / 'images.lock.json')
        self.assertEqual(auto.resolve_image_lock(SHA, True, output, api=NoNetwork()), path)
        with self.assertRaises(auto.CachedLockInvalid):
            auto.resolve_image_lock(SHA, False, output, api=NoNetwork())

    def test_annotated_tag_and_latest_release(self):
        tag_object = '7' * 40
        tags = {'git/ref/tags/v0.1.0-alpha.2': json.dumps({'ref': 'refs/tags/v0.1.0-alpha.2',
                                                           'object': {'type': 'tag', 'sha': tag_object}}).encode(),
                'git/tags/' + tag_object: json.dumps({'sha': tag_object, 'object': {'type': 'commit', 'sha': SHA}}).encode(),
                'releases?per_page=30': json.dumps([
                    {'tag_name': 'v0.2.0', 'draft': True},
                    {'tag_name': 'security-log-signatures', 'draft': False},
                    {'tag_name': 'v0.1.0-alpha.2', 'draft': False, 'prerelease': True},
                    {'tag_name': 'v0.1.0-alpha.1', 'draft': False}]).encode()}
        path = auto.resolve_image_lock('latest', True, api=self.exact(**tags), cosign=Verifier())
        resolution = json.loads((path.parent / auto.RESOLUTION).read_text())
        self.assertEqual((resolution['requestedTag'], resolution['requestedRevision']), ('v0.1.0-alpha.2', SHA))
        self.assertEqual(auto.resolve_image_lock('v0.1.0-alpha.2', True, api=API(tags)), path)
        for tag in ('v9.9.9', 'main', 'refs/tags/v1', '../v1'):
            with self.subTest(tag=tag), self.assertRaises(auto.TagNotFound):
                auto.resolve_image_lock(tag, True, api=API(tags))
        with self.assertRaises(auto.TagNotFound):
            auto.resolve_image_lock('latest', api=API({'releases?per_page=30': b'[]'}))

    def test_docs_only_commit_uses_the_publication_with_identical_container_inputs(self):
        tools_a, tools_b = '5' * 40, '6' * 40
        newer = run_record(RUN + 2, OTHER)
        same = run_record(RUN, SHA)
        responses = {**own_runs(DOCS), **publication(RUN, SHA, EXPECTED),
                     'compare/main...' + DOCS + '?per_page=1': json.dumps({'status': 'behind'}).encode(),
                     'actions/workflows/containers.yml/runs?branch=main&event=push&status=success&created=%3C%3D'
                     + COMMITTED + '&per_page=' + str(auto.CANDIDATE_RUNS): runs_listing(newer, same),
                     **commit_tree(DOCS, tools_a), **commit_tree(OTHER, tools_b), **commit_tree(SHA, tools_a)}
        verifier = Verifier()
        path = auto.resolve_image_lock(DOCS, True, api=API(responses), cosign=verifier)
        self.assertEqual(path.parent.name, DOCS + '-console')
        self.assertEqual(json.loads(path.read_text())['image']['tag'], SHA)
        self.assertTrue(all(call[2] == SHA for call in verifier.calls))
        resolution = json.loads((path.parent / auto.RESOLUTION).read_text())
        self.assertEqual((resolution['match'], resolution['run']), ('same-container-inputs', RUN))
        # A different tools/ tree is never accepted.
        responses = dict(responses, **commit_tree(SHA, tools_b))
        with self.assertRaises(auto.NoSignedRun) as refused:
            auto.resolve_image_lock(DOCS, True, Path(self.directory.name) / 'other', api=API(responses), cosign=Verifier())
        self.assertIn('same container inputs', str(refused.exception))

    def test_named_refusals_before_any_artifact_read(self):
        compare = 'compare/main...' + FEATURE + '?per_page=1'
        cases = {
            'pending': (auto.RunPending, {**own_runs(FEATURE, run_record(RUN, FEATURE, status='in_progress', conclusion=None))}),
            'failed': (auto.NoSignedRun, {**own_runs(FEATURE, run_record(RUN, FEATURE, conclusion='failure'))}),
            'diverged': (auto.RevisionNotOnMain, {**own_runs(FEATURE), compare: json.dumps({'status': 'diverged'}).encode()}),
            'unknown': (auto.RevisionNotOnMain, {**own_runs(FEATURE)}),
            'other branch only': (auto.RevisionNotOnMain, {**own_runs(FEATURE, run_record(RUN, FEATURE, branch='feature')),
                                                           compare: json.dumps({'status': 'ahead'}).encode()}),
            'pull request only': (auto.RevisionNotOnMain, {**own_runs(FEATURE, run_record(RUN, FEATURE, event='pull_request'))}),
        }
        for name, (refusal, responses) in cases.items():
            with self.subTest(name), self.assertRaises(refusal) as refused:
                api = API(responses)
                auto.resolve_image_lock(FEATURE, True, api=api, cosign=Verifier())
            self.assertFalse([path for path in api.requested if path.startswith('actions/artifacts/')])
            self.assertTrue(str(refused.exception).startswith(refusal.__name__ + ': '))
            self.assertFalse((auto.state_root() / (FEATURE + '-console')).exists())

    def test_signature_failures_refuse_and_write_nothing_even_before_the_cutover(self):
        # Even for a revision without the signing cutover sentinel, an
        # unsigned image is refused: the automatic path never accepts legacy.
        for outcome in (install_images.ImageUnsigned, install_images.ImageSignatureRejected,
                        install_images.ImageVerificationTimeout):
            with self.subTest(outcome=outcome.__name__), self.assertRaises(auto.VerificationFailed) as refused:
                auto.resolve_image_lock(SHA, True, api=self.exact(), cosign=Verifier({'worker': outcome}))
            self.assertIn(outcome.__name__ + ' (worker)', str(refused.exception))
            self.assertFalse(auto.state_root().exists() and any(auto.state_root().iterdir()))

    def test_tampered_publication_refuses(self):
        api = self.exact(**{'actions/runs/' + str(RUN): json.dumps(run_record(RUN, OTHER)).encode()})
        with self.assertRaises(auto.VerificationFailed):
            auto.resolve_image_lock(SHA, True, api=api, cosign=Verifier())

    def test_cached_set_is_revalidated_and_refresh_replaces_it(self):
        path = auto.resolve_image_lock(SHA, True, api=self.exact(), cosign=Verifier())
        evidence_path = path.parent / 'images.evidence.json'
        original = evidence_path.read_text()
        tampered = json.loads(original)
        tampered['signatures']['images']['worker'] = 'unsigned-legacy'
        for name in ('images.evidence.json', 'evidence.json'):
            (path.parent / name).write_text(json.dumps(tampered))
        with self.assertRaises(auto.CachedLockInvalid) as refused:
            auto.resolve_image_lock(SHA, True, api=NoNetwork())
        self.assertIn('--refresh', str(refused.exception))
        fresh = auto.resolve_image_lock(SHA, True, refresh=True, api=self.exact(), cosign=Verifier())
        self.assertEqual(fresh, path)
        self.assertEqual(json.loads(evidence_path.read_text()), json.loads(original))
        for change in ('lock', 'console', 'mode'):
            with self.subTest(change):
                auto.resolve_image_lock(SHA, True, refresh=True, api=self.exact(), cosign=Verifier())
                if change == 'lock':
                    lock = json.loads(path.read_text())
                    lock['components']['worker']['digest'] = 'sha256:' + '0' * 64
                    path.write_text(json.dumps(lock))
                elif change == 'console':
                    (path.parent / 'console-images.json').write_text(json.dumps({'version': 'x'}))
                else:
                    path.parent.chmod(0o777)
                with self.assertRaises(auto.CachedLockInvalid):
                    auto.resolve_image_lock(SHA, True, api=NoNetwork())
                path.parent.chmod(0o700)

    def test_refresh_never_replaces_a_foreign_directory(self):
        output = Path(self.directory.name) / 'mine'
        output.mkdir()
        (output / 'keep').write_text('x')
        with self.assertRaises(auto.CachedLockInvalid):
            auto.resolve_image_lock(SHA, True, output, refresh=True, api=self.exact(), cosign=Verifier())
        self.assertTrue((output / 'keep').is_file())

    def test_staging_is_unique_per_resolution_and_never_left_behind(self):
        # #1117 L2: no shared <dir>.partial; a foreign one is neither used nor removed.
        output = Path(self.directory.name) / 'set'
        foreign = Path(self.directory.name) / 'set.partial'
        foreign.mkdir()
        (foreign / 'notes.txt').write_text('mine')
        stagings = []
        original = install_images.write_outputs

        def record(staging, *args, **kwargs):
            stagings.append(staging)
            return original(staging, *args, **kwargs)
        with patch.object(install_images, 'write_outputs', side_effect=record):
            auto.resolve_image_lock(SHA, True, output, api=self.exact(), cosign=Verifier())
            auto.resolve_image_lock(SHA, True, output, refresh=True, api=self.exact(), cosign=Verifier())
        self.assertEqual(len(stagings), 2)
        self.assertNotEqual(stagings[0].parent, stagings[1].parent)
        self.assertTrue(all(staging.parent.parent == output.parent for staging in stagings))
        self.assertTrue((foreign / 'notes.txt').is_file())
        self.assertEqual(sorted(path.name for path in output.parent.iterdir()), ['set', 'set.partial'])
        # A failure while writing removes this resolution's staging directory.
        other = Path(self.directory.name) / 'other'
        with patch.object(install_images, 'write_outputs', side_effect=OSError('disk full')), self.assertRaises(OSError):
            auto.resolve_image_lock(SHA, True, other, api=self.exact(), cosign=Verifier())
        self.assertEqual(sorted(path.name for path in other.parent.iterdir()), ['set', 'set.partial'])

    def test_a_concurrent_resolution_that_finished_first_is_validated_and_used(self):
        output = Path(self.directory.name) / 'set'
        winner = Path(self.directory.name) / 'winner'
        auto.resolve_image_lock(SHA, True, winner, api=self.exact(), cosign=Verifier())
        original = install_images.write_outputs

        def race(staging, *args, **kwargs):
            original(staging, *args, **kwargs)
            shutil.copytree(winner, output)   # the other resolution renames first
        with patch.object(install_images, 'write_outputs', side_effect=race):
            path = auto.resolve_image_lock(SHA, True, output, api=self.exact(), cosign=Verifier())
        self.assertEqual(path, output / 'images.lock.json')
        self.assertEqual(sorted(entry.name for entry in output.parent.iterdir()), ['set', 'winner'])
        # A loser whose winner left an invalid set refuses instead of returning it.
        broken = Path(self.directory.name) / 'broken'

        def bad_race(staging, *args, **kwargs):
            original(staging, *args, **kwargs)
            broken.mkdir(mode=0o700)
            (broken / 'images.lock.json').write_text('{')
        with patch.object(install_images, 'write_outputs', side_effect=bad_race), self.assertRaises(auto.CachedLockInvalid):
            auto.resolve_image_lock(SHA, True, broken, api=self.exact(), cosign=Verifier())

    def test_a_fresh_set_is_validated_before_its_path_is_returned(self):
        # #1117 L1: the fresh rename returns validate_set(), not a bare path.
        with patch.object(auto, 'validate_set', side_effect=auto.CachedLockInvalid('tampered')) as validate, \
                self.assertRaises(auto.CachedLockInvalid):
            auto.resolve_image_lock(SHA, True, api=self.exact(), cosign=Verifier())
        validate.assert_called_once_with(auto.state_root() / (SHA + '-console'), SHA, True, False)

    def test_state_root_ancestors_no_other_user_can_change(self):
        # #1117 L1: from XDG_STATE_HOME down to _image-locks.
        base = Path(self.directory.name)
        path = auto.resolve_image_lock(SHA, True, api=self.exact(), cosign=Verifier())
        for directory in (base / 'ai-sdlc', auto.state_root()):
            self.assertEqual(directory.stat().st_mode & 0o077, 0)
        # A group-writable base (private user group, umask 002) is accepted.
        base.chmod(0o770)
        self.assertEqual(auto.resolve_image_lock(SHA, True, api=NoNetwork()), path)
        base.chmod(0o700)
        # The resolver's own directories, when group/other-writable, are tightened with a notice.
        for target in (base / 'ai-sdlc', auto.state_root()):
            for mode in (0o770, 0o757):
                with self.subTest(target=target.name, mode=oct(mode)):
                    target.chmod(mode)
                    with patch('sys.stderr', new_callable=io.StringIO) as stderr:
                        self.assertEqual(auto.resolve_image_lock(SHA, True, api=NoNetwork()), path)
                    self.assertEqual(target.stat().st_mode & 0o777, 0o700)
                    self.assertIn('Tightened ' + str(target), stderr.getvalue())
        # An other-writable base is refused, before any network read (a tag needs the API).
        base.chmod(0o707)
        try:
            for revision in (SHA, 'latest', OTHER):
                with self.subTest(revision=revision), self.assertRaises(auto.CachedLockInvalid) as refused:
                    auto.resolve_image_lock(revision, True, api=NoNetwork())
                self.assertIn(str(base), str(refused.exception))
        finally:
            base.chmod(0o700)
        self.assertFalse((auto.state_root() / (OTHER + '-console')).exists())
        # Directories owned by another user are refused.
        with patch.object(auto.os, 'getuid', return_value=os.getuid() + 4242), self.assertRaises(auto.CachedLockInvalid):
            auto.resolve_image_lock(SHA, True, api=NoNetwork())
        # A symbolic link below the state base is refused; the base itself may be one.
        shutil.move(str(base / 'ai-sdlc'), str(base / 'moved'))
        (base / 'ai-sdlc').symlink_to(base / 'moved')
        with self.assertRaises(auto.CachedLockInvalid):
            auto.resolve_image_lock(SHA, True, api=NoNetwork())
        (base / 'ai-sdlc').unlink()
        shutil.move(str(base / 'moved'), str(base / 'ai-sdlc'))
        link = base / 'link'
        link.symlink_to(base)
        with patch.dict(os.environ, {'XDG_STATE_HOME': str(link)}):
            self.assertEqual(auto.resolve_image_lock(SHA, True, api=NoNetwork()).read_bytes(), path.read_bytes())

    def test_umask_002_and_a_fresh_home_without_local_state(self):
        # Audit of #1121: a normal user's umask 002 and a home without ~/.local.
        home = Path(self.directory.name) / 'home'
        home.mkdir(mode=0o700)
        environment = {key: value for key, value in os.environ.items() if key != 'XDG_STATE_HOME'}
        environment['HOME'] = str(home)
        previous = os.umask(0o002)
        try:
            with patch.dict(os.environ, environment, clear=True):
                path = auto.resolve_image_lock(SHA, True, api=self.exact(), cosign=Verifier())
                self.assertEqual(path, home / '.local/state/ai-sdlc/_image-locks' / (SHA + '-console') / 'images.lock.json')
                for directory in (home / '.local/state', home / '.local/state/ai-sdlc', home / '.local/state/ai-sdlc/_image-locks'):
                    self.assertEqual(directory.stat().st_mode & 0o077, 0, directory)
                # The installer's state directory, created the way install.py
                # did before (mkdir parents=True under umask 002): 0775 parents.
                (home / '.local/state/ai-sdlc').chmod(0o775)
                (home / '.local/state').chmod(0o775)
                with patch('sys.stderr', new_callable=io.StringIO):
                    self.assertEqual(auto.resolve_image_lock(SHA, True, api=NoNetwork()), path)
                self.assertEqual((home / '.local/state/ai-sdlc').stat().st_mode & 0o777, 0o700)
        finally:
            os.umask(previous)

    def test_inaccessible_base_is_refused_and_concurrent_creation_tolerated(self):
        base = Path(self.directory.name)
        dangling = base / 'dangling'
        dangling.symlink_to(base / 'missing')
        with patch.dict(os.environ, {'XDG_STATE_HOME': str(dangling)}), self.assertRaises(auto.CachedLockInvalid):
            auto.resolve_image_lock('latest', True, api=NoNetwork())
        # A directory created by a concurrent resolution between the check and mkdir is accepted.
        original = Path.mkdir

        def racing(path, *args, **kwargs):
            original(path, mode=0o700)
            return original(path, *args, **kwargs)
        with patch.object(Path, 'mkdir', racing):
            self.assertEqual(auto.private_state_root(create=True), auto.state_root())
        self.assertTrue(auto.state_root().is_dir())

    def test_installer_creates_its_state_parent_private(self):
        source = (Path(__file__).resolve().parent / 'install.py').read_text()
        self.assertIn("state.parent.mkdir(parents=True, exist_ok=True, mode=0o700)", source)

    def test_checkout_inputs_are_fingerprinted_locally_not_from_the_api(self):
        # #1117 L3: for the checkout (revision=None) the target fingerprint is local.
        tools_a, tools_b = '5' * 40, '6' * 40
        responses = {**own_runs(DOCS), **publication(RUN, SHA, EXPECTED),
                     'compare/main...' + DOCS + '?per_page=1': json.dumps({'status': 'behind'}).encode(),
                     'actions/workflows/containers.yml/runs?branch=main&event=push&status=success&created=%3C%3D'
                     + COMMITTED + '&per_page=' + str(auto.CANDIDATE_RUNS): runs_listing(run_record(RUN, SHA)),
                     **commit_tree(DOCS, tools_a), **commit_tree(SHA, tools_a)}
        reader = auto.InputReader(API(responses))
        local_b = tuple(('tree', '040000', tools_b) if index == 1 else item
                        for index, item in enumerate(reader.fingerprint(SHA)))
        # The API claims identical inputs, the checkout disagrees: refused.
        with patch.object(auto, 'checkout_revision', return_value=DOCS), \
                patch.object(auto, 'checkout_fingerprint', return_value=local_b) as local, \
                self.assertRaises(auto.NoSignedRun):
            auto.resolve_image_lock(include_console=True, api=API(responses), cosign=Verifier())
        local.assert_called_once_with(DOCS)
        # The checkout's inputs match the publication's: accepted even if the API describes DOCS otherwise.
        responses.update(commit_tree(DOCS, tools_b))
        with patch.object(auto, 'checkout_revision', return_value=DOCS), \
                patch.object(auto, 'checkout_fingerprint', return_value=reader.fingerprint(SHA)):
            path = auto.resolve_image_lock(include_console=True, api=API(responses), cosign=Verifier())
        self.assertEqual(json.loads((path.parent / auto.RESOLUTION).read_text())['match'], 'same-container-inputs')
        # An explicit revision still uses the API (no local checkout of it is assumed).
        with patch.object(auto, 'checkout_fingerprint', side_effect=AssertionError('local read')), \
                self.assertRaises(auto.NoSignedRun):
            auto.resolve_image_lock(DOCS, True, Path(self.directory.name) / 'explicit', api=API(responses), cosign=Verifier())

    def test_anonymous_artifact_download_is_a_named_refusal(self):
        api = self.exact()
        for path in list(api.responses):
            if path.startswith('actions/artifacts/'):
                api.responses[path] = auto.GitHubAuthenticationRequired('run `gh auth login`')
        with self.assertRaises(auto.GitHubAuthenticationRequired):
            auto.resolve_image_lock(SHA, True, api=api, cosign=Verifier())


class ClientTests(unittest.TestCase):
    def test_client_prefers_authenticated_gh_else_anonymous(self):
        def status(code):
            return lambda command, **kwargs: subprocess.CompletedProcess(command, code)
        self.assertIsInstance(auto.github_client(status(0)), install_images.GitHub)
        self.assertIsInstance(auto.github_client(status(1)), auto.AnonymousGitHub)

        def missing(command, **kwargs):
            raise FileNotFoundError('gh')
        self.assertIsInstance(auto.github_client(missing), auto.AnonymousGitHub)

    def test_anonymous_reads_are_fixed_bounded_and_named(self):
        class Response(io.BytesIO):
            def __enter__(self):
                return self

            def __exit__(self, *args):
                self.close()

        class Opener:
            def __init__(self, outcome):
                self.outcome, self.urls = outcome, []

            def open(self, request, timeout):
                self.urls.append(request.full_url)
                if isinstance(self.outcome, Exception):
                    raise self.outcome
                return Response(self.outcome)

        opener = Opener(b'{"ok": true}')
        self.assertEqual(auto.AnonymousGitHub(opener).get('actions/runs/1'), b'{"ok": true}')
        self.assertEqual(opener.urls, ['https://api.github.com/repos/os-santiago/ai-sdlc/actions/runs/1'])
        with self.assertRaises(ValueError):
            auto.AnonymousGitHub(Opener(b'x' * (install_images.MAX_RESPONSE + 1))).get('x')
        unauthorized = urllib.error.HTTPError('u', 401, 'Unauthorized', {}, None)
        with self.assertRaises(auto.GitHubAuthenticationRequired):
            auto.AnonymousGitHub(Opener(unauthorized)).get('actions/artifacts/1/zip')
        limited = urllib.error.HTTPError('u', 403, 'Forbidden', {'X-RateLimit-Remaining': '0'}, None)
        with self.assertRaises(auto.GitHubAuthenticationRequired):
            auto.AnonymousGitHub(Opener(limited)).get('x')
        for failure in (urllib.error.HTTPError('u', 404, 'Not Found', {}, None), urllib.error.URLError('down')):
            with self.assertRaises(ValueError) as raised:
                auto.AnonymousGitHub(Opener(failure)).get('x')
            self.assertNotIsInstance(raised.exception, auto.ImageLockRefusal)

    def test_checkout_revision(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with self.assertRaises(auto.InstallerRevisionUnknown):
                auto.checkout_revision(root)
            (root / '.git').mkdir()
            reply = lambda stdout, code=0: (lambda command, **kwargs: subprocess.CompletedProcess(command, code, stdout, ''))
            self.assertEqual(auto.checkout_revision(root, reply(SHA + '\n')), SHA)
            for stdout, code in ((SHA, 128), ('main\n', 0), ('', 0)):
                with self.assertRaises(auto.InstallerRevisionUnknown):
                    auto.checkout_revision(root, reply(stdout, code))

    def test_checkout_fingerprint_matches_the_api_shape(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            git = lambda *args: subprocess.run(['git', '-C', directory, '-c', 'user.name=t', '-c', 'user.email=t@e',
                                                *args], check=True, capture_output=True, text=True).stdout.strip()
            git('init', '-q')
            (root / 'runtime/k8s').mkdir(parents=True)
            (root / 'runtime/k8s/a.yaml').write_text('a')
            (root / 'tools').mkdir()
            (root / 'tools/x.py').write_text('x')
            (root / 'install.sh').write_text('#!/bin/sh\n')
            (root / 'install.sh').chmod(0o755)
            git('add', '.')
            git('commit', '-q', '-m', 'c')
            revision = git('rev-parse', 'HEAD')
            fingerprint = auto.checkout_fingerprint(revision, root)
            self.assertEqual(fingerprint, (('tree', '040000', git('rev-parse', 'HEAD:runtime/k8s')),
                                           ('tree', '040000', git('rev-parse', 'HEAD:tools')),
                                           ('blob', '100755', git('rev-parse', 'HEAD:install.sh')), None))
            with self.assertRaises(auto.InstallerRevisionUnknown):
                auto.checkout_fingerprint('0' * 40, root)

    def test_container_inputs_match_the_publication_path_filter(self):
        workflow = (Path(__file__).resolve().parents[1] / '.github/workflows/containers.yml').read_text()
        push = workflow[workflow.index('\n  push:'):workflow.index('\n  workflow_dispatch:')]
        paths = re.search(r"paths: \[([^\]]+)\]", push).group(1)
        declared = {item.strip().strip("'").removesuffix('/**') for item in paths.split(',')}
        self.assertEqual(declared, {'/'.join(parts) for parts in auto.CONTAINER_INPUTS})


class CommandLineTests(Base):
    def test_cli_prints_the_lock_or_a_named_refusal(self):
        with patch.object(auto, 'github_client', return_value=self.exact()), \
                patch.object(install_images, 'pinned_cosign', return_value='cosign'), \
                patch.object(install_images.subprocess, 'run', side_effect=lambda command, **kwargs: subprocess.CompletedProcess(command, 0)), \
                patch('sys.stdout', new_callable=io.StringIO) as stdout:
            self.assertEqual(auto.main(['--revision', SHA, '--include-console']), 0)
        self.assertIn('Image lock: ' + str(auto.state_root() / (SHA + '-console') / 'images.lock.json'), stdout.getvalue())
        self.assertIn('containers run ' + str(RUN) + ' (exact), signatures verified', stdout.getvalue())
        with patch.object(auto, 'github_client', return_value=API(own_runs(FEATURE))), \
                patch('sys.stderr', new_callable=io.StringIO) as stderr, self.assertRaises(SystemExit) as exit_:
            auto.main(['--revision', FEATURE])
        self.assertEqual(exit_.exception.code, 1)
        self.assertIn('Image lock refused: RevisionNotOnMain: ', stderr.getvalue())
        with patch('sys.stderr', new_callable=io.StringIO), self.assertRaises(SystemExit):
            auto.main(['--revision', 'main'])
        with patch('sys.stderr', new_callable=io.StringIO), self.assertRaises(SystemExit):
            auto.main(['--revision', SHA, '--tag', 'latest'])


class InstallerHookTests(Base):
    def test_images_auto_resolves_before_the_lock_is_validated(self):
        import install
        output = Path(self.directory.name) / 'set'
        path = auto.resolve_image_lock(SHA, True, output, api=self.exact(), cosign=Verifier())
        with patch.object(auto, 'resolve_image_lock', return_value=path) as resolver, \
                patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run') as command:
            self.assertEqual(install.main(['plan', '--images', 'auto', '--flow-console']), 0)
        resolver.assert_called_once_with(include_console=True, include_delivery=False)
        self.assertEqual(command.call_args.args[0][:2], ['helm', 'template'])
        self.assertIn(path, command.call_args.args[0])
        with patch.object(auto, 'resolve_image_lock', side_effect=auto.NoSignedRun('none')), \
                patch.object(install, 'tools') as tools, self.assertRaises(auto.NoSignedRun):
            install.main(['plan', '--images', 'auto'])
        tools.assert_not_called()


if __name__ == '__main__':
    unittest.main()
