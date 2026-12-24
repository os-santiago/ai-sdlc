"""Require explicit nonroot tags and SHA-256 pins on distroless bases.

FROM accepts literal images or a single variable with one literal global ARG
default. Reject other expressions instead of attempting BuildKit expansion.
"""
from pathlib import Path
import re
import shlex
import sys

ROOT = Path(__file__).resolve().parents[1]
PIN = re.compile(r'gcr\.io/distroless/[a-z0-9._/-]+:nonroot@sha256:[0-9a-f]{64}')
# Same stage grammar as check_apt_retries.STAGE. Keep this CLI standalone.
STAGE = re.compile(r'(?i)FROM(?:\s+--\S+)*\s+(\S+)(?:\s+AS\s+\S+)?')
DIRECTIVE = re.compile(r'(?i)\s*#\s*(syntax|check|escape)\s*=\s*(.+?)\s*')
LITERAL = re.compile(r"""[^\s'"$\\]+""")
VARIABLE = re.compile(r'\$(?:([A-Za-z_][A-Za-z_0-9]*)|\{([A-Za-z_][A-Za-z_0-9]*)\})')
UNSUPPORTED = 'unsupported FROM expression'
REQUIRE_PIN = 'distroless requires :nonroot@sha256:<digest>'


def escape_character(lines):
    for line in lines:
        directive = DIRECTIVE.fullmatch(line)
        if not directive:
            break
        if directive[1].lower() == 'escape':
            return directive[2] if directive[2] == '`' else '\\'
    return '\\'


def unsafe_pin(image):
    return image.lower().startswith('gcr.io/distroless/') and not PIN.fullmatch(image)


def defaults(line, escape):
    lexer = shlex.shlex(line, posix=True)
    lexer.whitespace_split = True
    lexer.commenters = ''
    lexer.escape = escape
    # Use shlex for field boundaries, but keep quotes and escapes for the allowlist.
    offset = 0
    for field in lexer:
        end = lexer.instream.tell()
        raw = line[offset:end].strip()
        offset = end
        name, _, value = field.partition('=')
        yield name, value, raw == field and bool(LITERAL.fullmatch(value))


def instructions(lines, escape):
    """(start line, logical instruction) pairs. Continuations are joined, and an
    instruction still open at end of file is flushed, as BuildKit parses it.
    Heredoc bodies are deliberately checked like instructions: recognizing their
    delimiters exactly as BuildKit does is error-prone, and skipping a real stage
    would fail open. A FROM-like line inside heredoc text is therefore reported
    too, which only costs this check a false positive. A check that tracks
    stage aliases cannot rely on that: tools/check_base_image_pins.py refuses
    heredocs instead (#1699)."""
    pending, start = '', 0
    for number, raw in enumerate(lines, 1):
        line = raw.rstrip()
        if not line or line.lstrip().startswith('#'):
            continue
        if not pending:
            start = number
        if line.endswith(escape) and not line.endswith(escape * 2):
            pending += line[:-1]
            continue
        yield start, pending + line
        pending = ''
    if pending:
        yield start, pending


def _logical_findings(text):
    arguments = {}
    global_scope = True
    lines = text.lstrip('\ufeff').splitlines()
    escape = escape_character(lines)
    for start, line in instructions(lines, escape):
        stage = STAGE.fullmatch(line.strip())
        if stage:
            global_scope = False
            image = stage[1]
            variable = VARIABLE.fullmatch(image)
            if variable:
                name = variable[1] or variable[2]
                # Literal defaults already received the pin check at their ARG line.
                if not arguments.get(name):
                    yield start, UNSUPPORTED
            elif escape in image or not LITERAL.fullmatch(image):
                yield start, UNSUPPORTED
            elif unsafe_pin(image):
                yield start, REQUIRE_PIN
        elif re.match(r"""(?i)\s*FROM\s+.*['"$\\`]""", line):
            # Whitespace inside an expression can defeat the single-word stage grammar.
            global_scope = False
            yield start, UNSUPPORTED
        elif re.match(r'(?i)\s*ARG\s', line):
            bad_pin = False
            try:
                for name, value, literal in defaults(line.split(None, 1)[1], escape):
                    if global_scope:
                        arguments[name] = literal and name not in arguments
                    if unsafe_pin(value):
                        bad_pin = True
            except ValueError:
                # An unterminated quote could hide a default. Fail closed.
                yield start, UNSUPPORTED
                continue
            if bad_pin:
                yield start, REQUIRE_PIN


PHYSICAL_STAGE = re.compile(r'(?i)\s*FROM(?:\s+--\S+)*\s+(\S+)')


def findings(text):
    """Logical findings, plus an independent backstop over physical lines: any
    line that itself starts like FROM with an unpinned distroless image is
    reported, whatever continuation, comment or heredoc parsing decided."""
    reported = []
    for number, reason in _logical_findings(text):
        reported.append(number)
        yield number, reason
    for number, raw in enumerate(text.lstrip('\ufeff').splitlines(), 1):
        stage = PHYSICAL_STAGE.match(raw)
        if stage and number not in reported and unsafe_pin(stage[1]):
            yield number, REQUIRE_PIN


def violations(text):
    return (number for number, _ in findings(text))


def main():
    failed = False
    for path in ROOT.rglob('*'):
        name = path.name.lower()
        if not (name.startswith(('containerfile', 'dockerfile')) or
                name.endswith(('.dockerfile', '.containerfile'))):
            continue
        if path.is_file():
            for number, reason in findings(path.read_text()):
                print(f'{path.relative_to(ROOT)}:{number}: {reason}', file=sys.stderr)
                failed = True
    return int(failed)


if __name__ == '__main__':
    sys.exit(main())
