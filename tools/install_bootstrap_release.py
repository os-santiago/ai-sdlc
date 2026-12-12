#!/usr/bin/env python3
"""Stamp the pinned bootstrap (get.sh) for a release and write its checksum.

Maintainer step for a release (docs/quickstart.md#publishing-the-bootstrap):

    python3 tools/install_bootstrap_release.py --tag v0.1.0-alpha.3 \
        --commit FULL_COMMIT_SHA --output /tmp/ai-sdlc-bootstrap

It checks that the tag names exactly that commit in this checkout (fetch the
tags first), copies get.sh with PINNED_REF and PINNED_COMMIT filled in, writes
SHA256SUMS for it and prints the release-notes lines, including the cosign
commands that verify the keyless signatures. Nothing is signed or uploaded by
this tool.

The release-bootstrap workflow (.github/workflows/release-bootstrap.yml) runs
it on every published v* release, signs get.sh and SHA256SUMS with cosign
sign-blob (GitHub OIDC, no stored key) and attaches the four files to the
release. Run it by hand only to inspect the output or to publish an unsigned
fallback (gh release upload TAG DIR/get.sh DIR/SHA256SUMS).

The stamped copy then runs with no arguments besides the installer's:

    curl -fsSL https://github.com/os-santiago/ai-sdlc/releases/download/TAG/get.sh | bash -s -- quickstart
"""
import argparse
import hashlib
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
SOURCE = ROOT / 'get.sh'
SHA = re.compile(r'[0-9a-f]{40}')
# The tags get.sh accepts (is_tag) and install_images_auto resolves.
TAG = re.compile(r'v[0-9][0-9A-Za-z.+-]{0,63}')
REPOSITORY = 'os-santiago/ai-sdlc'
# The keyless signer: the release-bootstrap workflow running at the release tag.
SIGNER_WORKFLOW = '.github/workflows/release-bootstrap.yml'
OIDC_ISSUER = 'https://token.actions.githubusercontent.com'
SIGNED = ('get.sh', 'SHA256SUMS')
BUNDLE_SUFFIX = '.sigstore.json'
# The cosign the workflow signs and verifies with, and the oldest a verifier
# should use: 3.1.3 fixed a verify-blob identity bypass through a legacy bundle
# (GHSA-fx35-mq7g-6g98); 3.1.6 / 2.6.6 fixed the 2026-12 verification advisories.
COSIGN_URL = 'https://github.com/sigstore/cosign/releases/download/v3.1.6/cosign-linux-amd64'
COSIGN_SHA256 = '318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6'
COSIGN_MINIMUM = 'v3.1.6 or v2.6.6'
PLACEHOLDERS = {'ref': "PINNED_REF=''", 'commit': "PINNED_COMMIT=''"}


def tag_commit(repo, tag, runner=subprocess.run):
    """The commit the tag names in the local checkout, or None."""
    result = runner(['git', '-C', str(repo), 'rev-parse', '--verify', '--quiet', 'refs/tags/' + tag + '^{commit}'],
                    capture_output=True, text=True, check=False, stdin=subprocess.DEVNULL)
    value = result.stdout.strip()
    return value if result.returncode == 0 and SHA.fullmatch(value) else None


def stamp(text, tag, commit):
    """get.sh with the two pins filled in; refuses a source without exactly one empty slot each."""
    if not TAG.fullmatch(tag or ''):
        raise ValueError('Not a release tag (vX.Y.Z...): %r' % (tag,))
    if not SHA.fullmatch(commit or ''):
        raise ValueError('The commit must be a full 40-hex lowercase SHA')
    for placeholder in PLACEHOLDERS.values():
        if text.count('\n' + placeholder + '\n') != 1:
            raise ValueError('get.sh must hold exactly one empty line ' + placeholder + ' (already stamped?)')
    text = text.replace('\n' + PLACEHOLDERS['ref'] + '\n', "\nPINNED_REF='%s'\n" % tag, 1)
    return text.replace('\n' + PLACEHOLDERS['commit'] + '\n', "\nPINNED_COMMIT='%s'\n" % commit, 1)


def certificate_identity(tag):
    """The Fulcio certificate identity (SAN) of the release-bootstrap workflow at the tag."""
    return 'https://github.com/%s/%s@refs/tags/%s' % (REPOSITORY, SIGNER_WORKFLOW, tag)


def verify_command(tag, commit, name):
    """The cosign verify-blob command for one signed release file."""
    return ' \\\n  '.join([
        'cosign verify-blob --bundle %s%s' % (name, BUNDLE_SUFFIX),
        '--certificate-identity %s' % certificate_identity(tag),
        '--certificate-oidc-issuer %s' % OIDC_ISSUER,
        '--certificate-github-workflow-sha %s' % commit,
        name])


def release_notes(tag, commit, digest, signed=True):
    """Release-notes lines; the cosign section only when the workflow signs the files."""
    base = 'https://github.com/%s' % REPOSITORY
    lines = [
        '### One-line bootstrap',
        '',
        '```bash',
        'curl -fsSL %s/releases/download/%s/get.sh | bash -s -- quickstart' % (base, tag),
        '```',
        '',
        'It fetches `%s` and refuses unless it is commit `%s`.' % (tag, commit),
        'Equivalent without the release asset (the script and the source both addressed by the commit):',
        '',
        '```bash',
        'curl -fsSL https://raw.githubusercontent.com/%s/%s/get.sh | bash -s -- --ref %s quickstart'
        % (REPOSITORY, commit, commit),
        '```',
        '',
        '`get.sh` SHA-256: `%s` (also in `SHA256SUMS`).' % digest,
        '']
    if not signed:
        return '\n'.join(lines)
    return '\n'.join(lines + [
        '`get.sh` and `SHA256SUMS` are signed keyless by the `release-bootstrap` workflow at this tag',
        '(bundles `get.sh%s` and `SHA256SUMS%s`). To verify before running, download the files' % (BUNDLE_SUFFIX, BUNDLE_SUFFIX),
        'and check them with cosign %s or later (a piped `curl | bash` cannot verify itself).' % COSIGN_MINIMUM,
        'The subshell stops at the first failed step, so `get.sh` runs only after every check passed:',
        '',
        '```bash',
        '(',
        '  set -euo pipefail',
        '  for f in get.sh get.sh%s SHA256SUMS SHA256SUMS%s; do' % (BUNDLE_SUFFIX, BUNDLE_SUFFIX),
        '    curl -fsSLO %s/releases/download/%s/"$f"' % (base, tag),
        '  done',
        '  ' + verify_command(tag, commit, 'get.sh').replace('\n', '\n  '),
        '  ' + verify_command(tag, commit, 'SHA256SUMS').replace('\n', '\n  '),
        '  sha256sum -c SHA256SUMS',
        '  bash get.sh quickstart',
        ')',
        '```',
        ''])


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--tag', required=True, help='Release tag (vX.Y.Z...)')
    parser.add_argument('--commit', required=True, help='Full commit SHA the tag names')
    parser.add_argument('--output', type=Path, required=True, help='New or empty directory for get.sh and SHA256SUMS')
    parser.add_argument('--unsigned', action='store_true',
                        help='Omit the cosign verification lines (a manual upload without signatures)')
    parser.add_argument('--repo', type=Path, default=ROOT, help=argparse.SUPPRESS)
    args = parser.parse_args(argv)
    try:
        text = (args.repo / 'get.sh').read_text()
        stamped = stamp(text, args.tag, args.commit)
        found = tag_commit(args.repo, args.tag)
        if found is None:
            raise ValueError('Tag %s is not in %s; run git fetch --tags first' % (args.tag, args.repo))
        if found != args.commit:
            raise ValueError('Tag %s names %s, not %s' % (args.tag, found, args.commit))
        if args.output.exists() and (not args.output.is_dir() or any(args.output.iterdir())):
            raise ValueError('%s must be a new or empty directory' % args.output)
        args.output.mkdir(parents=True, exist_ok=True)
        target = args.output / 'get.sh'
        target.write_text(stamped)
        target.chmod(0o755)
        digest = hashlib.sha256(stamped.encode()).hexdigest()
        (args.output / 'SHA256SUMS').write_text('%s  get.sh\n' % digest)
    except (OSError, ValueError) as error:
        print('install_bootstrap_release: ' + str(error), file=sys.stderr)
        return 1
    print(release_notes(args.tag, args.commit, digest, signed=not args.unsigned))
    return 0


if __name__ == '__main__':
    sys.exit(main())
