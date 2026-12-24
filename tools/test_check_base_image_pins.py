#!/usr/bin/env python3
"""Tests for the tag@digest base image rule (issue #1699)."""
import io
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_base_image_pins as lint  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
D = '@sha256:' + 'a' * 64
GOLANG = 'docker.io/library/golang:1.27.5' + D
PLAYWRIGHT_DIGEST_ONLY = 'mcr.microsoft.com/playwright/python' + D
# CI sets this so a missing reference parser fails instead of skipping.
ORACLE_REQUIRED = os.environ.get('BASE_IMAGE_PIN_ORACLE') == 'required'


def messages(text):
    return [message for _, _, message in lint.findings(text)]


def lines(text):
    return sorted(number for number, _, _ in lint.findings(text))


class Repository:
    def __init__(self, files, allowlist=None):
        self.directory = tempfile.mkdtemp()
        self.root = Path(self.directory)
        for name, text in files.items():
            path = self.root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)
        if allowlist is not None:
            (self.root / '.github').mkdir(exist_ok=True)
            (self.root / lint.ALLOWLIST).write_text(allowlist)

    def __enter__(self):
        return self.root

    def __exit__(self, *_):
        shutil.rmtree(self.directory)


class Repo(unittest.TestCase):
    def test_repository_passes(self):
        self.assertEqual(lint.check(ROOT), [])

    def test_main_reports_and_fails(self):
        with Repository({'c/Containerfile': 'FROM %s\n' % PLAYWRIGHT_DIGEST_ONLY}) as root:
            out = io.StringIO()
            with mock.patch('sys.stdout', out), mock.patch('sys.stderr', io.StringIO()):
                self.assertEqual(lint.main(['--root', str(root)]), 1)
            self.assertIn('c/Containerfile:1: %s is pinned by digest only' % PLAYWRIGHT_DIGEST_ONLY, out.getvalue())

    def test_browser_verifier_base_matches_playwright_lock(self):
        # The base image ships the browsers for its Playwright release, and the
        # hash-checked lock installs the Python package: they must move together.
        component = ROOT / 'runtime/k8s/components/browser-verifier'
        base = re.search(r'^FROM mcr\.microsoft\.com/playwright/python:v(\d+\.\d+\.\d+)-noble@sha256:[0-9a-f]{64}$',
                         (component / 'Containerfile').read_text(), re.M)
        self.assertIsNotNone(base, 'browser-verifier must be FROM playwright/python:v<version>-noble@sha256:...')
        lock = re.search(r'^playwright==(\S+)', (component / 'requirements.lock').read_text(), re.M)
        self.assertEqual(base[1], lock[1])

    def test_dependabot_ignores_cover_docker_hub_library_names(self):
        # Dependabot names official images library/<name> (#1690 proposed Node 22 -> 26).
        text = (ROOT / '.github/dependabot.yml').read_text()
        rules = re.findall(r'- dependency-name:\s*(\S+)\s*\n\s*update-types:\s*(\[[^\]]*\])', text)
        self.assertIn(('node', '["version-update:semver-major"]'), rules)
        for name, types in rules:
            if '/' not in name and name in ('node', 'golang', 'eclipse-temurin'):
                self.assertIn(('library/' + name, types), rules, name)

    def test_dependabot_npm_ignores_typescript_majors(self):
        # TypeScript majors change compiler defaults (#1712): every npm entry
        # must ignore them, like the Node-major rule for images.
        text = (ROOT / '.github/dependabot.yml').read_text()
        entries = re.split(r'^  - (?=package-ecosystem:)', text, flags=re.M)[1:]
        npm = [entry for entry in entries if re.match(r'package-ecosystem:\s*npm\s*$', entry, re.M)]
        self.assertTrue(npm, 'dependabot.yml has no npm entry')
        for entry in npm:
            rules = re.findall(r'- dependency-name:\s*(\S+)\s*\n\s*update-types:\s*(\[[^\]]*\])', entry)
            self.assertIn(('typescript', '["version-update:semver-major"]'), rules, entry.splitlines()[1])


class Rules(unittest.TestCase):
    def test_accepted_pins(self):
        for image in (GOLANG, 'golang:1.27.5' + D, 'mcr.microsoft.com/playwright/python:v1.65.2-noble' + D,
                      'registry:5000/a/b:t' + D, 'localhost/x:1' + D, 'gcr.io/distroless/static:nonroot' + D,
                      'quay.io/a__b/c-d.e:T_1.2-x' + D):
            with self.subTest(image=image):
                self.assertEqual(messages('FROM %s AS build\n' % image), [])

    def test_rejected_pins(self):
        cases = {
            PLAYWRIGHT_DIGEST_ONLY: 'digest only',
            'golang' + D: 'digest only',
            'registry:5000/golang' + D: 'digest only',
            'golang:1.27.5': 'no @sha256 digest',
            'golang': 'no @sha256 digest',
            'golang:latest' + D: 'latest tag',
            'golang:1.27.5' + D[:-1]: 'no @sha256 digest',
            'golang:1.27.5' + D + 'a': 'no @sha256 digest',
            'golang:1.27.5' + D.upper().replace('SHA256', 'sha256'): 'no @sha256 digest',
            'Golang:1.27.5' + D: 'not a valid',
            'golang:' + D: 'not a valid',
            'golang:1.27.5@sha512:' + 'a' * 128: 'no @sha256 digest',
        }
        for image, reason in cases.items():
            with self.subTest(image=image):
                found = messages('FROM %s\n' % image)
                self.assertEqual(len(found), 1, found)
                self.assertIn(reason, found[0])

    def test_stages_and_scratch(self):
        text = 'FROM %s AS build\nFROM build AS se_c.o-nd2\nFROM se_c.o-nd2\nFROM scratch\n' % GOLANG
        self.assertEqual(messages(text), [])
        # A later stage name does not cover an earlier reference.
        self.assertEqual(lines('FROM later\nFROM %s AS later\n' % GOLANG), [1])
        # A stage cannot name itself: FROM golang AS golang pulls the image.
        self.assertEqual(lines('FROM golang AS golang\n'), [1])

    def test_spacing_case_flags_and_continuations(self):
        for text in ('fRoM %s aS b\n', '\tFROM   --platform=$BUILDPLATFORM   %s\n', 'FROM \\\n  %s\n',
                     'FROM \\\n# comment\n  %s AS x\n', '\ufeffFROM %s\n', 'FROM %s\r\n'):
            with self.subTest(text=text):
                self.assertEqual(messages(text % GOLANG), [])
                self.assertEqual(len(messages(text % PLAYWRIGHT_DIGEST_ONLY)), 1, text)

    def test_escape_directive(self):
        self.assertEqual(lines('# escape=`\nFROM `\n%s\n' % PLAYWRIGHT_DIGEST_ONLY), [2])
        self.assertEqual(messages('# escape=`\nFROM `\n%s\n' % GOLANG), [])

    def test_argument_defaults(self):
        for ref in ('$BASE', '${BASE}'):
            with self.subTest(ref=ref):
                self.assertEqual(messages('ARG BASE=%s\nFROM %s AS b\n' % (GOLANG, ref)), [])
                found = messages('ARG BASE=%s\nFROM %s\n' % (PLAYWRIGHT_DIGEST_ONLY, ref))
                self.assertEqual(len(found), 1)
                self.assertIn('digest only', found[0])
                self.assertIn('(default of ARG BASE)', found[0])

    def test_uncertain_arguments_fail_closed(self):
        for text in ('FROM ${BASE}\n',  # no default
                     'ARG BASE\nFROM ${BASE}\n',
                     'ARG BASE=%s\nARG BASE=%s\nFROM ${BASE}\n' % (GOLANG, GOLANG),  # redeclared
                     'ARG BASE="%s"\nFROM ${BASE}\n' % GOLANG,  # quoted
                     'ARG OTHER="open BASE=%s\nFROM ${BASE}\n' % GOLANG,  # unterminated quote
                     'FROM %s AS a\nARG BASE=%s\nFROM ${BASE}\n' % (GOLANG, GOLANG),  # stage-scoped ARG
                     'ARG REGISTRY=docker.io\nFROM ${REGISTRY}/library/golang:1.27.5%s\n' % D,
                     'FROM "%s"\n' % GOLANG, 'FROM {{ base }}\n', 'FROM\n'):
            with self.subTest(text=text):
                found = messages(text)
                self.assertTrue(found, text)
                self.assertTrue(any('unsupported' in m for m in found), found)

    def test_unterminated_quote_in_argument_is_reported(self):
        self.assertEqual(lines('ARG BASE=%s\nARG OTHER="open\nFROM ${BASE}\n' % GOLANG), [2])

    def test_stage_names_are_ascii_lower_case_and_exact(self):
        # podman 4.9.3 matches stage names case-sensitively (FROM evil after AS Evil:
        # "evil: image not known"); BuildKit v0.26.2 case-insensitively. Python and Go
        # both fold U+212A (Kelvin) to k.
        for alias in ('Evil', 'EVIL', '\u212aali', 'e\u0301', '_x', '1x', 'a$b', 'build:1'):
            with self.subTest(alias=alias):
                found = list(lint.findings('FROM scratch AS %s\nFROM %s\n' % (alias, alias.lower())))
                self.assertIn((1, 'AS ' + alias, lint.ALIAS_REFUSED % alias), found)
                # The refused alias is never trusted: the reference is checked as an image.
                self.assertTrue(any(number == 2 for number, _, _ in found), found)
        # A refusal also stops later aliases from being trusted.
        found = messages('FROM scratch AS Evil\nFROM scratch AS ok\nFROM ok\n')
        self.assertEqual(len(found), 2, found)
        # Aliases before it stay trusted.
        self.assertEqual(len(messages('FROM %s AS ok\nFROM scratch AS Evil\nFROM ok\n' % GOLANG)), 1)
        # A reference must equal the alias exactly (podman: "repository name must be lowercase").
        self.assertEqual(lines('FROM %s AS build\nFROM BUILD\n' % GOLANG), [2])

    def test_physical_backstop(self):
        # Heredoc text is read as instructions (fail closed); the backstop reports a
        # digest-only FROM-like physical line even when logical parsing joined it away.
        self.assertEqual(lines('FROM %s\nRUN true \\\nFROM %s\n' % (GOLANG, PLAYWRIGHT_DIGEST_ONLY)), [3])


# Inputs where text the builder does not read as an instruction would declare a
# stage alias (audit of #1701). Each builder verdict was recorded with the
# real builders, not with dockerfile-parse, which shares the blind spot:
# BuildKit's frontend parser (github.com/moby/buildkit v0.26.2,
# parser.Parse + instructions.Parse) and podman 4.9.3 (buildah/imagebuilder),
# `podman build --pull=never`. "image" means the builder pulls the name.
HEREDOC_ALIAS = 'FROM scratch AS a\nRUN <<EOF\nFROM scratch AS tools\nEOF\nFROM tools\n'
# BuildKit: 2 stages, the last FROM tools is an image. podman 4.9.3 has no
# heredoc support ("Unknown instruction: EOF").
HEREDOC_CONTROL = 'FROM scratch AS a\nFROM scratch AS tools\nFROM tools\n'
# BuildKit: 3 stages, tools is a stage. podman: builds.
DOUBLE_ESCAPE_ALIAS = 'FROM scratch AS a\nRUN echo \\\\\nFROM scratch AS evil\nFROM evil\n'
# podman: "creating build container: evil: image not known" (it continues the
# line and swallows the alias). BuildKit: 3 stages, evil is a stage. The
# builders disagree, so the lint refuses.
SINGLE_ESCAPE_ALIAS = 'FROM scratch AS a\nRUN echo \\\nFROM scratch AS evil\nFROM evil\n'
# Both builders: evil is an image (the continuation swallows the alias line).
COPY_FROM_IMAGE = 'FROM scratch AS a\nCOPY --from=tools /x /x\n'
# BuildKit: COPY --from=tools is an image. podman: "COPY --from=tools: no stage or image found".
COPY_FROM_STAGE = 'FROM scratch AS tools\nCOPY x /x\nFROM scratch\nCOPY --from=tools /x /x\n'
# BuildKit: tools is a stage. podman: builds (the context holds x).
MOUNT_FROM_IMAGE = 'FROM scratch AS a\nRUN --mount=type=bind,from=tools,target=/m true\n'
# BuildKit: the mount source tools is an image. podman: "from=tools: no stage or image found".

# Whitespace and line breaks other than space, tab and newline (re-audit of
# 552b125d). BuildKit v0.26.2 reads 'scratch<U+00A0>AS<U+00A0>evil' as one
# image name and, in every case, FROM evil as an image; podman 4.9.3 fails
# each with "evil: image not known". Python's \s/split()/splitlines() would
# have split there and registered evil as a stage.
UNUSUAL_ALIASES = {
    'U+00A0': 'FROM scratch\u00a0AS\u00a0evil\nFROM evil\n',
    'U+2003': 'FROM scratch\u2003AS\u2003evil\nFROM evil\n',
    'U+0085': 'FROM scratch AS a\nRUN echo hi\u0085FROM scratch AS evil\nFROM evil\n',
    'U+2028': 'FROM scratch AS a\nRUN echo hi\u2028FROM scratch AS evil\nFROM evil\n',
    'lone CR': 'FROM scratch AS a\nRUN echo hi\rFROM scratch AS evil\nFROM evil\n',
    'VT': 'FROM scratch AS a\nRUN echo hi\x0bFROM scratch AS evil\nFROM evil\n',
}


class AliasesOutsideInstructions(unittest.TestCase):
    def test_unusual_whitespace_is_refused_and_no_alias_is_trusted(self):
        for name, text in UNUSUAL_ALIASES.items():
            with self.subTest(name=name):
                found = messages(text)
                self.assertTrue(any('whitespace or a line break' in m for m in found), found)
                self.assertTrue(any(m.startswith('evil has no @sha256 digest') for m in found), found)
        # Aliases earlier in the file are not trusted either: the line split itself is uncertain.
        text = 'FROM %s AS build\nFROM build\n# note\u00a0here\n' % GOLANG
        self.assertEqual(len(messages(text)), 2)
        # CRLF line endings and non-ASCII text in comments stay accepted.
        self.assertEqual(messages('# immutable ref \u2014 full SHA\r\nFROM %s AS b\r\nFROM b\r\n' % GOLANG), [])

    def test_cr_cr_lf_is_refused(self):
        # Both builders read \r\r\n benignly; refusing it is stricter and keeps one rule.
        self.assertTrue(any('U+000D' in m for m in messages('FROM %s AS b\r\r\nFROM b\n' % GOLANG)))

    def test_files_are_read_without_newline_translation(self):
        with Repository({'Containerfile': UNUSUAL_ALIASES['lone CR']}) as root:
            self.assertTrue(any('U+000D' in m for _, _, m in lint.check(root)))

    def test_heredoc_is_refused_and_later_aliases_are_not_trusted(self):
        found = list(lint.findings(HEREDOC_ALIAS))
        self.assertIn((2, 'RUN <<EOF', lint.HEREDOC), found)
        # The alias in the body is not trusted: FROM tools is checked as an image.
        self.assertTrue(any(number == 5 and 'no @sha256 digest' in message for number, _, message in found), found)
        self.assertEqual(messages(HEREDOC_CONTROL), [])

    def test_heredoc_spellings_are_refused(self):
        for opener in ('RUN <<-EOT', 'RUN <<"EOF"', "COPY <<'X' /x", 'run cat <<EOF', 'ADD <<A <<B /'):
            with self.subTest(opener=opener):
                text = 'FROM %s AS a\n%s\nbody\nEOF\n' % (GOLANG, opener)
                self.assertIn(lint.HEREDOC, messages(text))

    def test_aliases_before_a_refusal_stay_trusted(self):
        text = 'FROM %s AS build\nRUN <<EOF\nx\nEOF\nFROM build\n' % GOLANG
        self.assertEqual(messages(text), [lint.HEREDOC])
        text = 'FROM %s AS build\nRUN echo \\\\\nFROM build\n' % GOLANG
        self.assertEqual(messages(text), [lint.DOUBLE_ESCAPE])

    def test_heredoc_line_declares_nothing(self):
        # An ARG default on the heredoc line itself is not trusted either.
        found = messages('ARG BASE=%s <<EOF\nEOF\nFROM ${BASE}\n' % GOLANG)
        self.assertIn(lint.HEREDOC, found)
        self.assertIn(lint.UNSUPPORTED, found)

    def test_doubled_escape_is_refused_and_later_aliases_are_not_trusted(self):
        found = list(lint.findings(DOUBLE_ESCAPE_ALIAS))
        self.assertIn((2, 'RUN echo \\\\', lint.DOUBLE_ESCAPE), found)
        self.assertTrue(any(number == 4 and 'no @sha256 digest' in message for number, _, message in found), found)
        # With the escape directive, a doubled backtick is the same case.
        self.assertIn(lint.DOUBLE_ESCAPE, messages('# escape=`\nFROM scratch AS a\nRUN echo ``\nFROM scratch AS e\n'))

    def test_single_escape_continuation_swallows_the_alias(self):
        self.assertEqual(lines(SINGLE_ESCAPE_ALIAS), [4])

    def test_copy_and_mount_sources(self):
        self.assertEqual(lines(COPY_FROM_IMAGE), [2])
        self.assertEqual(lines(MOUNT_FROM_IMAGE), [2])
        self.assertEqual(messages(COPY_FROM_STAGE), [])
        ok = 'FROM %s AS b\nFROM scratch\n' % GOLANG
        for instruction in ('COPY --from=b /x /x', 'COPY --from=0 /x /x',
                            'COPY --link --from=%s /x /x' % GOLANG, 'COPY --chown=1 /x /x', 'COPY a b',
                            'RUN --mount=type=bind,from=b,target=/m true', 'RUN --mount=type=cache,target=/c true',
                            'RUN true --from=x'):
            with self.subTest(instruction=instruction):
                self.assertEqual(messages(ok + instruction + '\n'), [])
        for instruction, reason in (('COPY --from=1 /x /x', 'no @sha256 digest'),  # the current stage
                                    ('COPY --from=B /x /x', 'no @sha256 digest'),  # exact match only (podman)
                                    ('COPY --from=later /x /x', 'no @sha256 digest'),
                                    ('COPY --from=golang' + D + ' /x /x', 'digest only'),
                                    ('ADD --from=tools /x /x', 'no @sha256 digest'),
                                    ('COPY --from=$X /x /x', 'unsupported'),
                                    ('COPY --from /x /x', 'unsupported'),
                                    ('RUN --mount=type=bind,from=tools true', 'no @sha256 digest'),
                                    # BuildKit lower-cases mount keys.
                                    ('RUN --mount=type=bind,source=/s,FROM=tools true', 'no @sha256 digest'),
                                    ('RUN --mount="type=bind,from=b" true', 'unsupported'),
                                    ('RUN --mount="type=bind,FROM=b" true', 'unsupported')):
            with self.subTest(instruction=instruction):
                found = messages(ok + instruction + '\n')
                self.assertEqual(len(found), 1, found)
                self.assertIn(reason, found[0])


class RealBuilder(unittest.TestCase):
    """podman decides which names are images; the lint must flag every one (#1701 audit)."""

    def setUp(self):
        if not shutil.which('podman'):
            if os.environ.get('BASE_IMAGE_PIN_BUILDER') == 'required':
                self.fail('podman is required (BASE_IMAGE_PIN_BUILDER=required)')
            self.skipTest('podman is not installed')

    def pulls_an_image(self, text, name):
        """Whether podman, offline, fails a build that names ``name`` as neither a stage nor a local image.
        Wording-independent: a non-zero exit whose output names the image (a control must build)."""
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / 'Containerfile'
            path.write_bytes(text.encode())
            (Path(directory) / 'x').write_text('x')
            result = subprocess.run(['podman', 'build', '--pull=never', '-q', '-f', str(path), directory],
                                    capture_output=True, text=True, timeout=120)
        return result.returncode != 0 and re.search(r'\b%s\b' % name, result.stdout + result.stderr) is not None

    def test_lint_flags_every_name_podman_pulls(self):
        cases = [('double escape', DOUBLE_ESCAPE_ALIAS, 'evil'), ('single escape', SINGLE_ESCAPE_ALIAS, 'evil'),
                 ('copy from', COPY_FROM_IMAGE, 'tools'), ('mount from', MOUNT_FROM_IMAGE, 'tools')]
        cases += [(name, text, 'evil') for name, text in UNUSUAL_ALIASES.items()]
        cases += [('capitalised alias', 'FROM scratch AS Evil\nFROM evil\n', 'evil'),
                  ('capitalised alias, copy', 'FROM scratch AS Evil\nFROM scratch\nCOPY --from=evil /x /x\n', 'evil'),
                  ('Kelvin sign alias', 'FROM scratch AS \u212aali\nFROM kali\n', 'kali')]
        for name, text, image in cases:
            with self.subTest(name=name):
                self.assertTrue(self.pulls_an_image(text, image), 'podman resolved %s as a stage' % image)
                self.assertTrue(messages(text))
        for name, text in (('stage control', HEREDOC_CONTROL), ('copy stage control', COPY_FROM_STAGE)):
            with self.subTest(name=name):
                self.assertFalse(self.pulls_an_image(text, 'tools'))
                self.assertEqual(messages(text), [])


class Allowlist(unittest.TestCase):
    def test_entry_exempts_and_unused_entry_fails(self):
        files = {'a/Containerfile.j2': 'FROM {{ base }}\n', 'b/Dockerfile': 'FROM %s\n' % GOLANG}
        with Repository(files, 'a/Containerfile.j2:{{ base }}  # template\n') as root:
            self.assertEqual(lint.check(root), [])
        with Repository(files, 'a/Containerfile.j2:{{ base }}  # template\nb/Dockerfile:x  # stale\n') as root:
            self.assertEqual([m for _, _, m in lint.check(root)], ['unused allowlist entry b/Dockerfile:x'])
        with Repository(files) as root:
            self.assertEqual([p for p, _, _ in lint.check(root)], ['a/Containerfile.j2'])

    def test_entry_needs_reason(self):
        with Repository({}, 'a/Containerfile:x\n') as root:
            with self.assertRaises(ValueError):
                lint.check(root)

    def test_scanned_file_names(self):
        bad = 'FROM %s\n' % PLAYWRIGHT_DIGEST_ONLY
        names = ['Containerfile', 'Dockerfile', 'x/Containerfile.base', 'y/app.dockerfile', 'z/web.Containerfile',
                 'node_modules/p/Dockerfile', '.git/Dockerfile', 'README.md']
        with Repository({name: bad for name in names}) as root:
            self.assertEqual(sorted(p for p, _, _ in lint.check(root)),
                             ['Containerfile', 'Dockerfile', 'x/Containerfile.base', 'y/app.dockerfile',
                              'z/web.Containerfile'])


def mutations(text):
    """Generated spellings of a build file: spacing, case, continuations, flags,
    comments and line endings, plus pins with the tag or digest removed."""
    yield text
    yield re.sub(r'(?m)^FROM ', 'from ', text)
    yield re.sub(r'(?m)^FROM ', 'FROM    ', text)
    yield re.sub(r'(?m)^FROM ', '\tFROM\t', text)
    yield re.sub(r'(?m)^FROM ', 'FROM \\\n    ', text)
    yield re.sub(r'(?m)^FROM ', 'FROM --platform=$BUILDPLATFORM ', text)
    yield re.sub(r'(?m)^FROM ', '# FROM golang@sha256:%s\nFROM ' % ('b' * 64), text)
    yield re.sub(r' AS ', ' as ', text)
    yield text.replace('\n', '\r\n')
    yield re.sub(r':[A-Za-z0-9_.-]+(@sha256:)', r'\1', text)  # drop every tag
    yield re.sub(r'@sha256:[0-9a-f]{64}', '', text)  # drop every digest
    yield re.sub(r':[A-Za-z0-9_.-]+(@sha256:)', r':latest\1', text, count=1)


class ReferenceParser(unittest.TestCase):
    """dockerfile-parse (the parser of Red Hat's container build service) as an oracle."""

    def setUp(self):
        try:
            from dockerfile_parse import DockerfileParser
        except ImportError:
            if ORACLE_REQUIRED:
                raise
            self.skipTest('dockerfile-parse is not installed (tools/base-image-pin-oracle-requirements.txt)')
        self.parser = DockerfileParser

    def oracle(self, text):
        """Base images the reference parser resolves, without stage references and scratch."""
        parser = self.parser(fileobj=io.BytesIO(text.encode()), env_replace=True)
        stages, found = {'scratch'}, []
        froms = [i for i in parser.structure if i['instruction'] == 'FROM']
        for instruction, parent in zip(froms, parser.parent_images):
            if parent.lower() not in stages:
                found.append(parent)
            words = instruction['value'].split()
            if len(words) >= 2 and words[-2].lower() == 'as':
                stages.add(words[-1].lower())
        return found

    def test_agrees_with_reference_parser(self):
        corpus = [p.read_text() for p in lint.build_files(ROOT) if not p.name.endswith('.j2')]
        self.assertGreater(len(corpus), 15)
        compared = refused = rejected = 0
        for source in corpus:
            for text in mutations(source):
                resolved = list(lint.bases(text))
                if any(image is None for _, _, image, _, _ in resolved):
                    refused += 1  # the lint refuses (fails closed); nothing to compare
                    continue
                compared += 1
                ours = [image for _, expression, image, _, _ in resolved if not expression.startswith('--')]
                self.assertEqual(ours, self.oracle(text), text)
                verdict = [image for image in ours if lint.problem(image)]
                self.assertEqual(verdict, [image for image in self.oracle(text) if lint.problem(image)])
                rejected += bool(verdict)
        print('\nreference parser: %d compared, %d with findings, %d refused' % (compared, rejected, refused))
        self.assertGreater(compared, 100)
        self.assertGreater(rejected, 30)


if __name__ == '__main__':
    unittest.main()
