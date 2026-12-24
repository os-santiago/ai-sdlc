#!/usr/bin/env python3
"""Require every Containerfile/Dockerfile base image to be pinned as tag@digest (issue #1699).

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
(``AS name``, case-insensitive), ``scratch``, or a single ``$VAR``/``${VAR}``
whose global ``ARG`` declares one literal default; that default is checked
as the image. Anything else is refused as an unsupported expression rather
than expanded (fail closed). An independent backstop also reports any
physical line that starts like ``FROM`` with a reference carrying a digest
but no tag, whatever the logical parsing decided.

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


def bases(text):
    """(line, expression, image, ARG name or None) for each FROM that names no
    earlier stage, as BuildKit reads it. ``image`` is the literal image or the
    ARG default it expands to, or None when the expression is refused."""
    lines = text.lstrip('\ufeff').splitlines()
    escape = escape_character(lines)
    arguments, stages, global_scope = {}, {'scratch'}, True
    for start, line in instructions(lines, escape):
        stage = STAGE.fullmatch(line.strip())
        if stage:
            global_scope = False
            image = stage[1]
            alias = re.search(r'(?i)\s+AS\s+(\S+)$', line.strip())
            variable = VARIABLE.fullmatch(image)
            if variable:
                name = variable[1] or variable[2]
                yield start, image, arguments.get(name), name
            elif escape in image or not LITERAL.fullmatch(image):
                yield start, image, None, None
            elif image.lower() not in stages:
                yield start, image, image, None
            if alias:
                stages.add(alias[1].lower())
        elif re.match(r'(?i)\s*FROM(?:\s|$)', line):
            # Whitespace or quoting inside the expression defeats the one-word grammar.
            global_scope = False
            yield start, line.strip()[4:].strip(), None, None
        elif re.match(r'(?i)\s*ARG\s', line) and global_scope:
            try:
                for name, value, literal in defaults(line.split(None, 1)[1], escape):
                    # A second declaration, or one that is not a plain literal, makes the default uncertain.
                    arguments[name] = value if literal and value and name not in arguments else None
            except ValueError:
                # An unterminated quote could hide a default. Fail closed.
                yield start, line.strip(), None, None


def _logical(text):
    """(line, expression, message) for each unacceptable FROM."""
    for start, expression, image, argument in bases(text):
        if image is None:
            yield start, expression, UNSUPPORTED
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
        for number, expression, message in findings(path.read_text(errors='surrogateescape')):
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
