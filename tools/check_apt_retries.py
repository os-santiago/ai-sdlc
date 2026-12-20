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
allowlist that fails closed (writes): printf (no option, one literal format
with no `%` but `%%`) or echo (no option, no backslash) whose exact emitted
bytes (emitted) are `Name "value";` statements setting a positive
Acquire::Retries, redirected once (`>` or `>>`) into an apt.conf path or
piped into `tee [-a] PATH`, as a simple top-level command before any `&&`,
`||`, group, reserved word, substitution or builtin outside a small safe set
(it then persists), or earlier in the same `&&` chain as the apt use, or in
the script's last `&&` list; in a workflow, only in a step's own `run:`
value, in a step without `if:` or `continue-on-error:`, and only when the
file names no `shell:` (a step's, or defaults.run.shell, block or flow)
but bash or sh. The target must be a file apt loads (target):
/etc/apt/apt.conf or /etc/apt/apt.conf.d/NAME with a name apt reads, as an
absolute path. apt loads the parts in lexical order, then the main file, and
the last value wins, so a parts file earns nothing when anything run before
it in the stage or job mentions the main file or a later part (shadowed).
Credit persists per path across steps and RUN instructions until any later
text, the apt command's own redirections included, mentions the path, its
file name, apt.conf or /etc/apt (disturbs). Anything else (a here-document,
a shell's -c script, a write in a group or after `||`) configures nothing,
nor does an apt command's own -o option in any spelling.

Known gap (#1516, accepted as a follow-up): a removal that never names
apt.conf or /etc/apt, such as `cd /etc && rm -rf apt` or a glob, does not
end the credit; test_known_gap_removal_without_naming_the_path pins the
current result. Files the base image already holds are not modelled.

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


# printf escapes whose bytes this scan knows; any other one fails closed.
_PRINTF_ESCAPES = {'n': '\n', 't': '\t', '\\': '\\', '"': '"', "'": "'"}
# One apt.conf statement this scan reads with certainty: `Name "value";`.
# Only C whitespace separates (#1516 round 15): apt does not skip a no-break space.
C_SPACE = ' \t\n\v\f\r'
_STATEMENT = re.compile(r'[ \t\n\v\f\r]*([A-Za-z0-9_:-]+)[ \t]+"([^"\\{}\n]*)"[ \t]*;')


def emitted(command):
    """The exact bytes a printf or echo command writes to standard output,
    or None when this scan cannot know them (#1516 round 10): printf with
    no option and exactly one literal argument, its format, holding no `%`
    but `%%` and only the escapes \\n, \\t, \\\\, \\" and \\'; echo with no
    option (no argument starts with `-`) and no backslash (sh's echo reads
    escapes, bash's does not). No `$` or backtick anywhere. The command's
    redirections (Command.redirections) are not its arguments."""
    words = command.words
    if not words or words[0] not in ('printf', 'echo') or re.search(r'[$`]', command.text):
        return None
    arguments = words[1:]
    if any(word.startswith('-') for word in arguments):
        return None
    if words[0] == 'echo':
        return None if any('\\' in word for word in arguments) else ' '.join(arguments) + '\n'
    if len(arguments) != 1:
        return None
    out, text, position = [], arguments[0], 0
    while position < len(text):
        char = text[position]
        if char == '%':
            if text[position + 1:position + 2] != '%':
                return None
            out.append('%')
            position += 2
        elif char == '\\':
            escape = _PRINTF_ESCAPES.get(text[position + 1:position + 2])
            if escape is None:
                return None
            out.append(escape)
            position += 2
        else:
            out.append(char)
            position += 1
    return ''.join(out)


def sets_retries(text):
    """Whether apt.conf text, read whole, sets Acquire::Retries to a positive
    value (positive): the text is only `Name "value";` statements (no scope,
    directive or comment), at least one sets Acquire::Retries (names are
    case-insensitive), and every one that does is positive."""
    values, position = [], 0
    while position < len(text):
        statement = _STATEMENT.match(text, position)
        if not statement:
            if text[position:].strip(C_SPACE):
                return False
            break
        if statement[1].lower() == RETRY.lower():
            values.append(statement[2])
        position = statement.end()
    return bool(values) and all(positive(value) for value in values)


def _write_path(pipeline):
    """The apt.conf path a write pipeline (see writes) fills with a positive
    Acquire::Retries, or None: the emitted bytes (emitted) must set it
    (sets_retries)."""
    if len(pipeline) > 2:
        return None
    text = emitted(pipeline[0])
    if text is None or not sets_retries(text):
        return None
    redirects = pipeline[0].redirections
    if len(pipeline) == 1:
        # Exactly one redirection: standard output into the file.
        if len(redirects) != 1:
            return None
        descriptor, operator, target = redirects[0]
        if descriptor == '1' and operator in ('>', '>>', '>|') and target and APT_CONF.search(target):
            return target
        return None
    if redirects:
        return None
    tee = ci_text.command_words(pipeline[1].words or [])
    if not tee or tee[0].rsplit('/', 1)[-1] != 'tee':
        return None
    arguments = [word for word in tee[1:] if word not in ('-a', '--append')]
    # tee may only send its own standard output to /dev/null.
    if pipeline[1].redirections not in ((), (('1', '>', '/dev/null'),)):
        return None
    if len(arguments) != 1 or arguments[0].startswith('-') or not APT_CONF.search(arguments[0]):
        return None
    return arguments[0]


def disturbs(text, path):
    """Whether text may change or remove the config file at path, read as
    any mention (#1516 round 10): the path, its file name, any apt.conf
    name or /etc/apt. A redirect, truncation, tee, rm, mv, cp or sed -i of
    the file names one of them; a later mention invalidates earlier credit."""
    name = path.rstrip('/').rsplit('/', 1)[-1]
    return path in text or (name and name in text) or bool(APT_CONF.search(text)) or '/etc/apt' in text


MAIN_FILE = '/etc/apt/apt.conf'
PARTS = '/etc/apt/apt.conf.d/'
# A mention of apt's configuration: one shell word naming apt.conf or /etc/apt.
_MENTION = re.compile(r'[^\s;&|()<>]*(?:apt\.conf|/etc/apt)[^\s;&|()<>]*')


def _part_name(name):
    """Whether apt loads a file of this name from its parts directory: only
    [A-Za-z0-9_.-], not starting with a dot (apt skips `.hidden.conf` and
    `.conf`, #1516 round 12), and no extension or `.conf`."""
    return (bool(re.fullmatch(r'[A-Za-z0-9_-][A-Za-z0-9_.-]*', name))
            and ('.' not in name or name.endswith('.conf')))


def target(path):
    """Whether a write to path reaches a file apt loads, read strictly
    (#1516 round 11): /etc/apt/apt.conf, or /etc/apt/apt.conf.d/NAME with a
    name apt loads (_part_name: `80retry.bak` is ignored). A relative path
    (`./apt.conf`) depends on the directory: it earns nothing."""
    return path == MAIN_FILE or path.startswith(PARTS) and _part_name(path[len(PARTS):])


def masked(script):
    """script with each write of positive retries (writes, wherever it
    goes, run or not) blanked: such a write can only leave a positive value,
    so it never overrides one (see shadowed)."""
    for write in writes(script):
        script = script[:write.offset] + ' ' * (write.end - write.offset) + script[write.end:]
    return script


def shadowed(history, path):
    """Whether text run before a write to path (history, masked) may leave a
    configuration apt loads after path, so its value wins (#1516 round 11).
    apt loads the parts directory in lexical order, then /etc/apt/apt.conf;
    the last value wins. A write to the main file is never shadowed. For a
    parts file, every earlier mention must name a parts file apt ignores or
    loads first (by name, bytewise); a mention of the main file, a later
    part, the directory itself, a relative or dynamic name, or any other
    word naming apt.conf or /etc/apt shadows it (fail closed). The base
    image's own files are not modelled."""
    if path == MAIN_FILE:
        return False
    name = path[len(PARTS):]
    for word in _MENTION.findall(history):
        word = re.sub(r'[\'"\\]', '', word)
        other = word[len(PARTS):] if word.startswith(PARTS) else None
        if other is None or not other or re.search(r'[/$`*?\[{]', other):
            return True
        if _part_name(other) and other.encode() > name.encode():
            return True
    return False


def config_writes(body):
    """The writes (see writes) that persist for the rest of the stage or job:
    one in the unconditional prefix, or one in an `&&` chain that is the
    script's last list (a successful run ran all of it), with no later text
    that disturbs its path, to a path apt loads (target)."""
    found = writes(body)
    if not found:
        return []
    last = len(ci_text.shell_lists(body)[0]) - 1
    final = ci_text.final_chain(body) is not None

    def whole_chain(write):
        # The script's last list, which every successful run runs whole.
        return final and write.list == last

    return [write for write in found if target(write.path)
            and (write.prefix or whole_chain(write)) and not disturbs(body[write.end:], write.path)]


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
    command's words (apt keeps the last value, #1433), '' when the command
    cannot be read with certainty, or None when no option names it.

    An option word counts in these spellings only: `-o SETTING`,
    `-oSETTING`, `-o=SETTING`, `--option SETTING` and `--option=SETTING`
    (apt matches long option names case-insensitively, so `--Option` and
    `--OPTION` too, #1516 round 16), also at the end of grouped short
    options (`-qo Acquire::Retries=0`). apt drops one leading `=` only from
    an attached suffix (`-o=X`, `-qo=X`); a separate word keeps it, so a
    separate setting that starts with `=` and mentions retries gives ''
    (#1516 round 17). Setting names compare
    case-insensitively. Fail closed: a word that mentions `retries` (any
    case) in any other place, such as an abbreviated or unknown option, or
    a config file option (`-c`, `--config-file`) that may set it, gives ''
    (not provably positive); so does a setting whose name matches only
    after trimming blanks."""
    value, index, unread = None, 0, False
    while index < len(words):
        word = words[index]
        index += 1
        lower = word.lower()
        setting = None
        separate = False
        if lower in ('-o', '--option'):
            if index == len(words):
                break
            setting, separate = words[index], True
            index += 1
        elif lower.startswith('--option='):
            setting = word[len('--option='):]
        elif lower in ('-c', '--config-file') or lower.startswith('--config-file='):
            unread = True
            index += lower in ('-c', '--config-file')
            continue
        elif word.startswith('-') and not word.startswith('--') and len(word) > 1:
            # Grouped short options (`-qo Acquire::Retries=0`): apt reads
            # them left to right, and an option that takes a value (-o, -c,
            # -t) takes the rest of the word or else the next word.
            for position, letter in enumerate(word[1:], 1):
                if letter in 'oct':
                    attached = word[position + 1:]
                    if attached:
                        # apt drops one `=` from an attached suffix only
                        # (`-o=X`, `-qo=X`), never from a separate word.
                        attached = attached.removeprefix('=')
                    elif index < len(words):
                        attached, separate = words[index], True
                        index += 1
                    if letter == 'o':
                        setting = attached
                    elif letter == 'c':
                        unread = True
                    break
            if setting is None:
                if 'retries' in lower:
                    unread = True
                continue
        else:
            if 'retries' in lower:
                unread = True  # a mention this scan does not read
            continue
        if separate and setting.startswith('=') and 'retries' in setting.lower():
            unread = True  # `-o =Acquire::Retries=5`: apt keeps the `=` (#1516 round 17)
            continue
        name, equals, rest = setting.partition('=')
        if name.lower() == RETRY.lower():
            value = rest if equals else ''
        elif name.strip().lower() == RETRY.lower():
            value = ''
    return '' if unread else value


def positive(value):
    """Whether apt surely reads the value as one or more retries, read
    conservatively (#1516 round 15): only a plain decimal literal, with no
    sign, no leading zero and no whitespace or expansion, from 1 to
    2147483647. apt converts with strtol(value, 0) into a C int, so a
    larger number wraps (4294967296 reads as 0), and C skips only C
    whitespace (a no-break space stops it); a sign, a 0x or octal form, an
    expansion or blanks are refused rather than modelled (fail closed)."""
    return bool(re.fullmatch(r'[1-9][0-9]{0,9}', value)) and int(value) <= 2147483647


def first_uncovered(script, credited, history=''):
    """Offset in script of the first apt use that runs without retries, or
    None. A use is covered by the last `-o Acquire::Retries` option of its
    own command (the command line overrides the config files) or, without
    one, by a persistent configuration: a path in credited (written by an
    earlier instruction, step or line) that no text of script up to the end
    of the command's pipeline disturbs (the command's own redirections run
    before it; in a group, up to the end of its list), or a write (writes) to a path apt loads (target) that ran
    before the command, with nothing in between disturbing it and nothing
    run before it (history, then the script) shadowing it.
    --with-deps runs apt inside the Playwright driver, which no -o reaches.
    A command whose words cannot be read is covered only by a persistent
    configuration it does not mention (fail closed)."""
    found = [write for write in writes(script) if target(write.path)]
    blank = masked(script)
    lists = ci_text.shell_lists(script)[0]
    place, ends = {}, {}
    for number, item in enumerate(lists):
        whole = max(command.offset + len(command.text) for pipeline in item.pipelines for command in pipeline)
        for position, pipeline in enumerate(item.pipelines):
            # What runs before or beside the command: its pipeline, or, in
            # a group or compound command (whose redirections follow it),
            # the rest of its list.
            end = whole if item.segments[position] is None else pipeline[-1].offset + len(pipeline[-1].text)
            for command in pipeline:
                place[command.offset], ends[command.offset] = (number, position), end
    for offset, kind, rest, text in apt_uses(script):
        where = place.get(offset)
        end = ends.get(offset, len(script))
        # A write covers a later apt use when it ran before it on every
        # path: in the unconditional prefix, or earlier in the same `&&`
        # chain; and no text in between names its path.
        # APT_CONFIG names one more config file apt reads after its own:
        # any mention in the stage, job or workflow ends all file credit.
        overridden = 'APT_CONFIG' in history or 'APT_CONFIG' in script
        persistent = not overridden and any(not disturbs(script[:end], path) for path in credited) or not overridden and any(
            write.offset < offset and not disturbs(script[write.end:end], write.path)
            and not shadowed(history + blank[:write.offset], write.path)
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
    findings, credited, history = [], set(), ''
    for number, line in logical_lines(path.read_text()):
        if STAGE.match(line.strip()):
            credited, history = set(), ''
        # A RUN instruction's shell text starts after its flags.
        run = RUN.match(line)
        script = line[run.end():] if run else line
        if APT_USE.search(script) and first_uncovered(script, credited, history) is not None:
            findings.append((relative, number,
                             'apt runs without %s configured earlier in the stage' % RETRY))
        # Any instruction that disturbs a credited path (COPY, RUN, ...)
        # ends its credit; only a RUN instruction's writes earn it, when
        # nothing earlier in the stage shadows them.
        credited = {path for path in credited if not disturbs(line, path)}
        if run:
            blank = masked(script)
            credited.update(write.path for write in config_writes(script)
                            if not shadowed(history + blank[:write.offset], write.path))
        history += (masked(script) if run else line) + '\n'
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
    # A `shell:` anywhere (a step, or defaults.run.shell of a job or the
    # workflow, block or flow style) other than bash or sh: no `run:` value
    # of the file earns credit (ci_text.posix_shells).
    posix = ci_text.posix_shells(lines)
    for name, first, last in jobs(lines) or composite_steps(lines):
        # paths written earlier in the job, still intact; the history starts
        # with the file's APT_CONFIG mention, if any (a workflow env:).
        credited, history = set(), 'APT_CONFIG\n' if any('APT_CONFIG' in line for line in lines) else ''
        for start, body in steps(lines, first, last):
            nodes = ci_text.decode_yaml(body.splitlines())
            # A step with `if:` may be skipped, one with continue-on-error
            # may fail on: its writes earn no credit (#1516 round 11).
            certain = posix and not any(node.path == ('-',) and node.key in ('if', 'continue-on-error')
                                        for node in nodes)
            for node in nodes:
                where = None
                text = '\n'.join(node.raw) if node.value is None else node.value
                if node.value is None:
                    persistent = any(not disturbs(text, path) for path in credited)
                    if APT_USE.search(text) and not (persistent and not re.search(RETRY_NAME, text)):
                        where = node.line
                elif APT_USE.search(node.value):
                    offset = first_uncovered(node.value, credited, history)
                    if offset is not None:
                        where = min(node.value_line + node.value[:offset].count('\n'), node.end)
                if where is not None:
                    findings.append((relative, start + 1 + where,
                                     'job %s runs apt without %s configured earlier in the job' % (name, RETRY)))
                    break
                # Any value that disturbs a credited path ends its credit.
                # Only a step's own `run:` value runs (#1516 round 10): a
                # write in `name:`, `env:` or `with:` earns nothing.
                credited = {path for path in credited if not disturbs(text, path)}
                own_run = node.value is not None and node.key == 'run' and node.path == ('-',)
                if own_run and certain:
                    blank = masked(node.value)
                    credited.update(write.path for write in config_writes(node.value)
                                    if not shadowed(history + blank[:write.offset], write.path))
                history += (masked(node.value) if own_run else text) + '\n'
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
