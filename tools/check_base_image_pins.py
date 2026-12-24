#!/usr/bin/env python3
r"""Require every Containerfile/Dockerfile base image to be pinned as tag@digest (issue #1699).

Dependabot keeps base images current by comparing the pinned tag with the
newer tags of the same repository. A digest-only pin has no tag, so Dependabot
compares it with ``:latest``: #1690 proposed replacing Playwright
``v1.65.2-noble`` with the stale ``latest`` (``v1.46.0-jammy``), a downgrade
that also broke the hash-checked pip install. A tag-only pin is not
reproducible, and ``latest`` drifts by design. So each base image must read

    [registry/]repository:tag@sha256:<64 hex>

with a tag other than ``latest``. Dependabot then refreshes tag and digest
together, and a rebuild of the same tag is a digest-only update.

What is read (the grammar of tools/check_distroless.py, whose helpers this
reuses): each ``FROM`` instruction after joining continuations, with the
file's escape directive. ``FROM`` names a literal image, an earlier stage
(``AS name``, ASCII lower case, referenced exactly), ``scratch``, or a single ``$VAR``/``${VAR}``
whose global ``ARG`` declares one literal default; that default is checked
as the image. ``COPY --from=`` and ``RUN --mount=...,from=`` pull an image
too unless they name an earlier stage (or its index), so the same pin applies
to them. Anything else is refused as an unsupported expression rather than
expanded (fail closed). An independent backstop also reports any physical
line that starts like ``FROM`` with a reference carrying a digest but no
tag, whatever the logical parsing decided.

Stage aliases need more care than findings. check_distroless reads heredoc
bodies as instructions, which only costs it a false positive, but here a
``FROM x AS name`` line in text the builder does not read as an instruction
would register ``name`` and let a later ``FROM name`` (an unpinned image pull)
pass. The same happens after a line ending in a doubled escape, which podman
continues and BuildKit does not. So any instruction containing ``<<`` (a
heredoc opener) and any line ending in a doubled escape is refused, and no
alias declared after it is trusted: later stage references are checked as
images. For the same reason a line holding any whitespace or line break
other than space, tab and newline (U+00A0, U+2003, \v, \f, \x85, U+2028, a
lone \r, ...) is refused and no alias in that file is trusted: BuildKit and
podman read such a character as part of a word or of the same line, while
Python's splitlines() and \s would split there. Stage names are matched
case-sensitively by podman and case-insensitively by BuildKit, so an alias
must be ASCII lower case ([a-z][a-z0-9_.-]*) and a reference must equal it
exactly; any other alias is refused and freezes the alias set the same way.

Exceptions live in .github/base-image-pin-allowlist.txt, one per line:
``<file>:<image expression>  # reason``. An entry that no longer matches a
finding is itself an error, so the list stays exact.

Checked files: every ``Containerfile*``/``Dockerfile*`` (and
``*.containerfile``/``*.dockerfile``) in the repository outside .git and
node_modules. Standard library only; no network access. Exit status 1 lists
every finding.
"""
import argparse
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
from check_distroless import LITERAL, STAGE, VARIABLE, defaults, escape_character, instructions  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
ALLOWLIST = Path('.github/base-image-pin-allowlist.txt')
SKIPPED_DIRECTORIES = {'.git', 'node_modules'}

# The distribution reference grammar (registry host, repository path
# components, tag), restricted to the one shape this repository accepts.
_COMPONENT = r'[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*'
_HOST = r'(?:[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)*(?::[0-9]+)?/)'
PINNED = re.compile(r'(?P<name>%s?%s(?:/%s)*):(?P<tag>[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})@sha256:[0-9a-f]{64}'
                    % (_HOST, _COMPONENT, _COMPONENT))
DIGEST = re.compile(r'@sha256:[0-9a-f]{64}$')
PHYSICAL_STAGE = re.compile(r'(?i)\s*FROM(?:\s+--\S+)*\s+(\S+)')
UNSUPPORTED = 'unsupported FROM expression; use a literal image or a single ${VAR} with one literal global ARG default'
UNSUPPORTED_SOURCE = 'unsupported --from/--mount source; name an earlier stage or a literal pinned image'
FIX = '; pin it as <image>:<tag>@sha256:<digest> (issue #1699)'


def has_tag(reference):
    """Whether the name part of a reference (before any @digest) ends in :tag."""
    name = reference.split('@', 1)[0]
    return ':' in name.rsplit('/', 1)[-1]


def problem(image):
    """Why a base image reference is not an acceptable pin, or None."""
    match = PINNED.fullmatch(image)
    if match:
        if match['tag'] == 'latest':
            return '%s uses the latest tag, which drifts and hides version changes from Dependabot%s' % (image, FIX)
        return None
    if DIGEST.search(image) and not has_tag(image):
        return ('%s is pinned by digest only; Dependabot compares a digest-only base image with :latest '
                'and can propose a downgrade%s' % (image, FIX))
    if not DIGEST.search(image):
        return '%s has no @sha256 digest, so the build is not reproducible%s' % (image, FIX)
    return '%s is not a valid <image>:<tag>@sha256:<digest> reference%s' % (image, FIX)


HEREDOC = 'heredoc instruction; its body is not read here and could declare a stage alias (refused, issue #1699)'
DOUBLE_ESCAPE = ('line ends in a doubled escape; podman continues the line and BuildKit does not, so the '
                 'stages are uncertain (refused, issue #1699)')
UNUSUAL_SPACE = ('holds U+%04X, whitespace or a line break other than space, tab and newline; Python and the '
                 'builders split it differently, so the stages are uncertain (refused, issue #1699)')
# podman matches stage names case-sensitively and BuildKit case-insensitively
# (BuildKit and Python also fold U+212A to k), so only an ASCII lower-case alias
# resolves the same way in both, and a reference must equal it exactly.
ALIAS = re.compile(r'[a-z][a-z0-9_.-]*')
ALIAS_REFUSED = ('stage name %s is not ASCII lower case ([a-z][a-z0-9_.-]*); podman matches stage names '
                 'case-sensitively and BuildKit does not, so the stages are uncertain (refused, issue #1699)')
SOURCE_FLAG = re.compile(r'(?i)\s*(COPY|ADD|RUN)\s')


def _stage_source(value, stages, stage_count):
    """For a --from value: None when it names an earlier stage, else (image or None when refused)."""
    if value in stages or (value.isdigit() and int(value) < stage_count - 1):
        return None
    if not LITERAL.fullmatch(value):  # no expansion, quote or escape; not empty
        return (None,)
    return (value,)


def _sources(line, stages, stage_count):
    """(expression, image or None) for each COPY --from / RUN --mount from= that names no earlier stage."""
    words = line.split()
    for word in words[1:]:
        if not word.startswith('--'):
            break
        flag, eq, value = word.partition('=')
        flag = flag.lower()
        if flag == '--from':
            values = [value] if eq else ['']
        elif flag == '--mount':
            if '"' in value or "'" in value:
                if 'from' in value.lower():
                    yield word, None
                continue
            values = [field.partition('=')[2] for field in value.split(',')
                      if field.partition('=')[0].strip().lower() == 'from']
        else:
            continue
        for item in values:
            source = _stage_source(item, stages, stage_count)
            if source is not None:
                yield word, source[0]


def bases(text):
    """(line, expression, image, ARG name or None, refusal or None) for each
    image a build pulls by name, as BuildKit reads it: every FROM that names no
    earlier stage, and every COPY --from / RUN --mount from= that names no
    earlier stage. ``image`` is the literal image or the ARG default it expands
    to, or None when the instruction is refused, with ``refusal`` saying why.

    Heredoc bodies and doubled-escape line endings are not modelled, and text
    there could declare a stage alias that hides a real image pull. Such input
    is refused, and from that point no alias is trusted any more: later stage
    references are checked as images (fail closed)."""
    # BuildKit and podman end a line only at \n and split words only at ASCII
    # blanks; Python's splitlines() and \s also break at \v, \f, \x1c-\x1e,
    # \x85, U+2028/9 or a lone \r, and treat U+00A0, U+2003 and the like as
    # spaces. Any such character makes this reading diverge: refuse it, and
    # trust no alias anywhere in the file.
    unusual = []
    for number, raw in enumerate(text.lstrip('\ufeff').split('\n'), 1):
        raw = raw[:-1] if raw.endswith('\r') else raw
        odd = next((c for c in raw if c.isspace() and c not in ' \t'), None)
        if odd is not None:
            unusual.append(number)
            yield number, raw.strip(), None, None, UNUSUAL_SPACE % ord(odd)
    lines = text.lstrip('\ufeff').splitlines()
    escape = escape_character(lines)
    doubled = [number for number, raw in enumerate(lines, 1) if raw.rstrip().endswith(escape * 2)]
    for number in doubled:
        yield number, lines[number - 1].strip(), None, None, DOUBLE_ESCAPE
    arguments, stages, global_scope, stage_count = {}, {'scratch'}, True, 0
    frozen = bool(unusual)
    for start, line in instructions(lines, escape):
        if doubled and start > doubled[0]:
            frozen = True
        if '<<' in line and not line.lstrip().startswith('#'):
            yield start, line.strip(), None, None, HEREDOC
            frozen = True
            continue
        stage = STAGE.fullmatch(line.strip())
        if stage:
            global_scope = False
            stage_count += 1
            image = stage[1]
            alias = re.search(r'(?i)\s+AS\s+(\S+)$', line.strip())
            variable = VARIABLE.fullmatch(image)
            if variable:
                name = variable[1] or variable[2]
                value = arguments.get(name)
                yield start, image, value, name, None if value else UNSUPPORTED
            elif escape in image or not LITERAL.fullmatch(image):
                yield start, image, None, None, UNSUPPORTED
            elif image not in stages:
                yield start, image, image, None, None
            if alias and not ALIAS.fullmatch(alias[1]):
                yield start, 'AS ' + alias[1], None, None, ALIAS_REFUSED % alias[1]
                frozen = True
            elif alias and not frozen:
                stages.add(alias[1])
        elif re.match(r'(?i)\s*FROM(?:\s|$)', line):
            # Whitespace or quoting inside the expression defeats the one-word grammar.
            global_scope = False
            stage_count += 1
            yield start, line.strip()[4:].strip(), None, None, UNSUPPORTED
        elif re.match(r'(?i)\s*ARG\s', line) and global_scope:
            try:
                for name, value, literal in defaults(line.split(None, 1)[1], escape):
                    # A second declaration, or one that is not a plain literal, makes the default uncertain.
                    arguments[name] = value if literal and value and name not in arguments else None
            except ValueError:
                # An unterminated quote could hide a default. Fail closed.
                yield start, line.strip(), None, None, UNSUPPORTED
        elif SOURCE_FLAG.match(line):
            for expression, image in _sources(line.strip(), stages, stage_count):
                yield start, expression, image, None, None if image else UNSUPPORTED_SOURCE


def _logical(text):
    """(line, expression, message) for each unacceptable image reference."""
    for start, expression, image, argument, refusal in bases(text):
        if image is None:
            yield start, expression, refusal
            continue
        reason = problem(image)
        if reason:
            yield start, expression, reason + (' (default of ARG %s)' % argument if argument else '')


def findings(text):
    """(line, expression, message): logical findings plus the physical-line backstop."""
    reported = set()
    for number, expression, message in _logical(text):
        reported.add(number)
        yield number, expression, message
    for number, raw in enumerate(text.lstrip('\ufeff').splitlines(), 1):
        stage = PHYSICAL_STAGE.match(raw)
        if stage and number not in reported and DIGEST.search(stage[1]) and not has_tag(stage[1]):
            yield number, stage[1], problem(stage[1])


def is_image_build_file(path):
    name = path.name.lower()
    return name.startswith(('containerfile', 'dockerfile')) or name.endswith(('.dockerfile', '.containerfile'))


def build_files(root):
    for path in sorted(root.rglob('*')):
        relative = path.relative_to(root)
        if SKIPPED_DIRECTORIES.intersection(relative.parts[:-1]):
            continue
        if path.is_file() and is_image_build_file(path):
            yield path


def read_allowlist(path):
    entries = {}
    if path.is_file():
        for number, line in enumerate(path.read_text().splitlines(), 1):
            entry, _, reason = line.partition('#')
            entry = entry.strip()
            if not entry:
                continue
            if not reason.strip():
                raise ValueError('%s:%d: an allowlist entry needs a reason after #' % (path, number))
            if ':' not in entry:
                raise ValueError('%s:%d: expected <file>:<image expression>' % (path, number))
            entries[entry] = False
    return entries


def check(root):
    root = Path(root)
    allowed = read_allowlist(root / ALLOWLIST)
    found = []
    for path in build_files(root):
        relative = path.relative_to(root).as_posix()
        # Bytes, not read_text(): universal newlines would turn a lone \r into a line break.
        for number, expression, message in findings(path.read_bytes().decode('utf-8', 'surrogateescape')):
            entry = relative + ':' + expression
            if entry in allowed:
                allowed[entry] = True
                continue
            found.append((relative, number, message))
    for entry, used in allowed.items():
        if not used:
            found.append((ALLOWLIST.as_posix(), 1, 'unused allowlist entry ' + entry))
    return found


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--root', type=Path, default=ROOT, help='repository root')
    args = parser.parse_args(argv)
    try:
        found = check(args.root)
    except ValueError as error:
        print(error, file=sys.stderr)
        return 1
    for path, line, message in found:
        print('%s:%d: %s' % (path, line, message))
    if found:
        print('%d base image pin finding(s); see tools/check_base_image_pins.py (issue #1699)' % len(found),
              file=sys.stderr)
        return 1
    print('Every base image is pinned as tag@digest')
    return 0


if __name__ == '__main__':
    sys.exit(main())
