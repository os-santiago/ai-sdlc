#!/usr/bin/env python3
"""Tests for the distroless tag-and-digest pin rule (issue #1471)."""
from pathlib import Path
import shutil
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from check_apt_retries import image_files, logical_lines  # noqa: E402
import check_distroless_pins as lint  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
HEX = 'a' * 64
PINNED = 'gcr.io/distroless/static:nonroot@sha256:' + HEX
CONTAINERFILE = 'runtime/k8s/components/component/Containerfile'


class Repository:
    def __init__(self, files):
        self.directory = tempfile.mkdtemp()
        self.root = Path(self.directory)
        for name, text in files.items():
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)

    def __enter__(self):
        return self.root

    def __exit__(self, *_):
        shutil.rmtree(self.directory)


def findings(files):
    with Repository(files) as root:
        return lint.check(root)


class RepositoryRules(unittest.TestCase):
    def test_repository_files_pass(self):
        self.assertEqual(lint.check(ROOT), [])


class DistrolessPinRules(unittest.TestCase):
    def test_tag_and_digest_pin_passes(self):
        for tag in ('nonroot', 'nonroot-amd64', 'latest', 'debug'):
            self.assertEqual(findings({CONTAINERFILE: 'FROM gcr.io/distroless/static-debian12:%s@sha256:%s\n'
                                      % (tag, HEX)}), [], tag)

    def test_digest_without_a_tag_fails(self):
        for image in ('static', 'static-debian12', 'base-debian12'):
            found = findings({CONTAINERFILE: 'FROM gcr.io/distroless/%s@sha256:%s\n' % (image, HEX)})
            self.assertEqual(len(found), 1, image)
            self.assertEqual(found[0][:2], (CONTAINERFILE, 1))
            self.assertIn('nonroot', found[0][2])

    def test_tag_without_a_digest_fails(self):
        for reference in ('gcr.io/distroless/static:nonroot',
                          'gcr.io/distroless/static:nonroot@sha256:nothex',
                          'gcr.io/distroless/static:nonroot@sha256:' + 'a' * 63):
            found = findings({CONTAINERFILE: 'FROM %s\n' % reference})
            self.assertEqual(len(found), 1, reference)
            self.assertIn('pinned by @sha256 digest', found[0][2])

    def test_bare_distroless_name_fails(self):
        found = findings({CONTAINERFILE: 'FROM gcr.io/distroless/static\n'})
        self.assertEqual(len(found), 1)
        self.assertIn('pinned by @sha256 digest', found[0][2])

    def test_flags_and_stage_names_are_still_checked(self):
        for instruction in ('FROM --platform=$BUILDPLATFORM %s AS base\n',
                            'FROM %s AS runtime\n', 'from %s\n'):
            self.assertEqual(findings({CONTAINERFILE: instruction % PINNED}), [], instruction)
            found = findings({CONTAINERFILE:
                              instruction % 'gcr.io/distroless/static@sha256:' + HEX})
            self.assertEqual(len(found), 1, instruction)

    def test_the_second_stage_and_later_lines_are_reported(self):
        text = ('FROM golang@sha256:%s AS build\nRUN true\n\n'
                'FROM gcr.io/distroless/static@sha256:%s\nCOPY --from=build /out/x /x\n' % (HEX, HEX))
        found = findings({CONTAINERFILE: text})
        self.assertEqual(len(found), 1)
        self.assertEqual(found[0][1], 4)

    def test_non_distroless_and_arg_references_pass(self):
        for instruction in ('FROM docker.io/library/golang@sha256:%s AS build\n' % HEX,
                            'FROM moby/buildkit:v0.35.2@sha256:%s\n' % HEX,
                            'FROM ${BASE} AS driver\n',
                            'ARG BASE=gcr.io/distroless/static@sha256:%s\nFROM ${BASE}\n' % HEX):
            self.assertEqual(findings({CONTAINERFILE: instruction}), [], instruction)

    def test_comments_and_heredoc_lines_are_not_from_instructions(self):
        text = ('# FROM gcr.io/distroless/static@sha256:%s\n' % HEX +
                'FROM %s\n' % PINNED +
                'RUN python3 <<EOF\nfrom os import getuid\nEOF\n')
        self.assertEqual(findings({CONTAINERFILE: text}), [])

    def test_every_component_file_is_scanned(self):
        nested = 'runtime/k8s/components/component/nested/Dockerfile'
        for name in ('Containerfile', 'Dockerfile', 'a/Dockerfile.bak', nested):
            self.assertEqual(len(findings({name: 'FROM gcr.io/distroless/static\n'})), 1, name)

    def test_main_prints_findings_and_returns_nonzero(self):
        import io
        from unittest import mock
        with Repository({CONTAINERFILE: 'FROM gcr.io/distroless/static\n'}) as root, \
                mock.patch('sys.stdout', new=io.StringIO()) as out, \
                mock.patch('sys.stderr', new=io.StringIO()):
            self.assertEqual(lint.main(['--root', str(root)]), 1)
        self.assertIn('%s:1:' % CONTAINERFILE, out.getvalue())
        with Repository({CONTAINERFILE: 'FROM %s\n' % PINNED}) as root, \
                mock.patch('sys.stdout', new=io.StringIO()) as out:
            self.assertEqual(lint.main(['--root', str(root)]), 0)
        self.assertIn('pinned by tag and digest', out.getvalue())


class PinnedDigests(unittest.TestCase):
    """Every distroless pin in the repository is the :nonroot index the components share."""

    def test_repository_distroless_pins_use_a_nonroot_tag(self):
        seen = set()
        for path in image_files(ROOT):
            for _, line in logical_lines(path.read_text()):
                match = lint.FROM_IMAGE.match(line.strip())
                if match and lint.DISTROLESS.search(match.group(1)):
                    seen.add(match.group(1))
        self.assertTrue(seen, 'expected at least one distroless FROM in the repository')
        for reference in seen:
            self.assertRegex(reference, r':nonroot(-\w+)?@sha256:[0-9a-f]{64}$', reference)


if __name__ == '__main__':
    unittest.main()
