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

How text is read (#1516): a workflow step's YAML is decoded first, then the
shell reads each value (tools/ci_text.py): commands are split at operators
outside quotes, a `#` that starts a word comments out the rest of its line,
and each command's words come from shlex. An option counts only as a real
option word of the apt command itself (`-o` then a word that starts with
`Acquire::Retries=`, or `-oAcquire::Retries=...`), never as text inside
another argument. Where the reading is ambiguous the check fails closed: a
YAML node outside the decoder's strict subset, or a command with an unclosed
quote, that mentions apt is covered only by a persistent configuration it
does not mention, and an option value with an expansion is not positive
unless its literal start already is. A configuration counts only by an
allowlist that fails closed (writes): printf or echo with literal text that
sets a positive Acquire::Retries, redirected once (`>` or `>>`) into an
apt.conf path or piped into `tee [-a] PATH`, as a simple top-level command
before any `&&`, `||`, group, reserved word, substitution or barrier such as
`exit` or `set -n` (it then persists), or earlier in the same `&&` chain as
the apt use, or in the script's last `&&` list. Anything else (a
here-document, a shell's -c script, a write in a group or after `||`, text
that names the path later) configures nothing, nor does an apt command's own
-o option in any spelling.

Standard library only; no network access. Exit status 1 lists every finding.
"""
import argparse
from collections import namedtuple
import os
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import ci_text  # noqa: E402
from check_docker_hub_refs import composite_steps, jobs, steps  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
RETRY = 'Acquire::Retries'
RETRY_NAME = '(?i:' + re.escape(RETRY) + r')(?![\w:])'  # not Acquire::Retries::Delay (#1433)
APT_USE = re.compile(r'\bapt-get\b|\bapt\s+(?:install|update|upgrade|dist-upgrade|build-dep)\b'
                     r'|(?:^|\s)--with-deps\b')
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
RUN = re.compile(r'(?i)^\s*RUN(?:\s+--\S+)*\s+')
STAGE = re.compile(r'(?i)FROM(?:\s+--\S+)*\s+\S+(?:\s+AS\s+\S+)?\s*$')


Write = namedtuple('Write', 'offset end path list position prefix segment')


def writes(script):
    """The apt config writes of the shell script that earn credit, by an
    allowlist that fails closed (#1516). A write is one pipeline of a
    top-level list, either `printf`/`echo` with literal arguments (no `$`
    or backtick) and exactly one standard output redirection (`>` or `>>`)
    to an apt.conf path, or such a printf/echo piped into `tee [-a] PATH`
    (after sudo or env) with no redirection but tee's own output to
    /dev/null, and the text sets a positive ``Acquire::Retries``. Each
    Write records whether it is in the unconditional prefix (prefix: it ran
    whenever anything after it runs) and its `&&` segment (ShellList
    segments: the later pipelines of its list with the same segment run only
    after it succeeded; None when nothing later can rely on it). Everything
    else (here-documents, shell -c scripts, conditional or grouped writes,
    several redirections) earns nothing."""
    lists, readable = ci_text.shell_lists(script)
    if not readable or not APT_CONF.search(script):
        return []
    prefix_lists = ci_text.unconditional_prefix(script)
    found = []
    for number, item in enumerate(lists):
        for position, pipeline in enumerate(item.pipelines):
            path = _write_path(pipeline)
            if path is not None:
                end = pipeline[-1].offset + len(pipeline[-1].text)
                segment = None if item.background else item.segments[position]
                found.append(Write(pipeline[0].offset, end, path, number, position,
                                   number < len(prefix_lists), segment))
    return found


def _literal_text(command):
    """The words of a printf/echo command with literal arguments, or None."""
    words = command.words
    if not words or words[0] not in ('printf', 'echo') or re.search(r'[$`]', command.text):
        return None
    return words


def _write_path(pipeline):
    """The apt.conf path a write pipeline (see writes) fills with a positive
    Acquire::Retries, or None."""
    words = _literal_text(pipeline[0])
    if words is None or len(pipeline) > 2:
        return None
    redirects = ci_text.redirect_targets(pipeline[0].text)
    text = ' '.join(word for word in words if not re.match(r'\d*[<>]|&>', word))
    if not any(not no_retries(text, match.end()) for match in re.finditer(RETRY_NAME, text)):
        return None
    if len(pipeline) == 1:
        if '<' in ' '.join(words) or len(redirects) != 1:
            return None
        descriptor, target = redirects[0]
        if descriptor == '1' and target and APT_CONF.search(target):
            # The target word follows the operator: only those two words
            # may be redirection text.
            return target
        return None
    if redirects:
        return None
    tee = ci_text.command_words(pipeline[1].words or [])
    if not tee or tee[0].rsplit('/', 1)[-1] != 'tee':
        return None
    arguments = [word for word in tee[1:] if word not in ('-a', '--append')]
    output = ci_text.redirect_targets(pipeline[1].text)
    if output not in ([], [('1', '/dev/null')]):
        return None
    arguments = [word for word in arguments if not re.match(r'\d*[<>]|&>', word) and word != '/dev/null'] \
        if output else arguments
    if len(arguments) != 1 or not APT_CONF.search(arguments[0]):
        return None
    return arguments[0]


def config_writes(body):
    """The writes (see writes) that persist for the rest of the stage or job:
    one in the unconditional prefix, or one in an `&&` chain that is the
    script's last list (a successful run ran all of it), with no later text
    naming its path (a truncation or another write may empty it)."""
    found = writes(body)
    if not found:
        return []
    last = len(ci_text.shell_lists(body)[0]) - 1
    final = ci_text.final_chain(body) is not None

    def whole_chain(write):
        # The script's last list, which every successful run runs whole.
        return final and write.list == last

    return [write.offset for write in found
            if (write.prefix or whole_chain(write)) and write.path not in body[write.end:]]


def _apt_command(words):
    """Whether a command's words run apt (its options are per-invocation)."""
    return any(not SCRIPT_WORD.search(word) and (re.search(r'\bapt-get\b', word) or re.search(r'\bapt$', word)
                                                  and position + 1 < len(words) and APT_VERBS.match(words[position + 1]))
               for position, word in enumerate(words))


def no_retries(body, pos):
    """Whether the Acquire::Retries value at ``pos`` asks for no retries
    (zero or negative, #1433). A value apt would not read as a number is
    left to apt. A value that starts with a zero counts as zero even when a
    format, an expansion or more text follows (`" 0%s"`): this scan cannot
    prove it positive, so it does not call it a retry configuration."""
    value = VALUE.match(body, pos)
    return bool(value) and _zero(value.group(1), value.group(2))


def _zero(sign, digits):
    """Whether strtol's reading of [sign]digits asks for no retries."""
    # Octal or decimal, digits read as base 10 are zero exactly when the value is.
    number = int(digits, 16) if digits[:2].lower() == '0x' else int(digits)
    return sign == '-' or number == 0


STRTOL = re.compile(r'\s*([+-]?)(0[xX][0-9a-fA-F]+|0[0-7]*|[1-9][0-9]*)')
APT_VERBS = re.compile(r'(?:install|update|upgrade|dist-upgrade|build-dep)\b')
# A word holding more than one shell word: a script (`sh -c "apt-get ..."`).
SCRIPT_WORD = re.compile(r'[\s;&|()`]')


def apt_uses(script, depth=0):
    """(offset, kind, words after the apt word, command text) per apt use in
    the shell script, in order. kind is 'apt' (apt-get or apt <verb>),
    'deps' (an install --with-deps) or 'unknown': a command with an apt use
    whose words cannot be read (an unclosed quote). Only real words count:
    the script is split into commands and words by ci_text.shell_script
    (shlex), so text inside another argument (`-o 'Foo=x; -o
    Acquire::Retries=3'`) or after a comment is never an option (#1516). A
    word that is itself a script (`sh -c "apt-get ..."`, `"$(apt-get ...)"`)
    and a here-document body that mentions apt are read as scripts too, so
    no apt use hides in them."""
    parsed = ci_text.shell_script(script)
    for command in parsed.commands:
        if command.words is None:
            if APT_USE.search(command.text):
                yield command.offset, 'unknown', [], command.text
            continue
        words = command.words
        for position, word in enumerate(words):
            if SCRIPT_WORD.search(word):
                if depth < 4 and APT_USE.search(word):
                    for _, kind, rest, text in apt_uses(word, depth + 1):
                        yield command.offset, kind, rest, text
                continue
            if re.match(r'--with-deps\b', word):
                yield command.offset, 'deps', [], command.text
            elif re.search(r'\bapt-get\b', word) or (re.search(r'\bapt$', word) and position + 1 < len(words)
                                                    and APT_VERBS.match(words[position + 1])):
                yield command.offset, 'apt', words[position + 1:], command.text
    for command in parsed.commands:
        if depth < 4:
            for body in command.substitutions:
                if APT_USE.search(body):
                    for _, kind, rest, text in apt_uses(body, depth + 1):
                        yield command.offset, kind, rest, text
    for offset, body in parsed.bodies:
        if depth < 4 and APT_USE.search(body):
            for _, kind, rest, text in apt_uses(body, depth + 1):
                yield offset, kind, rest, text


def last_retries(words):
    """The value of the last `-o Acquire::Retries=<n>` option among an apt
    command's words (apt keeps the last value, #1433), '' for the name
    without a value, or None when no option names it. Only an option word
    counts: `-o` or `--option` followed by the setting word, or the setting
    attached (`-oAcquire::Retries=3`, `--option=...`), also at the end of
    grouped short options (`-qo Acquire::Retries=0`). An option whose name
    only matches after trimming blanks may be the setting: it counts as an
    unreadable value."""
    value, index = None, 0
    while index < len(words):
        word = words[index]
        index += 1
        if word in ('-o', '--option'):
            if index == len(words):
                break
            setting = words[index]
            index += 1
        elif word.startswith('--option='):
            setting = word[len('--option='):]
        elif word.startswith('-') and not word.startswith('--') and len(word) > 1:
            # Grouped short options (`-qo Acquire::Retries=0`): apt reads
            # them left to right, and an option that takes a value (-o, -c,
            # -t) takes the rest of the word or else the next word.
            setting = None
            for position, letter in enumerate(word[1:], 1):
                if letter in 'oct':
                    attached = word[position + 1:]
                    if not attached and index < len(words):
                        attached = words[index]
                        index += 1
                    if letter == 'o':
                        setting = attached.removeprefix('=')
                    break
            if setting is None:
                continue
        else:
            continue
        name, equals, rest = setting.partition('=')
        if name.lower() == RETRY.lower():
            value = rest if equals else ''
        elif name.strip().lower() == RETRY.lower():
            value = ''
    return value


def positive(value):
    """Whether apt reads the option value as one or more retries (strtol
    with base 0: a sign, a 0x prefix and a leading-zero octal form count).
    A value with an expansion (`$N`, a backtick) is unknown unless its
    literal start is already a positive decimal (`5$N`); unknown is not
    positive."""
    expansion = re.search(r'[$`]', value)
    if expansion:
        return bool(re.match(r'\s*\+?[1-9]', value[:expansion.start()]))
    match = STRTOL.match(value)
    return bool(match) and not _zero(match.group(1), match.group(2))


def first_uncovered(script, configured):
    """Offset in script of the first apt use that runs without retries, or
    None. A use is covered by the last `-o Acquire::Retries` option of its
    own command (the command line overrides the config files) or, without
    one, by a persistent configuration: configured (an earlier instruction,
    step or line) or a write (writes) that ran before the command.
    --with-deps runs apt inside the Playwright driver, which no -o reaches.
    A command whose words cannot be read is covered only by a persistent
    configuration it does not mention (fail closed)."""
    found = writes(script)
    lists = ci_text.shell_lists(script)[0]
    place = {command.offset: (number, position) for number, item in enumerate(lists)
             for position, pipeline in enumerate(item.pipelines) for command in pipeline}
    for offset, kind, rest, text in apt_uses(script):
        where = place.get(offset)
        # A write covers a later apt use when it ran before it on every
        # path: in the unconditional prefix, or earlier in the same `&&`
        # chain; and no text in between names its path.
        persistent = configured or any(
            write.offset < offset and write.path not in script[write.end:offset]
            and (write.prefix or write.segment is not None and where is not None and where[0] == write.list
                 and where[1] > write.position and lists[where[0]].segments[where[1]] == write.segment)
            for write in found)
        if kind == 'deps':
            covered = persistent
        elif kind == 'unknown':
            covered = persistent and not re.search(RETRY_NAME, text)
        else:
            value = last_retries(rest)
            covered = persistent if value is None else positive(value)
        if not covered:
            return offset
    return None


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
        # A RUN instruction's shell text starts after its flags.
        script = RUN.sub('', line, count=1)
        if APT_USE.search(script) and first_uncovered(script, configured) is not None:
            findings.append((relative, number,
                             'apt runs without %s configured earlier in the stage' % RETRY))
        if config_writes(script):
            configured = True
    return findings


def check_workflow(path, root):
    """Each step's YAML is decoded first (ci_text.decode_yaml), so the shell
    reads a value as the runner passes it: a block scalar keeps its `#`
    text for the shell's own comment rules, and a quote of YAML's never
    reaches the shell. A node the decoder cannot read with certainty that
    mentions apt is a finding unless a persistent configuration it does not
    override covers the job (fail closed)."""
    relative = path.relative_to(root).as_posix()
    lines = path.read_text().splitlines()
    findings = []
    for name, first, last in jobs(lines) or composite_steps(lines):
        configured = False
        for start, body in steps(lines, first, last):
            written = False  # a config write in an earlier value of this step
            for node in ci_text.decode_yaml(body.splitlines()):
                where = None
                if node.value is None:
                    raw = '\n'.join(node.raw)
                    persistent = configured or written
                    if APT_USE.search(raw) and not (persistent and not re.search(RETRY_NAME, raw)):
                        where = node.line
                elif APT_USE.search(node.value):
                    offset = first_uncovered(node.value, configured or written)
                    if offset is not None:
                        where = min(node.value_line + node.value[:offset].count('\n'), node.end)
                if where is not None:
                    findings.append((relative, start + 1 + where,
                                     'job %s runs apt without %s configured earlier in the job' % (name, RETRY)))
                    break
                # Each value is its own shell text: only its executable
                # writes configure this step's later values and the job's
                # later steps.
                if node.value is not None and config_writes(node.value):
                    written = True
            configured = configured or written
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
