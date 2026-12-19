#!/usr/bin/env python3
"""Fail when a distroless base image is not pinned by tag and digest (issue #1471).

A ``FROM gcr.io/distroless/<image>@sha256:…`` pin without a tag follows the
registry's default tag. When ``gcr.io/distroless/static`` and
``static-debian12`` moved from amd64 manifests (base ``User`` 65532) to
multi-arch indexes whose amd64 config uses ``User`` 0, every untagged pin
silently changed which user the base runs as. The components kept their
explicit ``USER`` instruction, so nothing broke, but a later edit that drops
that line would run the container as root.

Every distroless ``FROM`` therefore names the ``:nonroot`` variant explicitly
— ``gcr.io/distroless/<image>:<tag>@sha256:<64 hex>`` — so the base default
stays non-root and the tag records which index the digest pins.

Checked files: every ``Containerfile``/``Dockerfile`` in the repository, the
same set tools/check_apt_retries.py scans. ``ARG``-resolved references such as
``FROM ${BASE}`` cannot be read with certainty and are left to review, matching
how the apt retry check treats them.

Standard library only; no network access. Exit status 1 lists every finding.
"""
import argparse
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
from check_apt_retries import image_files, logical_lines  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
DISTROLESS = re.compile(r'gcr\.io/distroless/')
# The image operand of a FROM instruction; check_apt_retries.STAGE documents
# why a heredoc line such as "from x import y" never fits this grammar (#1433).
FROM_IMAGE = re.compile(r'(?i)FROM(?:\s+--\S+)*\s+(\S+)(?:\s+AS\s+\S+)?\s*$')
TAG = re.compile(r'(?<=:)[\w][\w.-]*(?=@)')
DIGEST = re.compile(r'@sha256:[0-9a-f]{64}$')


def problem(image):
    """Why a distroless base reference is not acceptable, or None."""
    if '$' in image or not DISTROLESS.search(image):
        return None
    if not DIGEST.search(image):
        return 'a distroless base must be pinned by @sha256 digest'
    if not TAG.search(image):
        return ('a distroless base must name the :nonroot variant tag as well as the digest, '
                'e.g. %s:nonroot@sha256:<64 hex>' % image.split('@')[0])
    return None


def check_image_file(path, root):
    """Findings (path, line, message) for one Containerfile or Dockerfile."""
    relative = path.relative_to(root).as_posix()
    findings = []
    for number, line in logical_lines(path.read_text()):
        match = FROM_IMAGE.match(line.strip())
        if match:
            reason = problem(match.group(1))
            if reason:
                findings.append((relative, number, '%s: %s' % (match.group(1), reason)))
    return findings


def check(root):
    root = Path(root)
    findings = []
    for path in image_files(root):
        findings.extend(check_image_file(path, root))
    return findings


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--root', type=Path, default=ROOT, help='repository root')
    args = parser.parse_args(argv)
    findings = check(args.root)
    for path, line, message in findings:
        print('%s:%d: %s' % (path, line, message))
    if findings:
        print('%d distroless pin finding(s); see tools/check_distroless_pins.py (issue #1471)'
              % len(findings), file=sys.stderr)
        return 1
    print('Every distroless base is pinned by tag and digest')
    return 0


if __name__ == '__main__':
    sys.exit(main())
