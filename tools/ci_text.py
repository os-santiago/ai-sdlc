"""Read CI text the way the runner does: YAML scalars, then shell words (#1516).

Standard library only: the installer (install.sh runs it with the system
Python) and the CI lints run without PyYAML.

decode_yaml(lines) -> [Node]
    One Node per mapping key or sequence item of block-style YAML lines,
    with its scalar value decoded: a plain scalar (comment removed, its
    continuation lines folded), a single- or double-quoted one (quotes,
    escapes and line folding) or a block scalar (`|` keeps its line breaks;
    `>` folds them as YAML does: a single break between two ordinary lines
    becomes a space, a blank line a newline, and the breaks around a
    more-indented line stay). The subset is strict. A node it cannot decode
    with certainty has value None: a flow collection, an alias, a tag other
    than `!` or `!!str`, an explicit block indentation indicator, a tab in
    the indentation, a plain scalar holding `: ` or continued past a
    comment, a quoted scalar followed by other text, an unknown escape, an
    unclosed quote, or a bare line no node continues. Its continuation lines
    are consumed with it, so they never read as nodes of their own. Callers
    fail closed on None: such a node proves nothing (it covers no check, and
    a lint that needs to see a command there reports it).

shell_script(text) -> Script
    The simple commands of a POSIX shell script and its comment-free text.
    The script is split at the operators outside quotes (`;`, `&`, `|`,
    `(`, `)`, backticks and newlines, but not the `&` of a `2>&1` or `&>`
    redirection); a `#` that starts a word outside quotes comments out the
    rest of its line, and a backslash-newline joins two lines. Each
    command's words come from shlex (posix): quotes removed, escapes and
    concatenation applied. A command with an unclosed quote has words None.
    Here-document bodies are kept apart (Script.bodies, each with its
    pipeline): they are data unless a caller chooses to read them as a
    script. A leading reserved word or grouping (`if`, `then`, `!`, `{`,
    ...) is not part of the command it introduces, so `if docker login;
    then` runs `docker login`; a quoted one (`'if'`) is a command name.
"""
from collections import namedtuple
import re
import shlex

# line, end: indexes of the node's first and last line; value_line: the
# line its value text starts on; key: the decoded mapping key or None;
# value: the decoded scalar ('' when the node holds a nested block or
# nothing), or None when it cannot be decoded; raw: the node's raw lines.
# path: the labels of the node's ancestors in the given lines, outermost
# first: a mapping key's name, or '-' for a sequence entry (a step's own
# keys have the path ('steps', '-') in a job block).
Node = namedtuple('Node', 'line end value_line key value raw path', defaults=((),))
# pipeline: commands joined by `|` share it; any other operator or a
# newline starts the next one.
# live: the command runs on every path through the script (_mark_live).
# substitutions: the bodies of the command's $( ) and backtick
# substitutions, nested scripts that run when the command does.
Command = namedtuple('Command', 'offset text words pipeline live substitutions', defaults=(False, ()))
Script = namedtuple('Script', 'commands bodies text')

_DOUBLE_ESCAPES = {'0': '\0', 'a': '\a', 'b': '\b', 't': '\t', '\t': '\t', 'n': '\n', 'v': '\v', 'f': '\f',
                   'r': '\r', 'e': '\x1b', ' ': ' ', '"': '"', '/': '/', '\\': '\\', 'N': '\x85',
                   '_': '\xa0', 'L': ' ', 'P': ' '}
_DOUBLE_ESCAPE = re.compile(r'\\(x[0-9A-Fa-f]{2}|u[0-9A-Fa-f]{4}|U[0-9A-Fa-f]{8}|.)', re.S)
_PLAIN_START_INDICATORS = '[]{},#&*!|>\'"%@`'
_MAPPING_VALUE = re.compile(r':(?=[ \t]|$)')
_COMMENT = re.compile(r'(?:^|(?<=[ \t]))#')
# A here-document operator and its delimiter word (quotes and escapes allowed).
# Reserved words and grouping that may start a command without being it.
_RESERVED = re.compile(r'[ \t]*(if|then|elif|else|fi|do|done|while|until|for|select|case|esac|function|!|\{|\})'
                       r'(?=[ \t]|$)')
_HEREDOC = re.compile(r'<<(-?)[ \t]*((?:[^\s;&|()<>\'"\\]|\\.|\'[^\']*\'|"[^"]*")+)')


class _Unsupported(Exception):
    """This node cannot be decoded with certainty."""


def _indent(line):
    return len(line) - len(line.lstrip(' '))


def _blank(line):
    return not line.strip()


def _comment_line(line):
    return line.lstrip(' \t').startswith('#')


def decode_yaml(lines):
    """[Node] for the block-style YAML lines (see the module docstring)."""
    lines = [line.rstrip('\r\n') for line in lines]
    nodes, index = [], 0
    stack = []  # (column, label) of the open ancestors
    while index < len(lines):
        line = lines[index]
        if _blank(line) or _comment_line(line):
            index += 1
            continue
        node = _node(lines, index)
        indent, dashes, key_column = _structure(line)
        # Close the ancestors this line is not inside. A sequence may sit
        # at its key's own column (`steps:` then `- run: x`).
        while stack and (stack[-1][0] > indent or stack[-1][0] == indent
                         and not (dashes and stack[-1][1] != '-')):
            stack.pop()
        stack.extend((column, '-') for column in dashes)
        nodes.append(node._replace(path=tuple(label for _, label in stack)))
        if node.key is not None and node.value == '':
            stack.append((key_column, node.key))
        index = node.end + 1
    return nodes


def _structure(line):
    """(indentation, columns of its `- ` entries, column after them)."""
    position = _indent(line)
    indent, dashes = position, []
    while line.startswith('-', position) and (position + 1 == len(line) or line[position + 1] in ' \t'):
        dashes.append(position)
        position += 1
        while position < len(line) and line[position] in ' \t':
            position += 1
    return indent, dashes, position


def _deeper_end(lines, index, column):
    """The last line index from index on that is blank or indented past
    column, or index - 1 when there is none."""
    end = index - 1
    while index < len(lines) and (_blank(lines[index]) or _indent(lines[index]) > column):
        if not _blank(lines[index]):
            end = index
        index += 1
    return end


def _node(lines, index):
    line = lines[index]
    position = _indent(line)
    column = position
    if line[position] == '\t':
        return _unsupported(lines, index, column)
    # Sequence entries: `- `, possibly nested (`- - x`); each moves the
    # column continuation lines must pass.
    while line.startswith('-', position) and (position + 1 == len(line) or line[position + 1] in ' \t'):
        column = position
        position += 1
        while position < len(line) and line[position] in ' \t':
            position += 1
    if position == len(line) or line[position] == '#':
        return Node(index, index, index, None, '', [line])
    key, value_start = _key(line, position)
    if key is _Unsupported:
        return _unsupported(lines, index, column)
    if key is not None:
        column = position  # a mapping's continuation lines pass its key's column
    try:
        value, end, value_line = _value(lines, index, value_start, column, lookahead=True)
    except _Unsupported as unsupported:
        end = max(unsupported.args[0] if unsupported.args else index, _deeper_end(lines, index + 1, column))
        return Node(index, end, index, key, None, lines[index:end + 1])
    if key is None and value != '' and not line.startswith('-', _indent(line)):
        # A bare scalar line that no key or entry continues: not a node
        # this decoder can place.
        return Node(index, end, index, None, None, lines[index:end + 1])
    return Node(index, end, value_line, key, value, lines[index:end + 1])


def _unsupported(lines, index, column):
    end = max(index, _deeper_end(lines, index + 1, column))
    return Node(index, end, index, None, None, lines[index:end + 1])


def _key(line, position):
    """(decoded key or None, where the value starts); key _Unsupported for a
    line this decoder cannot read as a key or a scalar."""
    rest = line[position:]
    if rest[0] in '"\'':
        try:
            decoded, after = _quoted_line(rest)
        except _Unsupported:
            return None, position  # a multi-line or invalid quoted value: _value decides
        match = re.match(r'[ \t]*:(?:[ \t]+|$)', rest[after:])
        if match:
            return decoded, position + after + match.end()
        return None, position
    if rest[0] in '?:' and (len(rest) == 1 or rest[1] in ' \t'):
        return _Unsupported, position  # a complex or empty key
    if rest[0] in _PLAIN_START_INDICATORS:
        return None, position
    match = _MAPPING_VALUE.search(rest)
    if not match:
        return None, position
    comment = _COMMENT.search(rest)
    if comment and comment.start() < match.start():
        return None, position
    after = position + match.end()
    while after < len(line) and line[after] in ' \t':
        after += 1
    return rest[:match.start()].rstrip(' \t'), after


def _quoted_line(text):
    """(decoded value, index after the closing quote) of a quoted scalar that
    closes on this one line; _Unsupported otherwise."""
    quote, index = text[0], 1
    while index < len(text):
        char = text[index]
        if quote == '"' and char == '\\':
            index += 2
            continue
        if char == quote:
            if quote == "'" and text[index + 1:index + 2] == "'":
                index += 2
                continue
            return _unescape(quote, text[1:index]), index + 1
        index += 1
    raise _Unsupported(0)


def _unescape(quote, body):
    if quote == "'":
        return body.replace("''", "'")

    def escape(match):
        code = match[1]
        if len(code) > 1 and code[0] in 'xuU':
            value = int(code[1:], 16)
            if value > 0x10FFFF or 0xD800 <= value <= 0xDFFF:
                raise _Unsupported()
            return chr(value)
        if code not in _DOUBLE_ESCAPES:
            raise _Unsupported()  # YAML refuses an unknown escape
        return _DOUBLE_ESCAPES[code]

    return _DOUBLE_ESCAPE.sub(escape, body)


def _value(lines, index, start, column, lookahead=False):
    """(decoded value, last line index, line the value starts on) of the
    value at lines[index][start:], whose continuation lines must be indented
    past column. Raises _Unsupported(last line index) for what the subset
    does not decode."""
    text = lines[index][start:]
    # Node properties: an anchor names the value; the non-specific and !!str
    # tags keep it a string. Any other tag may change it.
    while text[:1] in ('&', '!'):
        match = re.match(r'(&[A-Za-z0-9_-]+|![^\s]*)(?:[ \t]+|$)', text)
        if not match or text[0] == '!' and match[1] not in ('!', '!!str'):
            raise _Unsupported(_deeper_end(lines, index + 1, column))
        start += match.end()
        text = text[match.end():]
    if not text or text[0] == '#':
        if lookahead:
            following = _next_significant(lines, index + 1)
            if (following is not None and _indent(lines[following]) > column
                    and not _starts_node(lines[following])):
                # A scalar that starts on the next line (`run:` then text).
                return _value(lines, following, _indent(lines[following]), column, lookahead=True)
        return '', index, index
    first = text[0]
    if first in '|>':
        return _block_scalar(lines, index, text, column)
    if first in '"\'':
        return _quoted(lines, index, start, column)
    if first in '[{':
        raise _Unsupported(_flow_end(lines, index, start))
    if first in '*]},%@`' or first in '-?:' and (len(text) == 1 or text[1] in ' \t'):
        raise _Unsupported(_deeper_end(lines, index + 1, column))
    return _plain(lines, index, text, column)


def _next_significant(lines, index):
    while index < len(lines):
        if not _blank(lines[index]) and not _comment_line(lines[index]):
            return index
        index += 1
    return None


def _starts_node(line):
    """Whether the line starts a sequence entry or a mapping key."""
    position = _indent(line)
    if line.startswith('-', position) and (position + 1 == len(line) or line[position + 1] in ' \t'):
        return True
    key, _ = _key(line, position)
    return key is not None


def _block_scalar(lines, index, header, column):
    match = re.fullmatch(r'([|>])[-+]?(?:[ \t]+#.*)?[ \t]*', header)
    if not match:
        # An explicit indentation indicator, or text after the indicator.
        raise _Unsupported(_deeper_end(lines, index + 1, column))
    body, cursor = [], index + 1
    while cursor < len(lines) and (_blank(lines[cursor]) or _indent(lines[cursor]) > column):
        body.append(lines[cursor])
        cursor += 1
    while body and _blank(body[-1]):
        body.pop()  # trailing blank lines: chomping only
    end = index + len(body)
    # A line of spaces only is empty; any other character, a tab included,
    # makes it a content line, and its leading spaces its indentation.
    content = next((_indent(line) for line in body if line.strip(' ')), None)
    if content is None:
        return '', end, index + 1
    texts = []
    for line in body:
        if not line.strip(' '):
            if not any(text is not None for text in texts) and len(line) > content:
                raise _Unsupported(end)  # a leading empty line with too many spaces
            texts.append(line[content:] or None)
            continue
        if _indent(line) < content:
            raise _Unsupported(end)  # less indented than the content: invalid
        texts.append(line[content:])
    if match[1] == '|':
        return '\n'.join(text or '' for text in texts), end, index + 1
    return _fold_block(texts), end, index + 1


def _fold_block(texts):
    """A folded block scalar's value from its content lines (None = empty
    line): between two ordinary lines a single break folds to a space and
    each empty line becomes a newline; around a more-indented line (one
    starting with a blank) every break is kept."""
    out, previous, empty = '', None, 0
    for text in texts:
        if text is None:
            empty += 1
            continue
        kind = 'more' if text[:1] in (' ', '\t') else 'normal'
        if previous is None:
            out = '\n' * empty + text
        elif previous == kind == 'normal':
            out += (' ' if not empty else '\n' * empty) + text
        else:
            out += '\n' * (empty + 1) + text
        previous, empty = kind, 0
    return out


def _quoted(lines, index, start, column):
    """A quoted scalar that may run over several lines. Like PyYAML, it ends
    at its closing quote whatever the indentation of the lines in between."""
    quote = lines[index][start]
    segments, cursor, position = [], index, start + 1
    while True:
        line = lines[cursor]
        closing = None
        while position < len(line):
            char = line[position]
            if quote == '"' and char == '\\':
                position += 2
                continue
            if char == quote:
                if quote == "'" and line[position + 1:position + 2] == "'":
                    position += 2
                    continue
                closing = position
                break
            position += 1
        if closing is not None:
            segments.append(line[(start + 1 if cursor == index else 0):closing])
            break
        segments.append(line[(start + 1 if cursor == index else 0):])
        cursor += 1
        position = 0
        if cursor == len(lines):
            raise _Unsupported(len(lines) - 1)  # never closes
        if re.match(r'(?:---|\.\.\.)(?:[ \t]|$)', lines[cursor]):
            raise _Unsupported(cursor)
    after = lines[cursor][closing + 1:]
    if after.strip(' \t') and not re.match(r'[ \t]+#', after):
        raise _Unsupported(max(cursor, _deeper_end(lines, cursor + 1, column)))
    try:
        value = _unescape(quote, _fold_flow(segments, quote == '"'))
    except _Unsupported:
        raise _Unsupported(cursor) from None
    return value, cursor, index


def _fold_flow(segments, double):
    """Fold a multi-line quoted scalar's lines: each line's surrounding
    blanks go, a single break becomes a space and each empty line a newline;
    in double quotes a backslash right before the break joins the lines."""
    text, empty, escaped = '', 0, False
    for number, segment in enumerate(segments):
        first, last = number == 0, number == len(segments) - 1
        if not first:
            segment = segment.lstrip(' \t')
            if not last and not segment:
                empty += 1
                continue
            text += '\n' * empty if (empty or escaped) else ' '
            empty = 0
        if not last:
            trailing = len(segment) - len(segment.rstrip('\\'))
            if double and trailing % 2 == 1:
                segment, escaped = segment[:-1], True
            else:
                stripped = segment.rstrip(' \t')
                if double and stripped != segment and (len(stripped) - len(stripped.rstrip('\\'))) % 2 == 1:
                    stripped = segment[:len(stripped) + 1]  # an escaped blank stays
                segment, escaped = stripped, False
        text += segment
    return text


def _flow_end(lines, index, start):
    """The line a flow collection starting at lines[index][start] closes on,
    or the last line when it never does (quotes skipped)."""
    depth, quote, cursor, position = 0, None, index, start
    while cursor < len(lines):
        line = lines[cursor]
        while position < len(line):
            char = line[position]
            if quote == '"' and char == '\\':
                position += 2
                continue
            if quote:
                if char == quote:
                    quote = None
            elif char in '"\'':
                quote = char
            elif char in '[{':
                depth += 1
            elif char in ']}':
                depth -= 1
                if depth == 0:
                    return cursor
            elif char == '#' and (position == 0 or line[position - 1] in ' \t'):
                break
            position += 1
        cursor, position = cursor + 1, 0
    return len(lines) - 1


def _plain(lines, index, text, column):
    comment = _COMMENT.search(text)
    value = (text[:comment.start()] if comment else text).rstrip(' \t')
    if _MAPPING_VALUE.search(value):
        raise _Unsupported(_deeper_end(lines, index + 1, column))
    end, empty, cursor = index, 0, index + 1
    ended = bool(comment)
    while cursor < len(lines):
        line = lines[cursor]
        if _blank(line):
            empty += 1
            cursor += 1
            continue
        if _indent(line) <= column:
            break
        stripped = line.strip(' \t')
        if ended or re.match(r'(?:---|\.\.\.)(?:[ \t]|$)', line):
            if not stripped.startswith('#'):
                # Text continuing a plain scalar after a comment: invalid.
                raise _Unsupported(_deeper_end(lines, cursor, column))
            cursor += 1
            continue
        if stripped.startswith('#'):
            ended = True
            cursor += 1
            continue
        comment = _COMMENT.search(stripped)
        segment = (stripped[:comment.start()] if comment else stripped).rstrip(' \t')
        if _MAPPING_VALUE.search(segment):
            raise _Unsupported(_deeper_end(lines, cursor, column))
        value += ('\n' * empty if empty else ' ') + segment
        empty, end = 0, cursor
        ended = bool(comment)
        cursor += 1
    return value, end, index


# ------------------------------------------------------------------ shell ---

def shell_script(text):
    """Script(commands, bodies, text) of a POSIX shell script; see the module
    docstring. One linear scan into commands, operators and reserved words,
    then shlex for each command's words and _mark_live for which commands
    run on every path."""
    commands, bodies, kept, tokens = [], [], [], []
    piece, piece_start = [], None
    quote, boundary, pending = None, True, []
    index, length = 0, len(text)
    pipeline = 0
    invalid = False  # a syntax error: Bash runs none of the script
    substitutions = []  # of the current command

    def flush():
        nonlocal piece_start, invalid
        command = ''.join(piece)
        last = None
        while True:
            keyword = _RESERVED.match(command)
            if not keyword:
                break
            last = keyword[1]
            tokens.append(('word', last))
            command = command[keyword.end():]
        if last in ('fi', 'done', 'esac', '}') and command.strip() and not re.match(r'\s*\d*[<>]', command):
            invalid = True  # `done docker login`: a word after a closing keyword
        if command.strip():
            try:
                words = shlex.split(command, comments=False, posix=True)
            except ValueError:
                words = None  # an unclosed quote
            tokens.append(('command', len(commands)))
            commands.append(Command(piece_start, command, words, pipeline, False, tuple(substitutions)))
        piece.clear()
        substitutions.clear()
        piece_start = None

    def add(chunk, at):
        nonlocal piece_start
        if piece_start is None and chunk.strip():
            piece_start = at
        piece.append(chunk)
        kept.append(chunk)

    while index < length:
        char = text[index]
        if quote == "'":
            add(char, index)
            if char == "'":
                quote = None
            index += 1
            continue
        if char == '\\':
            if text[index + 1:index + 2] == '\n':
                index += 2  # a line continuation, also inside double quotes
                continue
            add(text[index:index + 2], index)
            index += 2
            boundary = False
            continue
        if (text.startswith('$(', index) or char == '`') and (quote is None or quote == '"'):
            # A substitution stays inside its word: its body is a nested
            # script, and the words after it stay arguments.
            end = _substitution_end(text, index)
            if end is None:
                invalid = True
                end = length
            substitutions.append(text[index + (1 if char == '`' else 2):end])
            add(text[index:end + 1], index)
            index = end + 1
            boundary = False
            continue
        if quote == '"':
            add(char, index)
            if char == '"':
                quote = None
            index += 1
            continue
        if char in '"\'':
            quote = char
            add(char, index)
            boundary = False
            index += 1
            continue
        if char == '#' and boundary:
            newline = text.find('\n', index)
            index = length if newline < 0 else newline
            continue
        if char == '\n':
            flush()
            tokens.append(('operator', '\n'))
            kept.append(char)
            index += 1
            boundary = True
            body_pipeline = pipeline
            pipeline += 1
            for delimiter, tabs in pending:
                body_start, body = index, []
                while index < length:
                    newline = text.find('\n', index)
                    line_end = length if newline < 0 else newline
                    line = text[index:line_end]
                    index = line_end + 1 if newline >= 0 else length
                    if (line.lstrip('\t') if tabs else line) == delimiter:
                        break
                    body.append(line)
                bodies.append((body_start, '\n'.join(body), body_pipeline))
                # A body is data, not a comment: its text stays (a config
                # file written through `cat <<EOF > file`).
                kept.append('\n'.join(body) + '\n')
            pending = []
            continue
        if (char in ';|()' or char == '&' and text[index - 1:index] not in ('<', '>')
                and text[index + 1:index + 2] != '>'):
            two = text[index:index + 2]
            operator = two if two in ('&&', '||', ';;', '|&') else char
            flush()
            if operator not in ('|', '|&'):
                pipeline += 1
            tokens.append(('operator', operator))
            kept.append(operator)
            index += len(operator)
            boundary = True
            continue
        if text.startswith('<<', index) and not text.startswith('<<<', index):
            match = _HEREDOC.match(text, index)
            if match:
                delimiter = re.sub(r'\\(.)', r'\1', re.sub(r'\'([^\']*)\'|"([^"]*)"',
                                                           lambda m: m[1] if m[1] is not None else m[2], match[2]))
                pending.append((delimiter, bool(match[1])))
                add(match[0], index)
                index = match.end()
                boundary = False
                continue
        add(char, index)
        boundary = char.isspace() or char in '<>'
        index += 1
    flush()
    live = [False] * len(commands) if invalid else _mark_live(tokens, commands)
    commands = [command._replace(live=live[number]) for number, command in enumerate(commands)]
    return Script(commands, bodies, ''.join(kept))


def _substitution_end(text, index):
    """The index of the character closing the $( ) or backtick substitution
    that starts at index, or None when it never closes."""
    if text[index] == '`':
        position = index + 1
        while position < len(text):
            if text[position] == '\\':
                position += 2
                continue
            if text[position] == '`':
                return position
            position += 1
        return None
    depth, quote, position = 1, None, index + 2
    while position < len(text):
        char = text[position]
        if quote == "'":
            quote = None if char == "'" else quote
        elif char == '\\':
            position += 2
            continue
        elif quote == '"':
            quote = None if char == '"' else quote
        elif char in '"\'':
            quote = char
        elif char == '(':
            depth += 1
        elif char == ')':
            depth -= 1
            if depth == 0:
                return position
        position += 1
    return None


_OPENERS = {'if', 'while', 'until', 'then', 'do', 'else', 'elif', '{', '!', 'for', 'case', 'select', 'function'}


def _noexec(words):
    """Whether the command is `set -n` or `set -o noexec`: Bash then reads
    the rest of the script without running it."""
    if words[:1] != ['set']:
        return False
    return any(re.fullmatch(r'-[A-Za-z]*n[A-Za-z]*', word) or word == '-o' and following == 'noexec'
               for word, following in zip(words[1:], words[2:] + ['']))


def _mark_live(tokens, commands):
    """Which commands run on every successful run of the script (#1516).

    Live: the first pipeline of each and-or list (lists are separated by
    `;`, `&` or a newline), the condition of if/while/until, and a `{ }` or
    `( )` group that itself is live; a substitution's body runs when its
    command does (live_commands). The later items of an `a && b` chain are
    live only in the script's last top-level list, with no `||` in it: under
    `-e` a failing `&&` list that is not the last command does not stop the
    script, so `false && docker login; true` succeeds without logging in.
    Never live: anything after `||`, then/elif/else and loop bodies, for
    loops, case arms, function bodies, and everything after `set -n`. A
    malformed list (an empty command between operators, a leading or
    dangling operator) is a syntax error: nothing runs."""
    count = len(commands)
    live = [False] * count
    # Each context: [kind, live, saved list state of the enclosing list].
    stack = [['top', True, None]]
    after_or = later = has_or = False
    continuation = function = noexec = False
    pending, finished = [], []  # top-level later `&&` items: current list, previous list
    last = 'newline'
    position = 0

    def state():
        return after_or, later, has_or, pending

    def end_list():
        nonlocal after_or, later, has_or, pending, finished
        if len(stack) == 1:
            finished = [] if has_or else pending
        after_or = later = has_or = False
        pending = []

    def push(kind, alive):
        nonlocal after_or, later, has_or, pending, function
        stack.append([kind, alive, state()])
        after_or = later = has_or = function = False
        pending = []

    def pop():
        nonlocal after_or, later, has_or, pending
        after_or, later, has_or, pending = stack.pop()[2]

    while position < len(tokens):
        kind, value = tokens[position]
        position += 1
        context = stack[-1]
        in_case = any(item[0] == 'case' for item in stack)
        here = context[1] and not after_or and not noexec and context[0] not in ('for', 'case')
        if kind == 'command':
            finished = []  # a command follows the previous list
            if here and later:
                if len(stack) == 1:
                    pending.append(value)
                here = False
            live[value] = here
            if _noexec(commands[value].words or []):
                noexec = True
            last, continuation = 'command', False
            if position < len(tokens) and tokens[position] == ('operator', '(') \
                    and tokens[position + 1:position + 2] == [('operator', ')')]:
                function = True  # `name() ...` defines, it does not run
                position += 2
            continue
        if kind == 'word':
            continuation = False
            if value in ('fi', 'done', 'esac', '}') and last in ('open', 'operator') and not in_case:
                return [False] * count  # `then fi`, `{ }`: a syntax error
            if value in ('if', 'while', 'until'):
                push(value, here and not function)
            elif value in ('for', 'case', 'select'):
                push(value, False)
            elif value in ('then', 'do', 'elif', 'else'):
                context[1] = False
                after_or = later = has_or = False
                pending = []
            elif value in ('fi', 'done', 'esac'):
                if len(stack) > 1:
                    pop()
            elif value == '{':
                push('{', here and not function)
            elif value == '}':
                if len(stack) > 1 and context[0] == '{':
                    pop()
            elif value == 'function':
                function = True
            last = 'open' if value in _OPENERS else 'command'
            continue
        # An operator.
        if in_case:
            if value in ('(', ')'):
                continue  # a case pattern's parenthesis: the statement is not live anyway
        if value == '(':
            if last == 'command' and not in_case:
                return [False] * count  # `echo (x)`: a syntax error
            push('(', here and not function)
            last = 'open'
        elif value == ')':
            if last in ('open', 'operator') and not in_case:
                return [False] * count  # an empty group or a dangling operator
            if len(stack) > 1 and context[0] == '(':
                pop()
            last = 'command'
        elif value in ('||', '&&', '|', '|&'):
            if last != 'command' and not in_case:
                return [False] * count  # an operator without a command before it
            if value == '||':
                after_or = has_or = True
                pending = []
            elif value == '&&':
                later = True
            continuation, last = True, 'operator'
        elif value == '\n':
            if not continuation:
                end_list()
                if last != 'operator':
                    last = 'newline'
        else:  # ;  ;;  &
            if not in_case and (value == ';;' or last in ('newline', 'separator', 'operator', 'open')):
                return [False] * count  # an empty command: a syntax error
            end_list()
            continuation, last = False, 'separator'
    if len(stack) > 1 or last == 'operator':
        return [False] * count  # an unclosed compound or a dangling operator
    for index in finished + ([] if has_or else pending):
        live[index] = True
    return live


def strip_shell_comments(text):
    """text without its shell comments and line continuations (here-document
    bodies are data and stay)."""
    return shell_script(text).text


# Commands that run the rest of their words as a command: a login after
# them is still in command position (`sudo -E docker login`).
# Commands that run the rest of their words as a command, with the options
# each one accepts: the set of options that take no value, and those that
# take the next word. Any other option is unknown, and the command is not
# recognized (fail closed).
_WRAPPERS = {
    'sudo': ({'-E', '-H', '-n', '-S', '-k', '-A', '-P', '--preserve-env', '--'}, {'-u', '-g', '-C', '-D'}),
    'env': ({'-i', '-', '--ignore-environment', '--'}, {'-u', '--unset', '-C', '--chdir'}),
    'command': ({'-p', '--'}, set()),
    'exec': ({'-c', '-l', '--'}, {'-a'}),
    'nohup': ({'--'}, set()),
    'time': ({'-p', '--'}, set()),
    'nice': ({'--'}, {'-n'}),
    'timeout': ({'--preserve-status', '--foreground', '-v', '--verbose', '--'}, {'-s', '-k', '--signal', '--kill-after'}),
}
# Commands that only look names up: their arguments never run.
_LOOKUPS = {'type', 'which', 'hash', 'whereis', 'alias', 'declare', 'typeset', 'compgen', 'complete'}
_SHELLS = {'sh', 'bash', 'dash', 'zsh', 'ksh'}


def command_words(words):
    """The words from the command name on, or None when the command runs
    nothing this scan can name. Variable assignments and the wrappers in
    _WRAPPERS with their known options (and timeout's duration) are
    skipped; an unknown wrapper option, a lookup (`command -v`, `type`,
    `which`, ...) or a missing command name gives None."""
    index = 0
    while index < len(words):
        word = words[index]
        name = word.rsplit('/', 1)[-1]
        if re.fullmatch(r'[A-Za-z_][A-Za-z0-9_]*=.*', word, re.S):
            index += 1
            continue
        if name in _LOOKUPS:
            return None
        if name not in _WRAPPERS:
            break
        flags, valued = _WRAPPERS[name]
        index += 1
        while index < len(words) and words[index].startswith('-') and words[index] != '-' or (
                name == 'env' and index < len(words) and words[index] == '-'):
            option = words[index]
            if name == 'command' and option in ('-v', '-V'):
                return None  # a lookup, not a run
            if option in valued:
                index += 2
            elif option in flags or name == 'sudo' and option.startswith('--preserve-env='):
                index += 1
            else:
                return None
            if option == '--':
                break
        while name == 'env' and index < len(words) and re.fullmatch(r'[A-Za-z_][A-Za-z0-9_]*=.*', words[index], re.S):
            index += 1
        if name == 'timeout':
            index += 1  # the duration
    found = words[index:]
    return found or None


def _shell_script_argument(words):
    """The script a shell command (words from its name on) runs with -c, or
    None: no -c, a no-execute option (-n, `-o noexec`), or an option this
    scan does not know."""
    index, script = 1, False
    while index < len(words):
        word = words[index]
        if word == '--':
            index += 1
            break
        if not re.fullmatch(r'[-+][A-Za-z]+', word):
            if word.startswith('-'):
                return None  # a long option this scan does not know
            break
        letters = word[1:]
        if 'n' in letters:
            return None  # no-execute: the script is only read
        if 'o' in letters:
            index += 1
            if index >= len(words) or words[index] in ('noexec', 'n'):
                return None
        if 'c' in letters and word[0] == '-':
            script = True
        index += 1
    if not script or index >= len(words):
        return None
    return words[index]


def executed_script(words):
    """The script a command really runs as shell text: the -c argument of a
    shell in command position (after known wrappers), unless the shell only
    reads it (-n, `-o noexec`) or has an option this scan does not know.
    Plain arguments (echo or printf text) are never scripts."""
    found = command_words(words or [])
    if not found or found[0].rsplit('/', 1)[-1] not in _SHELLS:
        return None
    return _shell_script_argument(found)


def live_commands(text, depth=0, outer=None):
    """The commands that run on every successful run of the script text,
    with those of each live command's substitutions and executed -c script
    (executed_script), as (Command, Script it belongs to, offset of the
    top-level command in text) triples."""
    script = shell_script(text)
    for command in script.commands:
        if not command.live:
            continue
        offset = command.offset if outer is None else outer
        yield command, script, offset
        if depth < 4:
            for body in command.substitutions:
                yield from live_commands(body, depth + 1, offset)
            inner = executed_script(command.words)
            if inner is not None:
                yield from live_commands(inner, depth + 1, offset)


def runs(text, words):
    """Whether the shell script text runs, on every path (Command.live), the
    command whose leading words are words, the first matched by its base
    name: `docker login` matches `sudo /usr/bin/docker login -u u` and
    `echo $P | docker login ...`, never `echo docker login`, `printf '%s'
    docker login` or `command -v docker login`, where the words are not
    the command; nor a login after `||`, in a then/else body, a loop body or
    a case arm. The script a shell runs with -c is read the same way unless
    the shell only reads it (`bash -nc`). A here-document body, a command
    with an unclosed quote and a wrapper option this scan does not know
    never count."""
    for command, _, _ in live_commands(text):
        found = command_words(command.words or [])
        if found and found[0].rsplit('/', 1)[-1] == words[0] and found[1:len(words)] == list(words[1:]):
            return True
    return False


def redirect_targets(text):
    """(file descriptor, file name) for each output redirection `>`, `>>`
    or `>|` of a command's text outside quotes, in order: the descriptor is
    '1' for standard output (also `&>`, which takes stderr too) or the
    digits written before the operator. A duplication such as `>&2` has the
    file name None (standard output goes elsewhere). A file name that
    cannot be read as one word is None too (fail closed: no write)."""
    targets, quote, index = [], None, 0
    while index < len(text):
        char = text[index]
        if quote == "'":
            quote = None if char == "'" else quote
        elif char == '\\':
            index += 2
            continue
        elif quote == '"':
            quote = None if char == '"' else quote
        elif char in '"\'':
            quote = char
        elif char == '>':
            digits = re.search(r'(?:^|(?<=[\s;&|(]))(\d*)&?$', text[:index])
            descriptor = (digits[1] if digits and digits[1] else '1') if text[index - 1:index] != '&' else '1'
            index += 1
            while index < len(text) and text[index] in '>|':
                index += 1
            if text[index:index + 1] == '&':
                targets.append((descriptor, None))
                index += 1
                continue
            try:
                lexer = shlex.shlex(text[index:], posix=True, punctuation_chars='<>')
                lexer.whitespace_split = True
                lexer.commenters = ''
                target = lexer.get_token()
            except ValueError:
                target = None
            targets.append((descriptor, target if target and target != lexer.eof else None))
            continue
        index += 1
    return targets
