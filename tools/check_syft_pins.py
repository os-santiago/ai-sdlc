#!/usr/bin/env python3
"""Fail when CI installs or runs Syft other than through its pin (issue #1824).

``anchore/sbom-action`` downloaded the Syft installer script and the release
at run time, and GitHub's 403 and 503 answers failed image builds. CI now
installs Syft only with tools/ci_install_syft.py: one checksum-pinned release
asset, a bounded retry, and ``$RUNNER_TEMP/bin`` on ``PATH``. That file is
the only Syft pin, so workflows cannot drift apart.

Rules, over every workflow in .github/workflows and every composite action
under .github/actions (scripts ``*.sh`` under .github and tools get rules 2
and 3):

1. No ``uses:`` of an action whose reference mentions Syft or
   ``sbom-action`` (they fetch Syft at run time).
2. No Syft download outside the installer: no ``github.com/anchore/syft``
   or ``raw.githubusercontent.com/anchore/syft`` URL, no
   ``get.anchore.io``, no ``syft_<version>_<os>_...`` asset name. That covers
   ``curl ... install.sh | sh`` and a second, drifting pin.
3. An ``anchore/syft`` container image carries an ``@sha256:`` digest.
4. A step whose ``run:`` script mentions ``syft`` as a word follows, in the
   same job, a step that certainly runs ``python3 tools/ci_install_syft.py``:
   the command is in the script's unconditional part (tools/ci_text.runs),
   the step has no ``if:`` and no ``continue-on-error``, and the file's
   shells are POSIX. The installer's ``GITHUB_PATH`` entry reaches later
   steps only, so a ``syft`` in the installer's own step is not covered.
   Otherwise a skipped or failed install would let the job run an unpinned
   ``syft`` from the runner image.
5. A workflow whose ``jobs:`` yield no job (jobs indented by anything but 2
   spaces) and that mentions Syft is reported instead of passing unread.

How text is read: each step's YAML is decoded and its shell script split into
commands by tools/ci_text.py, as the other CI lints do (#1516). Shell
comments in a decoded ``run:`` script do not count as a use. The check fails
closed: a YAML node the decoder cannot read that mentions ``syft`` is a
finding, and an installer line that is not certainly run (in a comment, an
``echo``, behind ``&&`` of another command) covers nothing. Rules 1 to 3 read
raw lines, comments included.

The installer's own pin is checked too: SYFT_URL is the linux amd64 archive
of SYFT_VERSION's release tag on github.com, and both digests are SHA-256 hex.

Standard library only; no network access. Exit status 1 lists every finding.
"""
import argparse
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import ci_text  # noqa: E402
from check_docker_hub_refs import composite_steps, jobs, steps  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
INSTALLER = 'tools/ci_install_syft.py'
INSTALL_COMMAND = ('python3', INSTALLER)
USES = re.compile(r'^\s*(?:-\s+)?uses:\s*(.*)$')
ACTION_FETCHES_SYFT = re.compile(r'syft|sbom-action', re.I)
SYFT_DOWNLOAD = re.compile(r'(?:github\.com|githubusercontent\.com)/anchore/syft(?![\w.-])'
                           r'|get\.anchore\.io'
                           r'|syft_v?\d[\w.+-]*_(?:linux|darwin|windows|freebsd|netbsd|openbsd)_', re.I)
SYFT_IMAGE = re.compile(r'(?<![\w./-])(?:[\w.-]+\.[a-z]{2,}(?::\d+)?/)?anchore/syft(?![\w/-])([:@][\w.:@-]*)?', re.I)
DIGEST = re.compile(r'@sha256:[0-9a-f]{64}$')
SYFT_WORD = re.compile(r'(?<![\w.-])syft(?![\w-])', re.I)
SHA256 = re.compile(r'[0-9a-f]{64}')


def _line_findings(relative, lines, workflow_rules=True):
    findings = []
    for index, line in enumerate(lines):
        uses = USES.match(line)
        if workflow_rules and uses and ACTION_FETCHES_SYFT.search(uses.group(1)):
            findings.append((relative, index + 1, 'action %s fetches Syft at run time; run python3 %s instead'
                             % (uses.group(1).strip(), INSTALLER)))
        for match in SYFT_DOWNLOAD.finditer(line):
            findings.append((relative, index + 1, 'Syft download %r outside %s: the installer holds the only, '
                             'checksum-pinned Syft URL' % (match.group(0), INSTALLER)))
        for match in SYFT_IMAGE.finditer(line):
            if not DIGEST.search(match.group(0)):
                findings.append((relative, index + 1, 'Syft image %s must be pinned by @sha256 digest'
                                 % match.group(0)))
    return findings


def _flags(nodes):
    """The step-level keys of a decoded step that make it uncertain."""
    return sorted({node.key for node in nodes if node.path == ('-',) and node.key in ('if', 'continue-on-error')})


def check_ci_file(path, root):
    relative = path.relative_to(root).as_posix()
    lines = path.read_text().splitlines()
    findings = _line_findings(relative, lines)
    job_list = jobs(lines) or composite_steps(lines)
    if relative.startswith('.github/workflows/') and not job_list:
        top = next((i for i, line in enumerate(lines) if re.match(r'jobs:\s*(?:#.*)?$', line)), None)
        if top is not None and any(SYFT_WORD.search(line) for line in lines):
            findings.append((relative, top + 1, 'no jobs found under jobs:; indent workflow jobs with 2 spaces so '
                             'this check can read their Syft use'))
    posix = ci_text.posix_shells(lines)
    for name, first, last in job_list:
        installed = False
        for start, body in steps(lines, first, last):
            nodes = ci_text.decode_yaml(body.splitlines())
            installs = False
            for node in nodes:
                if node.value is None:
                    if SYFT_WORD.search('\n'.join(node.raw)):
                        findings.append((relative, start + 1 + node.line, 'job %s: a step this check cannot read '
                                         'mentions syft; write it as plain block YAML' % name))
                    continue
                if node.key != 'run' or node.path != ('-',):
                    continue
                if ci_text.runs(node.value, INSTALL_COMMAND):
                    installs = True
                    flags = _flags(nodes)
                    if flags or not posix:
                        findings.append((relative, start + 1 + node.line, 'job %s: the Syft install step must run '
                                         'unconditionally in a POSIX shell (found %s)'
                                         % (name, ', '.join(flags) or 'a non-POSIX shell:')))
                        installs = False
                script = ci_text.strip_shell_comments(node.value)
                if SYFT_WORD.search(script):
                    where = SYFT_WORD.search(script)
                    line = min(node.value_line + script[:where.start()].count('\n'), node.end)
                    reason = ('the step that installs it (GITHUB_PATH reaches later steps only)' if installs
                              else 'an earlier unconditional step running python3 ' + INSTALLER)
                    if not installed:
                        findings.append((relative, start + 1 + line,
                                         'job %s runs syft without %s' % (name, reason)))
            installed = installed or installs
    return findings


def check_installer(root):
    """The installer's pin is self-consistent."""
    findings = []
    path = root / INSTALLER
    if not path.is_file():
        return [(INSTALLER, 1, 'missing: CI installs Syft only through it')]
    text = path.read_text()
    values = dict(re.findall(r"^(SYFT_VERSION|SYFT_URL|SYFT_SHA256|SYFT_BINARY_SHA256) = '([^']*)'$", text, re.M))
    if set(values) != {'SYFT_VERSION', 'SYFT_URL', 'SYFT_SHA256', 'SYFT_BINARY_SHA256'}:
        return [(INSTALLER, 1, 'must set SYFT_VERSION, SYFT_URL, SYFT_SHA256 and SYFT_BINARY_SHA256 as literals')]
    version = values['SYFT_VERSION']
    if not re.fullmatch(r'\d+\.\d+\.\d+', version):
        findings.append((INSTALLER, 1, 'SYFT_VERSION %r is not a release version X.Y.Z' % version))
    expected = 'https://github.com/anchore/syft/releases/download/v%s/syft_%s_linux_amd64.tar.gz' % (version, version)
    if values['SYFT_URL'] != expected:
        findings.append((INSTALLER, 1, 'SYFT_URL must be %s' % expected))
    for key in ('SYFT_SHA256', 'SYFT_BINARY_SHA256'):
        if not SHA256.fullmatch(values[key]):
            findings.append((INSTALLER, 1, '%s must be 64 lowercase hex digits' % key))
    return findings


def ci_files(root):
    files = sorted((root / '.github/workflows').glob('*.y*ml'))
    files += sorted((root / '.github/actions').glob('**/action.y*ml'))
    return [path for path in files if path.is_file()]


def script_files(root):
    files = sorted((root / '.github').glob('**/*.sh')) + sorted((root / 'tools').glob('**/*.sh'))
    return [path for path in files if path.is_file()]


def check(root):
    root = Path(root)
    findings = check_installer(root)
    for path in ci_files(root):
        findings.extend(check_ci_file(path, root))
    for path in script_files(root):
        findings.extend(_line_findings(path.relative_to(root).as_posix(), path.read_text().splitlines(),
                                       workflow_rules=False))
    return findings


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--root', type=Path, default=ROOT, help='repository root')
    args = parser.parse_args(argv)
    findings = check(args.root)
    for path, line, message in findings:
        print('%s:%d: %s' % (path, line, message))
    if findings:
        print('%d Syft finding(s); see tools/check_syft_pins.py (issue #1824)' % len(findings), file=sys.stderr)
        return 1
    print('Every CI Syft use runs the checksum-pinned %s' % INSTALLER)
    return 0


if __name__ == '__main__':
    sys.exit(main())
