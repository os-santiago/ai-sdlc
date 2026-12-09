#!/usr/bin/env python3
"""Resolve the verified installer image lock automatically (no run ID or revision by hand).

Given the installer checkout (default), a release tag (`latest` for the newest
`v*` release) or a full main commit, find the successful `containers` push run
on main that published its images, then resolve and verify that publication
with tools/install_images.py exactly as `--run RUN_ID --revision SHA` does:
the same publication identity checks and the same strict keyless signature
verification (never the unsigned-legacy exception). The verified image set is
cached per requested revision under the installer state directory, so a re-run
reads no network.

Library entry point (used by `./install.sh quickstart`):

    resolve_image_lock(revision=None, include_console=False, output_dir=None,
                       *, include_delivery=False, refresh=False) -> Path

Every refusal is an ImageLockRefusal subclass with a stable name:
InstallerRevisionUnknown, TagNotFound, RevisionNotOnMain, RunPending,
NoSignedRun, GitHubAuthenticationRequired, VerificationFailed,
CachedLockInvalid.
"""
import argparse
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
import zipfile

import install_images

ROOT = Path(__file__).resolve().parents[1]
SHA = install_images.SHA
DIGEST = install_images.DIGEST
REPOSITORY = install_images.REPOSITORY
WORKFLOW_PATH = '.github/workflows/containers.yml'
# Release tags (v0.1.0-alpha.2). Branch names and other refs are refused.
TAG = re.compile(r'v[0-9][0-9A-Za-z.+-]{0,63}')
# containers.yml publishes on a main push only when one of these paths
# changes (its `push.paths` filter, checked by the tests). Two commits whose
# entries at these paths are the same Git objects build the same images.
CONTAINER_INPUTS = (('runtime', 'k8s'), ('tools',), ('install.sh',), ('.github', 'workflows', 'containers.yml'))
# How many successful main publications created up to a revision's commit are
# compared with a revision that has no publication of its own (for example a docs-only commit).
CANDIDATE_RUNS = 10
COMMIT_DATE = re.compile(r'[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z')
RESOLUTION = 'resolution.json'
RESOLUTION_VERSION = 'ai-sdlc.image-resolution/v1'
OPTIONAL = {'console': 'flow-console', 'delivery': 'delivery-controller'}


class ImageLockRefusal(ValueError):
    """A named refusal: no image lock was written."""

    def __init__(self, message):
        super().__init__(message)
        self.message = message

    @property
    def reason(self):
        return type(self).__name__

    def __str__(self):
        return self.reason + ': ' + self.message


class InstallerRevisionUnknown(ImageLockRefusal):
    """The installer is not a Git checkout and no tag or revision was given."""


class TagNotFound(ImageLockRefusal):
    """The release tag does not exist or does not name a commit."""


class RevisionNotOnMain(ImageLockRefusal):
    """The revision is not reachable from main, so no signed publication exists."""


class RunPending(ImageLockRefusal):
    """The revision's containers run has not completed yet."""


class NoSignedRun(ImageLockRefusal):
    """No successful containers push run on main published the revision's images."""


class GitHubAuthenticationRequired(ImageLockRefusal):
    """Anonymous GitHub access cannot complete the resolution."""


class VerificationFailed(ImageLockRefusal):
    """The publication was found but its identity or signatures did not verify."""


class CachedLockInvalid(ImageLockRefusal):
    """An existing image set is not a complete, verified set for this request."""


def decode(raw):
    return install_images.decode(raw)


class AnonymousGitHub:
    """Unauthenticated, bounded reads of the public repository's REST API.

    Enough to find a publication; GitHub requires authentication to download
    workflow artifacts even for a public repository, which is refused by name.
    """

    BASE = 'https://api.github.com/repos/' + REPOSITORY + '/'

    def __init__(self, opener=None):
        self.deadline = time.monotonic() + 180
        self.opener = opener or urllib.request.build_opener()

    def get(self, path):
        remaining = self.deadline - time.monotonic()
        if remaining <= 0:
            raise ValueError('Image resolution deadline exceeded')
        request = urllib.request.Request(self.BASE + path, headers={
            'Accept': 'application/vnd.github+json', 'User-Agent': 'ai-sdlc-installer',
            'X-GitHub-Api-Version': '2022-11-28'})
        try:
            with self.opener.open(request, timeout=min(30, remaining)) as response:
                data = response.read(install_images.MAX_RESPONSE + 1)
        except urllib.error.HTTPError as exc:
            exc.close()
            if exc.code == 401:
                raise GitHubAuthenticationRequired(
                    'GitHub requires authentication to download the publication\'s image identities; '
                    'run `gh auth login` (read-only access is enough) and retry') from None
            if exc.code in (403, 429) and (exc.headers or {}).get('X-RateLimit-Remaining') == '0':
                raise GitHubAuthenticationRequired(
                    'the anonymous GitHub API rate limit is exhausted; run `gh auth login` and retry') from None
            raise ValueError('GitHub publication read failed') from None
        except (urllib.error.URLError, OSError):
            raise ValueError('GitHub publication read failed') from None
        if len(data) > install_images.MAX_RESPONSE:
            raise ValueError('GitHub publication response exceeded its bound')
        return data


def github_client(runner=subprocess.run):
    """The gh CLI client when gh is authenticated for github.com, else anonymous."""
    try:
        status = runner(['gh', 'auth', 'status', '--hostname', 'github.com'], stdin=subprocess.DEVNULL,
                        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30, check=False)
    except (OSError, subprocess.SubprocessError):
        return AnonymousGitHub()
    return install_images.GitHub() if status.returncode == 0 else AnonymousGitHub()


def checkout_revision(root=ROOT, runner=subprocess.run):
    """The full commit the installer checkout is at."""
    if not (root / '.git').exists():
        raise InstallerRevisionUnknown(
            str(root) + ' is not a Git checkout; pass a release tag (--tag latest or --tag vX.Y.Z) or --revision SHA')
    try:
        result = runner(['git', '-C', str(root), 'rev-parse', '--verify', 'HEAD^{commit}'], stdin=subprocess.DEVNULL,
                        capture_output=True, text=True, timeout=30, check=False)
    except (OSError, subprocess.SubprocessError):
        result = None
    revision = result.stdout.strip() if result is not None and result.returncode == 0 else ''
    if not SHA.fullmatch(revision):
        raise InstallerRevisionUnknown('the installer checkout has no readable HEAD commit; pass --tag or --revision')
    return revision


def checkout_fingerprint(revision, root=ROOT, runner=subprocess.run):
    """The CONTAINER_INPUTS fingerprint of a commit, read from the local checkout.

    Shaped like InputReader.fingerprint: (type, mode, object) per input, or
    None when the path is absent. Used for the checkout's own commit so the
    inputs being installed are never taken from the API's description.
    """
    result = []
    for parts in CONTAINER_INPUTS:
        try:
            listed = runner(['git', '-C', str(root), 'ls-tree', '-z', '--full-tree', revision, '--', '/'.join(parts)],
                            stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=30, check=False)
        except (OSError, subprocess.SubprocessError):
            listed = None
        if listed is None or listed.returncode != 0:
            raise InstallerRevisionUnknown('the container inputs of the checkout commit ' + revision + ' are not readable; '
                                           'pass --tag or --revision')
        records = [record for record in listed.stdout.split('\0') if record]
        if not records:
            result.append(None)
            continue
        header, _, path = records[0].partition('\t')
        fields = header.split(' ')
        if len(records) != 1 or path != '/'.join(parts) or len(fields) != 3 or not SHA.fullmatch(fields[2]):
            raise InstallerRevisionUnknown('unexpected container input listing in the checkout; pass --tag or --revision')
        result.append((fields[1], fields[0], fields[2]))
    return tuple(result)


def latest_release_tag(api):
    """The newest published (non-draft) release whose tag is a `v*` version."""
    releases = decode(api.get('releases?per_page=30'))
    if not isinstance(releases, list):
        raise ValueError('Unexpected release listing')
    for release in releases:
        if (isinstance(release, dict) and release.get('draft') is False
                and isinstance(release.get('tag_name'), str) and TAG.fullmatch(release['tag_name'])):
            return release['tag_name']
    raise TagNotFound('the repository has no published v* release')


def tag_commit(api, tag):
    """Dereference a release tag (lightweight or annotated) to its commit."""
    if not isinstance(tag, str) or not TAG.fullmatch(tag):
        raise TagNotFound(repr(tag) + ' is not a release tag (vX.Y.Z)')
    try:
        ref = decode(api.get('git/ref/tags/' + tag))
        if not isinstance(ref, dict) or ref.get('ref') != 'refs/tags/' + tag or not isinstance(ref.get('object'), dict):
            raise ValueError('Unexpected tag reference')
        target = ref['object']
        for _ in range(4):
            sha = target.get('sha')
            if not isinstance(sha, str) or not SHA.fullmatch(sha):
                raise ValueError('Unexpected tag object')
            if target.get('type') == 'commit':
                return sha
            if target.get('type') != 'tag':
                raise ValueError('Tag does not name a commit')
            annotated = decode(api.get('git/tags/' + sha))
            if not isinstance(annotated, dict) or annotated.get('sha') != sha or not isinstance(annotated.get('object'), dict):
                raise ValueError('Unexpected annotated tag')
            target = annotated['object']
    except GitHubAuthenticationRequired:
        raise
    except ValueError:
        raise TagNotFound('release tag ' + tag + ' was not found or does not name a commit') from None
    raise TagNotFound('release tag ' + tag + ' nests too many tag objects')


def revision_on_main(api, revision):
    """True when the commit is main's head or one of its ancestors."""
    try:
        compare = decode(api.get('compare/main...' + revision + '?per_page=1'))
    except GitHubAuthenticationRequired:
        raise
    except ValueError:
        return False
    return isinstance(compare, dict) and compare.get('status') in ('identical', 'behind')


def main_runs(api, query):
    listing = decode(api.get('actions/workflows/containers.yml/runs?' + query))
    if not isinstance(listing, dict) or not isinstance(listing.get('workflow_runs'), list):
        raise ValueError('Unexpected workflow run listing')
    return [run for run in listing['workflow_runs']
            if isinstance(run, dict) and type(run.get('id')) is int and run['id'] > 0
            and isinstance(run.get('head_sha'), str) and SHA.fullmatch(run['head_sha'])
            and run.get('head_branch') == 'main' and run.get('event') == 'push' and run.get('path') == WORKFLOW_PATH]


class InputReader:
    """Reads the Git objects at CONTAINER_INPUTS for a commit (trees are cached by SHA)."""

    def __init__(self, api):
        self.api = api
        self.trees = {}

    def entries(self, tree):
        if tree not in self.trees:
            self.trees[tree] = install_images.tree_entries(self.api, tree)
        return self.trees[tree]

    def commit(self, revision):
        commit = decode(self.api.get('git/commits/' + revision))
        if not isinstance(commit, dict) or commit.get('sha') != revision or not isinstance(commit.get('tree'), dict):
            raise ValueError('Unexpected Git commit record')
        return commit

    def fingerprint(self, revision, commit=None):
        commit = commit or self.commit(revision)
        result = []
        for parts in CONTAINER_INPUTS:
            tree, entry = commit['tree'].get('sha'), None
            for index, name in enumerate(parts):
                entry = self.entries(tree).get(name)
                if entry is None or index == len(parts) - 1:
                    break
                if entry.get('type') != 'tree':
                    raise ValueError('Unexpected container input entry')
                tree = entry.get('sha')
            result.append(None if entry is None else (entry.get('type'), entry.get('mode'), entry.get('sha')))
        return tuple(result)


def find_publication(api, revision, local_fingerprint=None):
    """(run ID, image revision, match) of the signed publication for a main revision.

    local_fingerprint: optional callable returning the revision's
    CONTAINER_INPUTS fingerprint from a trusted local checkout; when given it
    replaces the fingerprint the API describes for the revision itself.
    """
    own = main_runs(api, 'head_sha=' + revision + '&per_page=100')
    own = [run for run in own if run['head_sha'] == revision]
    succeeded = [run for run in own if run.get('status') == 'completed' and run.get('conclusion') == 'success']
    if succeeded:
        return max(run['id'] for run in succeeded), revision, 'exact'
    pending = [run for run in own if run.get('status') != 'completed']
    if pending:
        raise RunPending('containers run ' + str(max(run['id'] for run in pending)) + ' of ' + revision
                         + ' is ' + str(pending[0].get('status')) + '; retry when it completes')
    if own:
        failed = max(own, key=lambda run: run['id'])
        raise NoSignedRun('containers run ' + str(failed['id']) + ' of ' + revision + ' concluded '
                          + str(failed.get('conclusion')) + '; it published no installable images')
    if not revision_on_main(api, revision):
        raise RevisionNotOnMain(revision + ' could not be confirmed on main (not pushed, or on another branch); only main pushes publish '
                                'signed images. Install a release (--tag latest) or a main commit')
    # No publication of its own: a main commit that changed none of the
    # container inputs installs the images of a publication built from the
    # same inputs.
    reader = InputReader(api)
    commit = reader.commit(revision)
    committed = (commit.get('committer') or {}).get('date') if isinstance(commit.get('committer'), dict) else None
    if not isinstance(committed, str) or not COMMIT_DATE.fullmatch(committed):
        raise ValueError('Unexpected Git commit date')
    target = local_fingerprint() if local_fingerprint is not None else reader.fingerprint(revision, commit)
    # The publications created up to the commit: the nearest earlier main
    # publication is the one a commit without container changes inherits.
    query = 'branch=main&event=push&status=success&created=%3C%3D' + committed + '&per_page=' + str(CANDIDATE_RUNS)
    for run in main_runs(api, query)[:CANDIDATE_RUNS]:
        if run.get('status') == 'completed' and run.get('conclusion') == 'success' and reader.fingerprint(run['head_sha']) == target:
            return run['id'], run['head_sha'], 'same-container-inputs'
    raise NoSignedRun('no successful containers run on main published ' + revision + ', and none of the '
                      + str(CANDIDATE_RUNS) + ' publications before it was built from the same container inputs '
                      '(runtime/k8s, tools, install.sh, containers.yml); install a release with --tag latest')


def state_base():
    return Path(os.environ.get('XDG_STATE_HOME', Path.home() / '.local/state'))


def state_root():
    # Beside the installer's per-cluster state (XDG_STATE_HOME or HOME). The
    # underscore cannot be a cluster name, so the directories never collide.
    return state_base() / 'ai-sdlc' / '_image-locks'


def private_state_root(create=False):
    """state_root() after checking that no other user can change it.

    The cache is reused without re-running signature verification, so:

    - the state base (XDG_STATE_HOME, default ~/.local/state; it may be a
      symbolic link) must be a directory owned by this user or root and not
      writable by others (group-writable is accepted: with a private user
      group and umask 002 it is the norm); a missing base is created with
      its parents;
    - ai-sdlc/ and _image-locks/ below it must be real directories owned by
      this user; they are created one level at a time with mode 0700, and
      one that is group- or other-writable (for example created under umask
      002) is tightened to 0700, with a notice on stderr.

    Anything owned by another user, a foreign-writable base or a symbolic
    link below the base is refused (CachedLockInvalid).
    """
    base, root = state_base(), state_root()
    uid = os.getuid()
    refuse = (' must be a directory that no other user can change before image locks are cached beneath it; '
              'fix its ownership or mode, or pass --output DIR')
    try:
        if create and not os.path.lexists(base):
            # exist_ok: a concurrent resolution may create it first; the
            # checks below apply to whatever is there.
            base.mkdir(parents=True, mode=0o700, exist_ok=True)
        info = base.stat()
    except FileNotFoundError:
        if create:
            # For example a symbolic link whose target is missing.
            raise CachedLockInvalid('the state directory ' + str(base) + ' is not accessible; fix it or pass --output DIR') from None
        return root
    except OSError as exc:
        raise CachedLockInvalid('cannot prepare the state directory ' + str(base) + ' (' + type(exc).__name__ + ')') from None
    if not stat.S_ISDIR(info.st_mode) or info.st_uid not in (uid, 0) or info.st_mode & 0o002:
        raise CachedLockInvalid(str(base) + refuse)
    path = base
    for name in root.relative_to(base).parts:
        path = path / name
        try:
            if create and not os.path.lexists(path):
                try:
                    path.mkdir(mode=0o700)
                except FileExistsError:
                    pass   # created concurrently: checked below like any existing one
            info = path.lstat()
        except FileNotFoundError:
            return root
        except OSError as exc:
            raise CachedLockInvalid('cannot prepare the image lock cache directory ' + str(path) + ' ('
                                    + type(exc).__name__ + ')') from None
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != uid:
            raise CachedLockInvalid(str(path) + refuse)
        if info.st_mode & 0o022:
            try:
                os.chmod(path, 0o700, follow_symlinks=False)
            except (OSError, NotImplementedError):
                raise CachedLockInvalid(str(path) + refuse) from None
            print('Tightened ' + str(path) + ' to mode 0700 (it was writable by group or others)', file=sys.stderr)
    return root

def variant(include_console, include_delivery):
    names = [name for name, chosen in (('console', include_console), ('delivery', include_delivery)) if chosen]
    return '-'.join(names) or 'core'


def expected_components(include_console, include_delivery):
    return install_images.ARTIFACT_COMPONENTS | ({OPTIONAL['console']} if include_console else set()) \
        | ({OPTIONAL['delivery']} if include_delivery else set())


def read_json(path):
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode):
        raise ValueError('Not a regular file: ' + path.name)
    return decode(path.read_bytes())


def validate_set(directory, revision, include_console, include_delivery):
    """Check an existing image set for this request; return its lock path.

    The set is trusted only as a complete, self-consistent record of a strict
    verification: every expected image signed (no legacy acceptance), lock and
    pins equal to the verified identities, in a private directory of this user.
    """
    try:
        info = directory.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o022:
            raise ValueError('directory must be a private directory of this user')
        resolution = read_json(directory / RESOLUTION)
        if (not isinstance(resolution, dict) or resolution.get('version') != RESOLUTION_VERSION
                or resolution.get('requestedRevision') != revision
                or resolution.get('includeConsole') is not bool(include_console)
                or resolution.get('includeDelivery') is not bool(include_delivery)
                or not isinstance(resolution.get('imageRevision'), str) or not SHA.fullmatch(resolution['imageRevision'])
                or type(resolution.get('run')) is not int):
            raise ValueError('resolution record does not match the request')
        image_revision = resolution['imageRevision']
        lock = read_json(directory / 'images.lock.json')
        import install
        install.image_lock(directory / 'images.lock.json')
        evidence = read_json(directory / 'images.evidence.json')
        if (directory / 'evidence.json').read_bytes() != (directory / 'images.evidence.json').read_bytes():
            raise ValueError('evidence copies differ')
        expected = expected_components(include_console, include_delivery)
        signatures = evidence.get('signatures') if isinstance(evidence, dict) else None
        if (lock['image'].get('tag') != image_revision or evidence.get('revision') != image_revision
                or evidence.get('repository') != REPOSITORY or evidence.get('run') != resolution['run']
                or not isinstance(evidence.get('images'), dict) or set(evidence['images']) != expected
                or not isinstance(signatures, dict) or signatures.get('legacyAccepted') is not False
                or signatures.get('certificateIdentity') != install_images.CERTIFICATE_IDENTITY
                or signatures.get('images') != {name: 'verified' for name in expected}):
            raise ValueError('evidence is not a strict verification of this publication')
        digests = {name: item.get('digest') for name, item in evidence['images'].items() if isinstance(item, dict)}
        if (any(lock['components'][key]['digest'] != digests.get(name) for key, name in install_images.COMPONENTS.items())
                or lock['migrator']['digest'] != digests.get('migrator')):
            raise ValueError('lock digests differ from the verified identities')
        for chosen, name, pin_version, filename in (
                (include_console, OPTIONAL['console'], 'ai-sdlc.console-images/v1', 'console-images.json'),
                (include_delivery, OPTIONAL['delivery'], 'ai-sdlc.delivery-images/v1', 'delivery-images.json')):
            if chosen and read_json(directory / filename) != {'version': pin_version, 'revision': image_revision,
                                                              'digest': digests.get(name)}:
                raise ValueError(filename + ' differs from the verified identity')
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as exc:
        detail = exc.message if isinstance(exc, ImageLockRefusal) else str(exc) if isinstance(exc, ValueError) else type(exc).__name__
        raise CachedLockInvalid(str(directory) + ' is not a verified image set for ' + revision + ' (' + detail
                                + '); remove it or pass --refresh') from None
    return directory / 'images.lock.json'


def requested_revision(revision, api_factory):
    """(full SHA, tag or None, api or None) for the requested revision."""
    if revision is None:
        return checkout_revision(), None, None
    if isinstance(revision, str) and SHA.fullmatch(revision):
        return revision, None, None
    api = api_factory()
    tag = latest_release_tag(api) if revision == 'latest' else revision
    return tag_commit(api, tag), tag, api


SET_FILES = {'images.lock.json', 'evidence.json', 'images.evidence.json', 'console-images.json',
             'delivery-images.json', RESOLUTION}


def ours(directory):
    """A private directory of this user holding only image set files (possibly none).

    Only such a directory is ever removed: a leftover staging copy, or the
    set that --refresh replaces.
    """
    try:
        info = directory.lstat()
        if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid():
            return False
        return all(entry.name in SET_FILES and entry.is_file(follow_symlinks=False) for entry in os.scandir(directory))
    except OSError:
        return False


def resolve_image_lock(revision=None, include_console=False, output_dir=None, *, include_delivery=False,
                       refresh=False, api=None, cosign=None):
    """Return the path of a verified images.lock.json for a revision.

    revision: None for the installer checkout's HEAD commit, 'latest' for the
    newest v* release, a release tag (vX.Y.Z) or a full 40-character main
    commit. include_console / include_delivery also pin the flow console /
    delivery controller (console-images.json / delivery-images.json beside the
    lock, as `./install.sh local --flow-console` / `--delivery` read them).
    output_dir: the image set directory; default
    $XDG_STATE_HOME/ai-sdlc/_image-locks/<commit>-<variant>. An existing set
    for the same request is reused without network access; refresh=True
    resolves again and replaces it. Raises an ImageLockRefusal subclass.
    """
    factory = (lambda: api) if api is not None else github_client
    # The cache location is checked (and prepared) before any network read.
    root = private_state_root(create=True) if output_dir is None else None
    commit, tag, client = requested_revision(revision, factory)
    if output_dir is not None:
        directory = Path(output_dir)
    else:
        directory = root / (commit + '-' + variant(include_console, include_delivery))
    if not refresh and (directory.exists() or directory.is_symlink()):
        return validate_set(directory, commit, include_console, include_delivery)
    if refresh and directory.exists() and not (ours(directory) and (directory / RESOLUTION).is_file()):
        raise CachedLockInvalid(str(directory) + ' exists and was not written by this resolver; choose another directory')
    client = client or factory()
    # The checkout's own container inputs are read locally, not from the API.
    local = (lambda: checkout_fingerprint(commit)) if revision is None else None
    run_id, image_revision, match = find_publication(client, commit, local)
    try:
        # The same resolution and strict signature verification as
        # `install_images.py --run --revision` without --allow-unsigned-legacy.
        lock, evidence = install_images.resolve(client, run_id, image_revision, verify=install_images.signature_verifier(client, image_revision, False, cosign=cosign),
                                                include_console=include_console, include_delivery=include_delivery)
    except ImageLockRefusal:
        raise
    except install_images.SignatureError as exc:
        raise VerificationFailed('containers run ' + str(run_id) + ': ' + type(exc).__name__ + ' (' + exc.component
                                 + '); no image lock was written') from None
    except (ValueError, OSError, subprocess.SubprocessError, zipfile.BadZipFile) as exc:
        raise VerificationFailed('containers run ' + str(run_id) + ' did not resolve to a complete, verified '
                                 'publication (' + type(exc).__name__ + '); no image lock was written') from None
    if output_dir is None:
        private_state_root(create=True)   # checked again right before writing
    else:
        directory.parent.mkdir(parents=True, mode=0o700, exist_ok=True)
    # A staging directory unique to this resolution (mkdtemp: private, never
    # shared), so concurrent resolutions of the same request cannot interleave.
    holder = Path(tempfile.mkdtemp(prefix='.' + directory.name + '.', suffix='.partial', dir=directory.parent))
    try:
        staging = holder / 'set'
        install_images.write_outputs(staging, lock, evidence, image_revision, include_console=include_console,
                                     include_delivery=include_delivery)
        resolution = {'version': RESOLUTION_VERSION, 'requestedRevision': commit, 'requestedTag': tag,
                      'imageRevision': image_revision, 'run': run_id, 'match': match,
                      'includeConsole': bool(include_console), 'includeDelivery': bool(include_delivery)}
        (staging / RESOLUTION).write_text(json.dumps(resolution, indent=2) + '\n')
        if refresh and ours(directory):
            shutil.rmtree(directory)
        try:
            staging.rename(directory)
        except OSError:
            # A concurrent resolution of the same request finished first; its
            # set is used only if it validates like any cached set.
            if not (directory.exists() or directory.is_symlink()):
                raise
    finally:
        shutil.rmtree(holder, ignore_errors=True)
    return validate_set(directory, commit, include_console, include_delivery)

def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n\n')[0])
    source = parser.add_mutually_exclusive_group()
    source.add_argument('--tag', help='Release tag (vX.Y.Z), or `latest` for the newest v* release; default: this checkout')
    source.add_argument('--revision', help='Full 40-character main commit; default: this checkout')
    parser.add_argument('--include-console', action='store_true', help='Also pin the flow console (console-images.json)')
    parser.add_argument('--include-delivery', action='store_true', help='Also pin the delivery controller (delivery-images.json)')
    parser.add_argument('--output', type=Path, help='Image set directory; default: the per-revision cache under the installer state directory')
    parser.add_argument('--refresh', action='store_true', help='Resolve and verify again, replacing a cached set')
    args = parser.parse_args(argv)
    if args.revision is not None and not SHA.fullmatch(args.revision):
        parser.error('--revision requires a full lowercase 40-character commit SHA')
    try:
        path = resolve_image_lock(args.tag or args.revision, args.include_console, args.output,
                                  include_delivery=args.include_delivery, refresh=args.refresh)
    except ImageLockRefusal as exc:
        parser.exit(1, 'Image lock refused: ' + str(exc) + '\n')
    except (ValueError, OSError, subprocess.SubprocessError) as exc:
        parser.exit(1, 'Image lock resolution failed: ' + type(exc).__name__ + '\n')
    resolution = decode((path.parent / RESOLUTION).read_bytes())
    print('Image lock: ' + str(path))
    print('Images of ' + resolution['imageRevision'] + ' from containers run ' + str(resolution['run'])
          + ' (' + resolution['match'] + '), signatures verified')
    print('Install with: ./install.sh local --images ' + str(path) + (' --flow-console' if args.include_console else ''))
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
