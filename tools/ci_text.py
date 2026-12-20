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
    command's words and redirections come from lex, one pass as the shell
    reads them: quotes removed, escapes and concatenation applied, each
    redirection set apart with its operand. A command with an unclosed
    quote has words None.
    Here-document bodies are kept apart (Script.bodies, each with its
    offset): they are data unless a caller chooses to read them as a
    script. A leading reserved word or grouping (`if`, `then`, `!`, `{`,
    ...) is not part of the command it introduces, so `if docker login;
    then` runs `docker login`; a quoted one (`'if'`) is a command name.
"""
from collections import namedtuple
import functools
import re

# line, end: indexes of the node's first and last line; value_line: the
# line its value text starts on; key: the decoded mapping key or None;
# value: the decoded scalar ('' when the node holds a nested block or
# nothing), or None when it cannot be decoded; raw: the node's raw lines.
# path: the labels of the node's ancestors in the given lines, outermost
# first: a mapping key's name, or '-' for a sequence entry (a step's own
# keys have the path ('steps', '-') in a job block).
Node = namedtuple('Node', 'line end value_line key value raw path', defaults=((),))
# words: the command's words (lex: quotes removed, escapes applied), its
# redirections set apart, or None when a quote never closes. substitutions:
# the bodies of the command's $( ) and backtick substitutions; heredoc: the
# command feeds a here-document. redirections: (descriptor, operator,
# target) per redirection, in order (lex).
Command = namedtuple('Command', 'offset text words substitutions heredoc redirections',
                     defaults=((), False, ()))
# tokens: ('command', index), ('word', reserved word) and ('operator', op)
# in order; invalid: a syntax error the scan saw (Bash runs nothing).
Script = namedtuple('Script', 'commands bodies text tokens invalid', defaults=((), False))
# A top-level list: its pipelines joined by its operators (`&&`, `||`).
# simple: no operator, one pipeline, no reserved word, group, background,
# substitution or here-document. segments: per pipeline, a number that
# changes at each top-level `||`, so two pipelines with the same number are
# joined only by `&&` (and groups or compound commands between them): the
# later runs only after the earlier succeeded. None for a pipeline inside a
# group or compound command (it may not run), right after `||` (`a || w && b`
# runs b after a alone) or negated with `!`. plain: no
# reserved word, group or background at all.
ShellList = namedtuple('ShellList', 'pipelines operators simple background segments plain')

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

@functools.lru_cache(maxsize=64)
def shell_script(text):
    """Script of a POSIX shell script; see the module docstring. One linear
    scan into commands, operators and reserved words, then lex for each
    command's words. Cached: each consumer reads the same script."""
    commands, bodies, kept, tokens = [], [], [], []
    piece, piece_start = [], None
    quote, boundary, pending = None, True, []
    index, length = 0, len(text)
    invalid = False  # a syntax error: Bash runs none of the script
    substitutions = []  # of the current command
    heredoc = False  # the current command feeds a here-document

    def flush():
        nonlocal piece_start, invalid, heredoc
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
            words, redirections = lex(command)
            tokens.append(('command', len(commands)))
            commands.append(Command(piece_start, command, words, tuple(substitutions), heredoc, redirections))
        piece.clear()
        substitutions.clear()
        heredoc = False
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
                bodies.append((body_start, '\n'.join(body)))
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
                heredoc = True
                add(match[0], index)
                index = match.end()
                boundary = False
                continue
        add(char, index)
        boundary = char.isspace() or char in '<>'
        index += 1
    flush()
    return Script(commands, bodies, ''.join(kept), tokens, invalid)


# Redirection operators, longest first.
_OPERATORS = ('&>>', '<<<', '<<-', '&>', '>>', '>|', '>&', '<&', '<>', '<<', '>', '<')
# A word that, written right before an operator, is its file descriptor.
_DESCRIPTOR = re.compile(r'\d+|\{[A-Za-z_][A-Za-z0-9_]*\}')
_DOUBLE_QUOTE_ESCAPES = '$`"\\\n'


def lex(command):
    """(words, redirections) of one simple command's text, in one pass over
    its characters as the shell reads them (#1516 round 13): blanks split
    words; single quotes keep their text; double quotes keep theirs but
    for a backslash before $ ` " \\ or a newline; an unquoted backslash
    keeps the next character; $( ), backtick and ${ } text stays in its
    word. An unquoted redirection operator (_OPERATORS) ends the word before
    it, unless that word is its file descriptor (digits or a {name}, the
    whole word so far, unquoted and unescaped: `\\1>` and `''1>` keep 1 as
    an argument, #1516 round 14), and the next word is its operand: each redirection is
    one (descriptor, operator, target) unit, kept out of words, whatever is
    adjacent (`2>&1>/dev/null exit` is two redirections and `exit`). The
    descriptor is the one written, '&' for `&>`, or the operator's default
    ('1' for output, '0' for input); target is None when the operator ends
    the command. words is None when a quote never closes."""
    words, redirections = [], []
    current, started = [], False  # the word being read
    literal = False  # it holds quoted, escaped or substituted text
    operator = None  # (descriptor, operator) waiting for its operand
    index, length = 0, len(command)

    def finish():
        nonlocal current, started, operator, literal
        if not started:
            return
        word = ''.join(current)
        if operator is not None:
            redirections.append(operator + (word,))
            operator = None
        else:
            words.append(word)
        current, started, literal = [], False, False

    while index < length:
        char = command[index]
        if char in ' \t\n':
            finish()
            index += 1
        elif char in '<>' or command.startswith('&>', index):
            op = next(op for op in _OPERATORS if command.startswith(op, index))
            # A descriptor only when the whole word so far is plain digits
            # or a {name}: `\1>` and `''1>` keep their 1 as an argument.
            descriptor = ''.join(current) if started and operator is None and not literal else None
            if descriptor is not None and op[0] != '&' and _DESCRIPTOR.fullmatch(descriptor):
                current, started = [], False
            else:
                finish()
                descriptor = None
            if operator is not None:  # an operator right after another: no operand
                redirections.append(operator + (None,))
            default = '&' if op[0] == '&' else ('0' if op[0] == '<' else '1')
            operator = (descriptor or default, op.lstrip('&') if op[0] == '&' else op)
            index += len(op)
        elif char == "'":
            end = command.find("'", index + 1)
            if end < 0:
                return None, ()
            current.append(command[index + 1:end])
            started, literal, index = True, True, end + 1
        elif char == '"':
            index += 1
            while index < length and command[index] != '"':
                if command[index] == '\\' and index + 1 < length:
                    nxt = command[index + 1]
                    current.append(nxt if nxt in _DOUBLE_QUOTE_ESCAPES else '\\' + nxt)
                    index += 2
                elif command.startswith('$(', index) or command[index] == '`':
                    end = _substitution_end(command, index)
                    if end is None:
                        return None, ()
                    current.append(command[index:end + 1])
                    index = end + 1
                else:
                    current.append(command[index])
                    index += 1
            if index >= length:
                return None, ()
            started, literal, index = True, True, index + 1
        elif char == '\\':
            current.append(command[index + 1:index + 2])
            started, literal, index = True, True, index + 2
        elif command.startswith('$(', index) or char == '`' or command.startswith('${', index):
            end = _substitution_end(command, index) if char != '$' or command[index + 1] == '(' \
                else command.find('}', index)
            if end is None or end < 0:
                return None, ()
            current.append(command[index:end + 1])
            started, literal, index = True, True, end + 1
        else:
            current.append(char)
            started, index = True, index + 1
    finish()
    if operator is not None:
        redirections.append(operator + (None,))
    return words, tuple(redirections)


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


def strip_shell_comments(text):
    """text without its shell comments and line continuations (here-document
    bodies are data and stay)."""
    return shell_script(text).text


# The wrappers a credited command may follow, with the options each one
# accepts: those that take no value, and those that take the next word. Any
# other option is unknown, and the command is not recognized (fail closed).
_WRAPPERS = {
    'sudo': ({'-E', '-H', '-n', '-S', '-k', '-A', '-P', '--preserve-env', '--'}, {'-u', '-g', '-C', '-D'}),
    # Not env -i: without PATH the command may not resolve.
    'env': ({'--'}, {'-u', '--unset', '-C', '--chdir'}),
}
# Bash builtins and reserved words. In a credited prefix or final list, a
# command whose name (after assignments) is one of them is a barrier unless
# it is in _SAFE_BUILTINS (#1516 round 10): it may end the script, replace
# the shell, or change how it runs what follows (`command exit`, `trap`).
_BUILTINS = set('''
    . : [ [[ ]] alias bg bind break builtin caller case cd command compgen complete compopt continue
    coproc declare dirs disown do done echo elif else enable esac eval exec exit export false fc fg fi
    for function getopts hash help history if in jobs kill let local logout mapfile popd printf pushd
    pwd read readarray readonly return select set shift shopt source suspend test then time times
    trap true type typeset ulimit umask unalias unset until wait while { } !
'''.split())
_SAFE_BUILTINS = {'cd', 'echo', 'printf', 'export', ':', 'true', 'test', '[', 'pwd', 'umask', 'set'}


def command_words(words):
    """The words from the command name on, or None when the command runs
    nothing this scan can name. Variable assignments and the wrappers in
    _WRAPPERS (sudo, env) with their known options are skipped; an unknown
    wrapper option or a missing command name gives None."""
    index = 0
    while index < len(words):
        word = words[index]
        name = word.rsplit('/', 1)[-1]
        if re.fullmatch(r'[A-Za-z_][A-Za-z0-9_]*=.*', word, re.S):
            index += 1
            continue
        if name not in _WRAPPERS:
            break
        flags, valued = _WRAPPERS[name]
        index += 1
        while index < len(words) and words[index].startswith('-'):
            option = words[index]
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
    found = words[index:]
    return found or None


@functools.lru_cache(maxsize=64)
def shell_lists(text):
    """(top-level lists, readable) of the shell script text. readable is
    False for a syntax error (an empty command between separators, a
    leading or dangling operator, an unclosed quote or substitution, a word
    after a closing reserved word): Bash then runs nothing, so nothing in it
    earns credit."""
    script = shell_script(text)
    lists, readable = [], not script.invalid
    pipelines, operators, complex_, background = [], [], False, False
    segments, segment, depth, negate, after_or = [], 0, 0, False, False
    expect = 'start'  # 'start', 'command', 'pipe' (after |), 'operator' (after && or ||)
    previous = 'start'

    def end():
        nonlocal pipelines, operators, complex_, background, segments, segment, after_or
        if pipelines:
            commands = [command for pipeline in pipelines for command in pipeline]
            simple = (not complex_ and not operators and not background and len(pipelines) == 1
                      and not any(c.substitutions or c.heredoc or c.words is None for c in commands))
            lists.append(ShellList(pipelines, operators, simple, background, segments,
                                   not complex_ and not background))
        pipelines, operators, complex_, background = [], [], False, False
        segments, segment, after_or = [], segment + 1, False

    for kind, value in script.tokens:
        if kind == 'command':
            command = script.commands[value]
            if expect == 'pipe':
                pipelines[-1].append(command)
            else:
                pipelines.append([command])
                segments.append(None if depth or negate or after_or else segment)
                negate = after_or = False
            expect, previous = 'command', 'command'
        elif kind == 'word' or value in ('(', ')'):
            complex_ = True
            if value in ('{', '(', 'if', 'while', 'until', 'for', 'select', 'case'):
                depth += 1
            elif value in ('}', ')', 'fi', 'done', 'esac'):
                depth -= 1
                readable = readable and depth >= 0
            negate = negate or value == '!'
            # A closing word or parenthesis ends a command; any other opens.
            previous = 'command' if value in ('fi', 'done', 'esac', '}', ')') else 'word'
        elif value in ('|', '|&', '&&', '||'):
            if previous != 'command':
                readable = False
            if value in ('&&', '||'):
                operators.append(value)
                if value == '||' and not depth:
                    segment, after_or = segment + 1, True
            expect = 'pipe' if value in ('|', '|&') else 'operator'
            previous = 'operator'
        elif value == '\n':
            if previous == 'operator':
                continue  # the list goes on on the next line
            if not depth:
                end()
            expect, previous = 'start', 'newline'
        else:  # ;  ;;  &
            if previous in ('start', 'newline', 'separator', 'operator', 'word') or value == ';;':
                readable = False  # an empty command
            if depth:
                complex_ = True  # a separator inside a group: the list goes on
            else:
                background = background or value == '&'
                end()
            expect, previous = 'start', 'separator'
    if previous == 'operator' or depth:
        readable = False
    end()
    return lists, readable


def unconditional_prefix(text):
    """The top-level lists every successful run of the script text runs, in
    order: the leading simple lists (ShellList.simple), up to the first list
    that is not simple or that runs a barrier (exit, exec, set other than
    `set -e`-style flags, ...). Empty when the script is not readable."""
    lists, readable = shell_lists(text)
    if not readable:
        return []
    prefix = []
    for item in lists:
        if not item.simple or any(_barrier(command.words) for command in item.pipelines[0]):
            break
        prefix.append(item)
    return prefix


_SHELL_KEY = re.compile(r'(?<![\w-])["\']?shell["\']?[ \t]*:[ \t]*([^,}\n]*)')


def posix_shells(lines):
    """Whether every `shell:` key in the workflow lines (a step's, or
    `defaults.run.shell` of a job or the workflow, in block or flow style)
    names bash or sh, so a `run:` value runs as the script it is written
    (#1516 round 11). Any other value, a dynamic one or one this scan
    cannot read, gives False (fail closed: `bash -n {0}` reads the script
    without running it)."""
    return all(value.strip().strip('"\'').strip() in ('bash', 'sh')
               for line in lines for value in _SHELL_KEY.findall(line))


def _barrier(words):
    """Whether a command may keep a later one from running, by an allowlist
    (#1516 round 10): after variable assignments, an external command (any
    name that is not a bash builtin or reserved word) or a safe builtin
    (_SAFE_BUILTINS: printf without -v, set with only -e, -u, -x,
    -o pipefail or `--`) is not; everything else is, as is a command whose
    words cannot be read. The words hold no redirection (lex sets them apart
    wherever they stand: `>/dev/null exit 0` runs exit), and a dynamic
    command name (`$e`, `${x}`, a substitution) is a barrier (#1516 round
    11)."""
    if words is None:
        return True
    index = 0
    while index < len(words) and re.fullmatch(r'[A-Za-z_][A-Za-z0-9_]*=.*', words[index], re.S):
        index += 1
    rest = words[index:]
    if not rest:
        return False  # assignments only
    name = rest[0]
    if re.search(r'[$`]', name):
        return True
    if name not in _BUILTINS:
        return False
    if name not in _SAFE_BUILTINS:
        return True
    if name == 'printf':
        return any(word.startswith('-v') for word in rest[1:])
    if name != 'set':
        return False
    options = rest[1:]
    index = 0
    while index < len(options):
        option = options[index]
        if option == '--':
            return False  # the rest are positional arguments
        flags = re.fullmatch(r'-([eux]*)(o?)', option)
        if not flags or option == '-':
            return True
        index += 1
        if flags[2]:
            if index >= len(options) or options[index] != 'pipefail':
                return True
            index += 1
    return False


def final_chain(text):
    """The script's last top-level list when every successful run runs all
    of it: every earlier list is in the unconditional prefix, and the last
    is plain (no group, reserved word or background), joined by `&&` only,
    with no substitution, here-document or barrier. Bash -e ends the run
    with a failure when an item of the last list fails, so a successful run
    ran every item. None otherwise."""
    lists, readable = shell_lists(text)
    if not readable or not lists or len(unconditional_prefix(text)) < len(lists) - 1:
        return None
    final = lists[-1]
    commands = [command for pipeline in final.pipelines for command in pipeline]
    if (not final.plain or '||' in final.operators or any(
            c.words is None or c.substitutions or c.heredoc or _barrier(c.words) for c in commands)):
        return None
    return final


def runs(text, words):
    """Whether every successful run of the shell script text runs the
    command whose leading words are words, by an allowlist that fails
    closed (#1516): the command is in the unconditional prefix (a sequence
    of simple top-level commands or pipelines separated by `;` or newlines,
    before any `&&`, `||`, `&`, group, reserved word, substitution,
    here-document or barrier), has no redirection and no substitution, and
    its command word, after sudo or env with known options, is words[0] (by
    base name) followed by the rest of words. The script's last list counts
    too when every successful run runs all of it (final_chain): `a && b`.
    Anything else earns nothing."""
    final = final_chain(text)
    for item in unconditional_prefix(text) + ([final] if final else []):
        for command in (command for pipeline in item.pipelines for command in pipeline):
            if command.redirections:
                continue
            found = command_words(command.words)
            if found and found[0].rsplit('/', 1)[-1] == words[0] and found[1:len(words)] == list(words[1:]):
                return True
    return False
