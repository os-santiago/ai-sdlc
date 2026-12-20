#!/usr/bin/env python3
"""Fail when apt runs without bounded retries in a build or CI (issue #1392).

A ``snapshot.ubuntu.com`` 503 during ``apt-get install`` failed main's
containers run and blocked an upgrade until a manual re-run. apt does not
retry failed fetches by default, so every apt use must run with
``Acquire::Retries`` configured: an ``apt.conf.d`` snippet written earlier in
the same Containerfile stage or workflow job, or an
``-o Acquire::Retries=<n>`` option on the apt-get command itself — the option
covers only that one invocation. The Playwright driver's
``install --with-deps`` shells out to apt, so it counts as apt use; another
command's ``-o`` option does not reach it.

Checked files: every ``Containerfile``/``Dockerfile`` in the repository (each
``FROM`` starts a stage without the previous stage's config) and every
workflow under .github/workflows plus composite actions under .github/actions
(a config file written by one step persists for later steps of the same job,
but not for other jobs, which run on other runners).

Standard library only; no network access. Exit status 1 lists every finding.
"""
import argparse
import os
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
from check_docker_hub_refs import composite_steps, jobs, steps  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
RETRY = 'Acquire::Retries'
RETRY_NAME = '(?i:' + re.escape(RETRY) + r')(?![\w:])'  # not Acquire::Retries::Delay (#1433)
APT_USE = re.compile(r'\bapt-get\b|\bapt\s+(?:install|update|upgrade|dist-upgrade|build-dep)\b'
                     r'|(?:^|\s)--with-deps\b')
COMMAND_END = re.compile(r'&&|\|\||[;|\n]')
INLINE_OPTION = re.compile(r'-(?:o|option)[=\s]*["\']?\s*' + RETRY_NAME)
APT_CONF = re.compile(r'apt\.conf')  # apt.conf and apt.conf.d
# The value right after Acquire::Retries: apt reads it with strtol(value, 0),
# which also skips leading whitespace inside the quotes, so a sign, a 0x hex
# prefix and a leading-zero octal form all count. Each whitespace run is
# separated from the next by a required '=' or quote, so no two quantifiers
# share a run of blanks (a backtracking blow-up on a long one).
VALUE = re.compile(r'''\s*(?:=\s*)?(?:["'\\]+\s*)?([+-]?)(0[xX][0-9a-fA-F]+|0[0-7]*|[1-9][0-9]*)''')
IMAGE_NAME = re.compile(r'containerfile|dockerfile', re.IGNORECASE)
SKIP_DIRS = {'.git', '.devin-worktrees', 'node_modules', 'vendor'}
WORKFLOWS = '.github/workflows'
ACTIONS = '.github/actions'
# A stage start: FROM [--flag=value ...] image [AS name], nothing else. A line
# inside a RUN <<EOF heredoc such as Python's "from x import y" never fits
# this grammar, so it starts no stage (#1433); every real FROM still does,
# so heredoc text can never hide a later stage.
STAGE = re.compile(r'(?i)FROM(?:\s+--\S+)*\s+\S+(?:\s+AS\s+\S+)?\s*$')


def config_writes(body):
    """Positions where ``body`` sets ``Acquire::Retries`` persistently.

    An occurrence passed as ``apt-get -o Acquire::Retries=<n>`` retries only
    that one invocation, and merely echoing the setting (no ``apt.conf`` path
    in the same line or step) configures nothing; every other occurrence —
    like ``printf 'Acquire::Retries "5";' > /etc/apt/apt.conf.d/80retries`` —
    writes configuration that persists for the rest of the stage or job.
    """
    if not APT_CONF.search(body):
        return []
    inline = set()
    for match in INLINE_OPTION.finditer(body):
        inline.update(range(match.start(), match.end()))
    # A persistent write of zero retries configures nothing (#1433).
    return [match.start() for match in re.finditer(RETRY_NAME, body)
            if match.start() not in inline and not no_retries(body, match.end())]


def no_retries(body, pos):
    """Whether the Acquire::Retries value at ``pos`` asks for no retries
    (zero or negative, #1433). A value apt would not read as a number, or
    one only partly visible (concatenated or formatted), is left to apt."""
    value = VALUE.match(body, pos)
    if not value:
        return False
    # The match must be the whole value. A digit or letter right after it
    # is where strtol stops (`08` reads 0). An expansion or format (`0$N`,
    # `" 0%s"`), or more text after a closing quote (`" 0"5` reaches apt as
    # ` 05`), makes it a fragment whose full value this scan cannot know, so
    # it is not called zero.
    rest = body[value.end():]
    if rest[:1] in ('%', '$', '`'):
        return False
    closed = rest.lstrip('"\'')
    # A printf escape such as `\n` after the quote still ends the word.
    if len(closed) < len(rest) and closed and not (closed[0].isspace() or closed[0] in ';&|<>)\\'):
        return False
    digits = value.group(2)
    # Octal or decimal, digits read as base 10 are zero exactly when the value is.
    number = int(digits, 16) if digits[:2].lower() == '0x' else int(digits)
    return value.group(1) == '-' or number == 0


def covered(body, configured, match):
    """Whether the apt use at ``match`` in ``body`` runs with retries."""
    persistent = configured or bool(config_writes(body[:match.start()]))
    if match.group().lstrip().startswith('--'):
        return persistent  # --with-deps runs apt inside the driver; -o cannot reach it
    end = COMMAND_END.search(body, match.end())
    # A trailing shell comment is not part of the command.
    segment = re.split(r'\s#', body[match.start():end.start() if end else len(body)], maxsplit=1)[0]
    # The command line overrides the config files, and apt keeps the last -o
    # value for an option (#1433).
    options = list(INLINE_OPTION.finditer(segment))
    if options:
        return not no_retries(segment, options[-1].end())
    return persistent


def logical_lines(text):
    """(first line number, text) per instruction, continuations joined."""
    joined, start, current = [], None, ''
    for number, raw in enumerate(text.splitlines(), 1):
        line = raw.rstrip()
        if not line.strip() or line.lstrip().startswith('#'):
            continue  # comments are also allowed inside a continuation
        if start is None:
            start = number
        current = current + line[:-1] + ' ' if line.endswith('\\') else current + line
        if not line.endswith('\\'):
            joined.append((start, current))
            start, current = None, ''
    if start is not None:
        joined.append((start, current))
    return joined


def check_image_file(path, root):
    relative = path.relative_to(root).as_posix()
    findings, configured = [], False
    for number, line in logical_lines(path.read_text()):
        if STAGE.match(line.strip()):
            configured = False
        for match in APT_USE.finditer(line):
            if not covered(line, configured, match):
                findings.append((relative, number,
                                 'apt runs without %s configured earlier in the stage' % RETRY))
                break
        if config_writes(line):
            configured = True
    return findings


def check_workflow(path, root):
    relative = path.relative_to(root).as_posix()
    lines = path.read_text().splitlines()
    findings = []
    for name, first, last in jobs(lines) or composite_steps(lines):
        configured = False
        for start, body in steps(lines, first, last):
            code = '\n'.join('' if step_line.lstrip().startswith('#')
                             else re.split(r'\s#', step_line, maxsplit=1)[0]
                             for step_line in body.splitlines())
            for match in APT_USE.finditer(code):
                if not covered(code, configured, match):
                    findings.append((relative, start + 1 + code[:match.start()].count('\n'),
                                     'job %s runs apt without %s configured earlier in the job'
                                     % (name, RETRY)))
                    break
            if config_writes(code):
                configured = True
    return findings


def image_files(root):
    found = []
    for directory, subdirs, names in os.walk(root):
        subdirs[:] = [name for name in subdirs if name not in SKIP_DIRS]
        found.extend(Path(directory) / name for name in names if IMAGE_NAME.search(name))
    return sorted(found)


def ci_files(root):
    files = sorted((root / WORKFLOWS).glob('*.y*ml'))
    actions = root / ACTIONS
    if actions.is_dir():
        files += sorted(actions.glob('**/action.y*ml'))
    return [path for path in files if path.is_file()]


def check(root):
    root = Path(root)
    findings = []
    for path in image_files(root):
        findings.extend(check_image_file(path, root))
    for path in ci_files(root):
        findings.extend(check_workflow(path, root))
    return findings


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--root', type=Path, default=ROOT, help='repository root')
    args = parser.parse_args(argv)
    findings = check(args.root)
    for path, line, message in findings:
        print('%s:%d: %s' % (path, line, message))
    if findings:
        print('%d apt retry finding(s); see tools/check_apt_retries.py (issue #1392)' % len(findings),
              file=sys.stderr)
        return 1
    print('Every apt use in image builds and CI runs with Acquire::Retries')
    return 0


if __name__ == '__main__':
    sys.exit(main())
