from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

from check_distroless import violations


class DistrolessTest(unittest.TestCase):
    def test_pins(self):
        digest = '@sha256:' + 'a' * 64
        for name in ('static', 'static-debian12'):
            base = 'gcr.io/distroless/' + name
            for suffix in ('', digest, ':latest' + digest, ':debug-nonroot' + digest,
                           ':nonroot', ':nonroot' + digest[:-1], ':nonroot' + digest + 'f'):
                with self.subTest(suffix=suffix):
                    self.assertEqual([2], list(violations(
                        f'FROM scratch\n  fRoM --platform=linux/amd64 {base}{suffix} AS runtime')))
            self.assertEqual([], list(violations(f'FROM {base}:nonroot{digest} AS final')))

    def test_continuations_and_comments(self):
        self.assertEqual([2], list(violations(
            '# FROM gcr.io/distroless/static\nFROM \\\n# ignored\n  gcr.io/distroless/static')))
        self.assertEqual([], list(violations('FROM example.org/distroless/static\nFROM build')))

    def test_base_argument(self):
        self.assertEqual([1], list(violations('ARG BASE=gcr.io/distroless/static\nFROM ${BASE}')))
        self.assertEqual([1], list(violations('ARG BASE="gcr.io/distroless/static"')))

    def test_escape_directive(self):
        self.assertEqual([3], list(violations(
            '# syntax=docker/dockerfile:1\n# EsCaPe = `\nFROM `\ngcr.io/distroless/static')))
        self.assertEqual([3], list(violations(
            '# ordinary comment\n# escape=`\nFROM \\\ngcr.io/distroless/static')))

    def test_copy_text_and_following_stage(self):
        # The document line is reported too (fail closed); the real stage is never lost.
        self.assertEqual([3, 5], sorted(violations(
            'FROM scratch\nCOPY <<EOF /doc\nFROM gcr.io/distroless/static is unsafe\n'
            'EOF\nFROM gcr.io/distroless/static AS final')))

    def test_heredoc_text_is_checked_conservatively(self):
        # Fail closed: heredoc content is never skipped, so no real stage can hide.
        self.assertEqual([3], list(violations(
            'FROM scratch\nCOPY <<EOF /doc\nFROM gcr.io/distroless/static\nEOF\n')))
        self.assertEqual([5], list(violations(
            'FROM busybox\nCOPY <<EOF-DOC /x\ndata\nEOF-DOC\nFROM gcr.io/distroless/static')))
        self.assertEqual([3], list(violations(
            "FROM busybox\nRUN echo '<<EOF'\nFROM gcr.io/distroless/static")))
        self.assertEqual([5], list(violations(
            'FROM busybox\nCOPY <<#EOF /x\ndata\\\n#EOF\nFROM gcr.io/distroless/static')))

    def test_argument_prefix_expression_is_refused(self):
        self.assertEqual([2], list(violations('ARG REGISTRY=gcr.io\nFROM ${REGISTRY}/distroless/static')))

    def test_multiple_defaults(self):
        self.assertEqual([1], list(violations('ARG OTHER="unfinished BASE=gcr.io/distroless/static')))
        for ref in ('$BASE', '${BASE}'):
            with self.subTest(ref=ref):
                self.assertEqual([1], list(violations(
                    f'ARG OTHER=x BASE=gcr.io/distroless/static:latest\nFROM {ref}')))
        self.assertEqual([], list(violations(
            'ARG OTHER="a BASE=gcr.io/distroless/static" BASE=alpine')))
        self.assertEqual([], list(violations(
            'ARG BASE=gcr.io/distroless/static:nonroot@sha256:' + 'a' * 64 + ' OTHER=x')))

    def test_cli(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            script = root / 'tools' / 'check_distroless.py'
            script.parent.mkdir()
            shutil.copyfile(Path(__file__).with_name(script.name), script)
            nested = root / 'service' / 'Containerfile'
            nested.parent.mkdir()
            (root / 'Dockerfile').write_text('FROM scratch\n')
            unsafe = 'gcr.io/distroless/static@sha256:' + 'a' * 64
            pinned = unsafe.replace('@', ':nonroot@')
            rejected = (
                'FROM "gcr.io"/distroless/static@sha256:' + 'a' * 64,
                'FROM ${BASE:-' + unsafe + '}',
                'FROM ${BASE:+alpine}',
                'FROM ${BASE:-${OTHER}}',
                'ARG REG=gcr.io\nFROM $REG/distroless/static',
                'ARG BASE\nFROM $BASE',
                'ARG BASE=alpine\nARG BASE=scratch\nFROM ${BASE}',
                'ARG BASE="alpine"\nFROM $BASE',
                'ARG BASE=$OTHER\nFROM $BASE',
                'FROM scratch\nARG BASE=alpine\nFROM $BASE',
                r'FROM gcr\.io/distroless/static',
                'FROM $MISSING',
                'FROM "alpine linux"',
                '# escape=`\nFROM gcr`.io/distroless/static',
            )
            cases = [
                (source, 1, f'service/Containerfile:{len(source.splitlines())}: unsupported FROM expression\n')
                for source in rejected
            ]
            cases.extend([
                (f'FROM {pinned}', 0, ''),
                (f'ARG BASE={pinned}\nFROM --platform=$TARGETPLATFORM $BASE AS build\n'
                 'FROM ${BASE}', 0, ''),
                ('FROM scratch', 0, ''),
                # An instruction still open at end of file is parsed by BuildKit.
                (f'FROM {unsafe}\\\n', 1,
                 'service/Containerfile:1: distroless requires :nonroot@sha256:<digest>\n'),
                (f'FROM {unsafe}\\\n# trailing comment\n', 1,
                 'service/Containerfile:1: distroless requires :nonroot@sha256:<digest>\n'),
                (f'FROM \\\n{unsafe} \\', 1,
                 'service/Containerfile:1: distroless requires :nonroot@sha256:<digest>\n'),
                ('# comment\nARG OTHER=x BASE=gcr.io/distroless/static\nFROM $BASE', 1,
                 'service/Containerfile:2: distroless requires :nonroot@sha256:<digest>\n'),
            ])
            for source, status, error in cases:
                with self.subTest(source=source):
                    nested.write_text(source)
                    result = subprocess.run([sys.executable, script], cwd=root, text=True,
                                            capture_output=True, timeout=10)
                    self.assertEqual(status, result.returncode, result.stderr)
                    self.assertEqual(error, result.stderr)
