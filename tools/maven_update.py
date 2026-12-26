"""Deterministic Maven update: the marker contract and a structure-preserving pom.xml editor (#1570).

The vulnerability intake plans every Maven remediation deterministically (vuln_issues: a
per-package version bump, a platform BOM upgrade or an advised override). Each issue that plans
an exact pom edit carries one machine-readable marker on a line of its own:

    <!-- ai-sdlc-maven-update: {"pipeline":"ai-sdlc-maven-update","module":".","edits":[...]} -->

This module is the single definition of that marker (render_marker, parse_marker) and the editor
that applies it (apply_edits). The edit kinds:

- dependency: {"kind","coordinates","from","to"}. The literal <version> of the one declaration of
  group:artifact that has a version, in <dependencies> or <dependencyManagement><dependencies>.
- property: {"kind","property","from","to"}. The literal value of one <properties> entry that the
  pom reads only as the whole text of the <version> of dependencies and plugins (never the
  project's or the parent's own version).
- platform: {"kind","coordinates","from","to"} or with "property". A platform BOM import's literal
  <version>, or the property that the import alone reads (and build plugins of the BOM's groupId,
  such as quarkus-maven-plugin, which must move with the platform).
- bom-import: {"kind","coordinates","to","before"}. The advised family BOM, inserted as the first
  entry of <dependencyManagement><dependencies>, ahead of the platform BOM import `before`.

The editor locates elements with expat byte offsets and splices only the planned spans, so every
other byte of the pom (formatting, comments, ordering, line endings) is kept. It fails closed: an
ambiguous or unknown target, a `from` that does not match, malformed XML, a non-UTF-8 document, a
DOCTYPE or entity, or a result that does not re-read as exactly the planned values refuses with a
stable refusal code (REFUSALS) and a reason, and changes nothing.

Stdlib only and self-contained: the Tekton task maven-update runs this file as it is (a test keeps
the task's copy identical).
"""
import argparse
import difflib
import errno
import hashlib
import json
import os
import re
import stat
import sys
import tempfile
import unicodedata
import xml.parsers.expat

PIPELINE = 'ai-sdlc-maven-update'
MARKER_PREFIX = '<!-- ai-sdlc-maven-update: '
MARKER_SUFFIX = ' -->'
# Any spelling of the marker name: ASCII letters in any case (ASCII-only folding, so a reader in
# another language folds the same way), with any run of non-alphanumeric characters (spaces, colons,
# underscores, fullwidth punctuation) between its words. Outside the marker line a body holds none,
# so a near-miss second marker refuses the body instead of leaving a looser reader a different plan.
MARKER_NAME = re.compile(r'ai[\W_]*sdlc[\W_]*maven[\W_]*update', re.ASCII | re.IGNORECASE)
RESULT_SCHEMA = 'ai-sdlc.maven-update-result/v1'
MAX_EDITS = 8
MAX_POM_BYTES = 1024 * 1024
MAX_MARKER_BYTES = 4096
MAX_BODY_BYTES = 256 * 1024

# The intake's grammars (vuln_platform.COORDINATE/PACKAGE, the advised-override marker's version).
COORDINATE = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}')
VERSION = re.compile(r'[0-9][0-9A-Za-z._+-]{0,63}')
PROPERTY = re.compile(r'[A-Za-z][A-Za-z0-9_-]{0,99}(?:\.[A-Za-z0-9_-]{1,100}){0,15}')
# Names Maven resolves from sources a pom's <properties> do not control: a verbatim copy of
# vuln_platform.RESERVED_PROPERTY_PREFIXES and RESERVED_PROPERTY_NAMES (this file is self-contained;
# a test keeps the copies identical). Compared after ASCII lowering; the grammar is ASCII.
RESERVED_PREFIXES = ('project.', 'pom.', 'env.', 'settings.', 'session.', 'maven.', 'java.', 'javax.',
                     'jdk.', 'sun.', 'os.', 'user.', 'file.', 'line.', 'path.', 'awt.', 'native.',
                     'stdout.', 'stderr.', 'mojo.', 'plugin.', 'parent.', 'build.', 'basedir.',
                     'baseuri.', 'localrepository.', 'reactorprojects.', 'executedproject.')
RESERVED_NAMES = frozenset(('basedir', 'baseuri', 'project', 'pom', 'env', 'settings', 'session',
                            'localrepository', 'reactorprojects', 'executedproject', 'parent',
                            'version', 'groupid', 'artifactid', 'packaging', 'name', 'description', 'url',
                            'build', 'modelversion'))
# Stable machine-readable refusal codes of the result (result['refusal']); reason is prose.
REFUSALS = frozenset((
    'invalid-plan',           # the plan or marker is outside the contract
    'unreadable',             # pom.xml cannot be read
    'unsafe-path',            # a symbolic link, or not a plain directory or regular file
    'malformed-pom',          # not well-formed, not UTF-8, DOCTYPE, entity, CDATA, PI, prefixed, too large
    'unsupported-markup',     # a target element holds markup, a comment or a character reference
    'not-declared',           # the package is not declared in the pom (transitive)
    'managed-elsewhere',      # declared without a <version>: a parent or an imported BOM manages it
    'version-from-property',  # the declaration's <version> reads a property
    'interpolated',           # interpolated coordinates make a match unprovable
    'from-mismatch',          # the current value is not the plan's from
    'ambiguous',              # several declarations, definitions or elements could be the target
    'outside-scope',          # declared only in a profile or a plugin
    'wrong-kind',             # the target needs another edit kind
    'unknown-property',       # the property is not defined exactly once in <project><properties>
    'foreign-reader',         # the property is read other than the edit kind allows
    'not-imported',           # the BOM is not imported exactly once with a version
    'already-declared',       # the BOM to import is already declared
    'plugin-left-behind',     # a platform plugin pins the platform version literally
    'layout',                 # the insertion point does not start its own line
    'check-failed',           # the edited pom does not re-read as exactly the planned values
))
SEGMENT = re.compile(r'[A-Za-z0-9_.-]{1,100}')
KEYS = {
    'dependency': ('kind', 'coordinates', 'from', 'to'),
    'property': ('kind', 'property', 'from', 'to'),
    'platform': ('kind', 'coordinates', 'property', 'from', 'to'),
    'bom-import': ('kind', 'coordinates', 'to', 'before'),
}
OPTIONAL = {'platform': {'property'}}


class MarkerError(ValueError):
    pass


class EditError(ValueError):
    """A refusal: code is one of REFUSALS, the message a bounded reason."""

    def __init__(self, code, reason):
        assert code in REFUSALS, code
        super().__init__(reason)
        self.code = code


def valid_module(module):
    if module == '.':
        return True
    if not isinstance(module, str) or len(module) > 200:
        return False
    parts = module.split('/')
    return all(SEGMENT.fullmatch(p) and p.strip('.') and p.lower() != '.git' for p in parts)


def manifest_path(module):
    return 'pom.xml' if module == '.' else module + '/pom.xml'


def _package(value):
    if not isinstance(value, str) or value.count(':') != 1:
        return False
    group, artifact = value.split(':')
    return bool(COORDINATE.fullmatch(group) and COORDINATE.fullmatch(artifact))


def _version(value):
    return isinstance(value, str) and bool(VERSION.fullmatch(value)) and 'snapshot' not in value.lower()


def _property(value):
    """vuln_platform.editable_property, bounded: a plain POM property Maven substitutes for ${value}."""
    if not (isinstance(value, str) and len(value) <= 100 and PROPERTY.fullmatch(value)):
        return False
    lowered = value.lower()  # ASCII only, by the grammar
    return lowered not in RESERVED_NAMES and not lowered.startswith(RESERVED_PREFIXES)


def _edit(edit):
    if not isinstance(edit, dict) or not isinstance(edit.get('kind'), str) or edit['kind'] not in KEYS:
        raise MarkerError('an edit needs a kind among ' + ', '.join(sorted(KEYS)))
    kind = edit['kind']
    allowed, optional = set(KEYS[kind]), OPTIONAL.get(kind, set())
    if not set(edit) <= allowed or not allowed - optional <= set(edit):
        raise MarkerError(f'a {kind} edit has exactly the keys ' + ', '.join(KEYS[kind]))
    if 'coordinates' in edit and not _package(edit['coordinates']):
        raise MarkerError(f'invalid coordinates in a {kind} edit')
    if 'before' in edit and not _package(edit['before']):
        raise MarkerError('invalid before coordinates in a bom-import edit')
    if 'property' in edit and not _property(edit['property']):
        raise MarkerError(f'invalid or reserved property name in a {kind} edit')
    if 'from' in edit and not _version(edit['from']):
        raise MarkerError(f'invalid from version in a {kind} edit')
    if not _version(edit['to']):
        raise MarkerError(f'invalid to version in a {kind} edit')
    if edit.get('from') == edit['to']:
        raise MarkerError(f'a {kind} edit must change the version')
    if kind == 'bom-import' and edit['coordinates'] == edit['before']:
        raise MarkerError('a bom-import edit must import a BOM other than the one it precedes')
    return {key: edit[key] for key in KEYS[kind] if key in edit}


def _target(edit):
    if edit['kind'] == 'property' or (edit['kind'] == 'platform' and 'property' in edit):
        return ('property', edit['property'])
    return ('coordinates', edit['coordinates'])


def validate_plan(plan):
    """The canonical plan for a parsed marker object, or MarkerError."""
    if not isinstance(plan, dict) or set(plan) != {'pipeline', 'module', 'edits'}:
        raise MarkerError('the marker holds exactly pipeline, module and edits')
    if plan['pipeline'] != PIPELINE:
        raise MarkerError('the marker names another pipeline')
    if not valid_module(plan['module']):
        raise MarkerError('the module must be "." or a relative path without . or .. segments')
    edits = plan['edits']
    if not isinstance(edits, list) or not 1 <= len(edits) <= MAX_EDITS:
        raise MarkerError(f'the marker holds 1 to {MAX_EDITS} edits')
    canonical = [_edit(e) for e in edits]
    targets = [_target(e) for e in canonical] + [('coordinates', e['coordinates']) for e in canonical
                                                  if e['kind'] == 'platform' and 'property' in e]
    if len(set(targets)) != len(targets):
        raise MarkerError('two edits change the same coordinates or property')
    if sum(e['kind'] == 'bom-import' for e in canonical) > 1:
        raise MarkerError('at most one bom-import edit')
    return {'pipeline': PIPELINE, 'module': plan['module'], 'edits': canonical}


def render_marker(module, edits):
    """The marker line for a plan; MarkerError when the plan is invalid."""
    plan = validate_plan({'pipeline': PIPELINE, 'module': module, 'edits': edits})
    line = MARKER_PREFIX + json.dumps(plan, separators=(',', ':'), ensure_ascii=True) + MARKER_SUFFIX
    if len(line.encode()) > MAX_MARKER_BYTES:
        raise MarkerError('the marker exceeds its size bound')
    return line


def _pairs(pairs):
    keys = [key for key, _ in pairs]
    if len(set(keys)) != len(keys):
        raise MarkerError('duplicate key in the marker')
    return dict(pairs)


def parse_marker(body):
    """The canonical plan of the one marker in body, or MarkerError.

    The prefix must occur exactly once, on a line of its own (a trailing CR is allowed), no other
    line may spell the marker name in any ASCII case or with any separators (MARKER_NAME), and the
    line must be byte-identical to the marker rendered again from its plan."""
    if not isinstance(body, str):
        raise MarkerError('the body is not text')
    head = MARKER_PREFIX.rstrip()
    if body.count(head) != 1:
        raise MarkerError('the body holds no maven-update marker, or more than one')
    lines = body.split('\n')
    index = next(n for n, line in enumerate(lines) if head in line)
    line = lines[index]
    if any(MARKER_NAME.search(other) for n, other in enumerate(lines) if n != index):
        raise MarkerError('the body names the maven-update marker outside its one marker line')
    line = line[:-1] if line.endswith('\r') else line
    if not line.startswith(MARKER_PREFIX) or not line.endswith(MARKER_SUFFIX):
        raise MarkerError('the maven-update marker must be on a line of its own')
    if len(line.encode()) > MAX_MARKER_BYTES:
        raise MarkerError('the marker exceeds its size bound')
    try:
        plan = json.loads(line[len(MARKER_PREFIX):-len(MARKER_SUFFIX)], object_pairs_hook=_pairs)
    except (json.JSONDecodeError, RecursionError) as error:
        raise MarkerError('the marker is not valid JSON') from error
    plan = validate_plan(plan)
    if render_marker(plan['module'], plan['edits']) != line:
        raise MarkerError('the marker is not in canonical form')
    return plan


# -- The pom model: elements with byte offsets ---------------------------------------------------

class Node:
    __slots__ = ('name', 'parent', 'children', 'start', 'open_end', 'close_start', 'end', 'attributes', 'text')

    def __init__(self, name, parent, start, attributes):
        self.name, self.parent, self.start, self.attributes = name, parent, start, attributes
        self.children, self.text = [], []
        self.open_end = self.close_start = self.end = None

    def child(self, name):
        found = [c for c in self.children if c.name == name]
        if len(found) > 1:
            raise EditError('ambiguous', f'<{self.name}> holds more than one <{name}>')
        return found[0] if found else None

    def named(self, name):
        return [c for c in self.children if c.name == name]

    def path(self):
        parts, node = [], self
        while node is not None:
            parts.append(node.name)
            node = node.parent
        return '/'.join(reversed(parts))


def _tag_end(raw, index):
    """The offset after the '>' that closes the tag starting at index."""
    quote = None
    for position in range(index, len(raw)):
        byte = raw[position]
        if quote is not None:
            if byte == quote:
                quote = None
        elif byte in (0x22, 0x27):
            quote = byte
        elif byte == 0x3e:
            return position + 1
    raise EditError('malformed-pom', 'unterminated tag')


DECLARATION = re.compile(rb'<\?xml\b[^>]*\?>')
ENCODING = re.compile(rb'''\bencoding\s*=\s*["']([^"']*)["']''')


def parse_pom(raw):
    """The root <project> Node of raw, or EditError. Strict: UTF-8 without a byte-order mark, no
    DOCTYPE, entity, CDATA section or processing instruction, unprefixed element names."""
    if len(raw) > MAX_POM_BYTES:
        raise EditError('malformed-pom', 'pom.xml exceeds the size bound')
    if raw.startswith(b'\xef\xbb\xbf'):
        raise EditError('malformed-pom', 'pom.xml starts with a byte-order mark')
    try:
        raw.decode('utf-8')
    except UnicodeDecodeError as error:
        raise EditError('malformed-pom', 'pom.xml is not UTF-8') from error
    declaration = DECLARATION.match(raw)
    if declaration:
        encoding = ENCODING.search(declaration.group(0))
        if encoding and encoding.group(1).lower() not in (b'utf-8', b'utf8'):
            raise EditError('malformed-pom', 'pom.xml declares an encoding other than UTF-8')
    if b'<!DOCTYPE' in raw or b'<!ENTITY' in raw:
        raise EditError('malformed-pom', 'pom.xml holds a DOCTYPE or an entity declaration')
    parser = xml.parsers.expat.ParserCreate()
    stack, roots = [], []

    def refuse(reason):
        def handler(*_):
            raise EditError('malformed-pom', reason)
        return handler

    def start(name, attributes):
        if ':' in name:
            raise EditError('malformed-pom', f'prefixed element <{name}>')
        node = Node(name, stack[-1] if stack else None, parser.CurrentByteIndex, attributes)
        node.open_end = _tag_end(raw, node.start)
        (stack[-1].children if stack else roots).append(node)
        stack.append(node)

    def end(_name):
        node = stack.pop()
        if raw[node.open_end - 2:node.open_end] == b'/>':
            node.close_start = node.end = node.open_end
        else:
            node.close_start = parser.CurrentByteIndex
            node.end = _tag_end(raw, node.close_start)

    def text(data):
        if stack:
            stack[-1].text.append(data)

    parser.StartElementHandler, parser.EndElementHandler, parser.CharacterDataHandler = start, end, text
    parser.StartCdataSectionHandler = refuse('pom.xml holds a CDATA section')
    parser.ProcessingInstructionHandler = refuse('pom.xml holds a processing instruction')
    parser.StartDoctypeDeclHandler = refuse('pom.xml holds a DOCTYPE')
    parser.EntityDeclHandler = refuse('pom.xml declares an entity')
    parser.SkippedEntityHandler = refuse('pom.xml references an undefined entity')
    try:
        parser.Parse(raw, True)
    except xml.parsers.expat.ExpatError as error:
        raise EditError('malformed-pom', f'pom.xml is not well-formed XML (line {error.lineno})') from error
    if len(roots) != 1 or roots[0].name != 'project':
        raise EditError('malformed-pom', 'the root element is not <project>')
    return roots[0]


# Maven trims values with Java's String.trim (code points up to U+0020); str.strip() would also
# remove U+00A0, U+2007, U+3000 and others that Maven keeps (vuln_platform.JAVA_TRIM).
JAVA_TRIM = ''.join(chr(c) for c in range(0x21))


def _leaf(raw, node):
    """The text of a leaf element as Maven reads it (Java trim) and its byte span, or EditError. A
    value that still holds whitespace or a control, format or separator character after the trim
    is refused rather than guessed (vuln_platform._strict)."""
    if node.children or node.close_start == node.open_end:
        raise EditError('unsupported-markup', f'<{node.path()}> is not a plain text element')
    content = raw[node.open_end:node.close_start]
    if b'<' in content or b'&' in content:
        raise EditError('unsupported-markup', f'<{node.path()}> holds markup, a comment or a reference')
    value = content.decode('utf-8')
    stripped = value.strip(JAVA_TRIM)
    if any(c.isspace() or unicodedata.category(c)[0] in 'CZ' for c in stripped):
        raise EditError('unsupported-markup', f'<{node.path()}> holds whitespace or control characters that Maven '
                                              'does not trim')
    lead = len(value) - len(value.lstrip(JAVA_TRIM))
    start = node.open_end + len(value[:lead].encode())
    return stripped, (start, start + len(stripped.encode()))


def _text(raw, node):
    return _leaf(raw, node)[0] if node is not None else None


def _walk(node):
    """Every element under node in document order, iteratively: a deep but size-bounded pom must
    not exhaust the recursion limit."""
    stack = [node]
    while stack:
        current = stack.pop()
        yield current
        stack.extend(reversed(current.children))


def _dependencies(project):
    """Every <dependency> element in the pom, wherever it is."""
    return [n for n in _walk(project) if n.name == 'dependency' and n.parent is not None
            and n.parent.name == 'dependencies']


def _coordinates(raw, node):
    group, artifact = _text(raw, node.child('groupId')), _text(raw, node.child('artifactId'))
    for value in (group, artifact):
        if value is not None and '$' in value:
            raise EditError('interpolated', f'<{node.path()}> has interpolated coordinates, so no match can be proven')
    return f'{group}:{artifact}'


def _section(project, *names):
    node = project
    for name in names:
        node = node.child(name)
        if node is None:
            return None
    return node


def _is_import(raw, node):
    return _text(raw, node.child('scope')) == 'import' and _text(raw, node.child('type')) == 'pom'


def _references(raw, project, name):
    """Every element whose text, or any attribute, mentions ${name}."""
    token = '${' + name + '}'
    found = []
    for node in _walk(project):
        if any(token in value for value in node.attributes.values()):
            raise EditError('foreign-reader', f'an attribute of <{node.path()}> reads ${{{name}}}')
        if token in ''.join(node.text):
            found.append(node)
    return found


def _property_span(raw, project, name, expected):
    properties = _section(project, 'properties')
    entries = [] if properties is None else properties.named(name)
    if len(entries) != 1:
        raise EditError('unknown-property', f'the property {name} is not defined exactly once in <project><properties>')
    for node in _walk(project):
        if node.name == 'profile' and _section(node, 'properties') is not None \
                and _section(node, 'properties').named(name):
            raise EditError('ambiguous', f'a profile redefines the property {name}')
    value, span = _leaf(raw, entries[0])
    if value != expected:
        raise EditError('from-mismatch', f'the property {name} is {value!r}, not {expected}')
    return span


def _dependency_edit(raw, project, edit):
    managed = _section(project, 'dependencyManagement', 'dependencies')
    direct = _section(project, 'dependencies')
    matches = [n for n in _dependencies(project) if _coordinates(raw, n) == edit['coordinates']]
    versioned = [n for n in matches if n.child('version') is not None]
    if not matches:
        raise EditError('not-declared', f'{edit["coordinates"]} is not declared in this pom (a transitive dependency)')
    if not versioned:
        raise EditError('managed-elsewhere', f'{edit["coordinates"]} is declared without a <version>: a parent or an '
                                             'imported BOM manages it')
    if len(versioned) > 1:
        raise EditError('ambiguous', f'{edit["coordinates"]} is declared with a <version> more than once')
    node = versioned[0]
    if node.parent not in (managed, direct) or node.parent is None:
        raise EditError('outside-scope', f'{edit["coordinates"]} is declared outside <dependencies> and '
                                         '<dependencyManagement>')
    if _is_import(raw, node):
        raise EditError('wrong-kind', f'{edit["coordinates"]} is a BOM import; plan a platform edit')
    value, span = _leaf(raw, node.child('version'))
    if '$' in value:
        raise EditError('version-from-property', f'the <version> of {edit["coordinates"]} reads a property; plan a '
                                                 'property edit')
    if value != edit['from']:
        raise EditError('from-mismatch', f'{edit["coordinates"]} is at {value!r}, not {edit["from"]}')
    return [(span, edit['to'])]


# The model paths (below <project>, or below <project><profiles><profile>) whose <version> a
# property edit may move: dependency and plugin versions. Anything else, such as a reader inside
# a plugin's <configuration>, is foreign.
READER_PATHS = frozenset((
    ('dependencies', 'dependency', 'version'),
    ('dependencyManagement', 'dependencies', 'dependency', 'version'),
    ('build', 'plugins', 'plugin', 'version'),
    ('build', 'pluginManagement', 'plugins', 'plugin', 'version'),
    ('build', 'plugins', 'plugin', 'dependencies', 'dependency', 'version'),
    ('build', 'pluginManagement', 'plugins', 'plugin', 'dependencies', 'dependency', 'version'),
))


def _model_path(node):
    """The element names from below <project> down to node."""
    names = []
    while node is not None and node.parent is not None:
        names.append(node.name)
        node = node.parent
    return tuple(reversed(names))


def _version_reader(node):
    path = _model_path(node)
    if path[:2] == ('profiles', 'profile'):
        path = path[2:]
    return path in READER_PATHS


def _property_edit(raw, project, edit):
    """Every reader must be the whole <version> of a dependency or a plugin. Readers in profiles
    (profile dependencies and plugins) are such readers too and move with the property: Maven
    interpolates a profile with the same project property, and mvn verify gates the result."""
    name = edit['property']
    span = _property_span(raw, project, name, edit['from'])
    readers = _references(raw, project, name)
    if not readers:
        raise EditError('foreign-reader', f'the property {name} is read nowhere')
    for node in readers:
        if _text(raw, node) != '${' + name + '}' or not _version_reader(node):
            raise EditError('foreign-reader', f'the property {name} is read other than as the whole <version> of a '
                                              f'dependency or a plugin (in <{node.path()}>)')
    return [(span, edit['to'])]


def _imports(raw, project, coordinates):
    managed = _section(project, 'dependencyManagement', 'dependencies')
    if managed is None:
        raise EditError('not-imported', 'the pom has no <dependencyManagement><dependencies>')
    return managed, [n for n in managed.named('dependency')
                     if _coordinates(raw, n) == coordinates and _is_import(raw, n)]


def _plugins(project):
    """The <plugin> elements of <build><plugins> and <build><pluginManagement><plugins>."""
    found = []
    for path in (('build', 'plugins'), ('build', 'pluginManagement', 'plugins')):
        section = _section(project, *path)
        found += section.named('plugin') if section is not None else []
    return found


def _resolve(raw, project, node, default):
    """A leaf's literal text, or the literal value of the one property it reads as ${name}; None
    for anything else (vuln_platform resolves the same way)."""
    if node is None:
        return default
    value = _text(raw, node)
    reference = re.fullmatch(r'\$\{([A-Za-z0-9_.-]{1,100})\}', value)
    if reference:
        properties = _section(project, 'properties')
        entries = [] if properties is None else properties.named(reference.group(1))
        if len(entries) != 1:
            return None
        value = _text(raw, entries[0])
    return None if '$' in value else value


def _platform_edit(raw, project, edit, final=False):
    """final is set by the post-edit check: it re-reads the planned value without the plugin
    precondition, which a plugin already at the target version would fail."""
    _managed, found = _imports(raw, project, edit['coordinates'])
    if len(found) != 1:
        raise EditError('not-imported', f'{edit["coordinates"]} is not imported exactly once as a BOM')
    value, span = _leaf(raw, found[0].child('version')) if found[0].child('version') is not None else (None, None)
    if value is None:
        raise EditError('not-imported', f'the {edit["coordinates"]} import has no <version>')
    group = edit['coordinates'].split(':')[0]
    if 'property' not in edit:
        if value != edit['from']:
            raise EditError('from-mismatch', f'the {edit["coordinates"]} import is at {value!r}, not {edit["from"]}')
        # A plugin of the BOM's groupId (such as quarkus-maven-plugin) pinned at the same version must
        # move with the platform; a literal edit cannot move it, so the build would mix versions.
        for plugin in ([] if final else _walk(project)):
            if plugin.name == 'plugin' and plugin.child('version') is not None \
                    and _resolve(raw, project, plugin.child('groupId'), 'org.apache.maven.plugins') == group \
                    and _resolve(raw, project, plugin.child('version'), None) == edit['from']:
                raise EditError('plugin-left-behind', f'<{plugin.path()}> of {group} pins {edit["from"]} too, and a '
                                                      'literal platform edit would leave it behind')
        return [(span, edit['to'])]
    name = edit['property']
    if value != '${' + name + '}':
        raise EditError('wrong-kind', f'the {edit["coordinates"]} import does not read exactly ${{{name}}}')
    plugins = {id(n) for n in _plugins(project)}
    for node in _references(raw, project, name):
        reader = node.parent
        ok = node.name == 'version' and _text(raw, node) == '${' + name + '}' and (
            reader is found[0]
            or (id(reader) in plugins and _resolve(raw, project, reader.child('groupId'),
                                                   'org.apache.maven.plugins') == group))
        if not ok:
            raise EditError('foreign-reader', f'the property {name} is also read in <{node.path()}>')
    return [(_property_span(raw, project, name, edit['from']), edit['to'])]


def _bom_import_edit(raw, project, edit):
    managed, before = _imports(raw, project, edit['before'])
    if len(before) != 1:
        raise EditError('not-imported', f'{edit["before"]} is not imported exactly once as a BOM')
    if any(_coordinates(raw, n) == edit['coordinates'] for n in _dependencies(project)):
        raise EditError('already-declared', f'{edit["coordinates"]} is already declared in this pom')
    first = managed.named('dependency')[0]
    line_start = raw.rfind(b'\n', 0, first.start) + 1
    indent = raw[line_start:first.start]
    if indent.strip(b' \t'):
        raise EditError('layout', 'the first managed dependency does not start its own line')
    unit = b'  '
    if first.children:
        inner_start = raw.rfind(b'\n', 0, first.children[0].start) + 1
        inner = raw[inner_start:first.children[0].start]
        if inner.startswith(indent) and len(inner) > len(indent) and not inner.strip(b' \t'):
            unit = inner[len(indent):]
    newline = b'\r\n' if raw[line_start - 2:line_start] == b'\r\n' else b'\n'
    group, artifact = edit['coordinates'].split(':')
    lines = [b'<dependency>'] + [indent + unit + line.encode() for line in (
        f'<groupId>{group}</groupId>', f'<artifactId>{artifact}</artifactId>', f'<version>{edit["to"]}</version>',
        '<type>pom</type>', '<scope>import</scope>')] + [indent + b'</dependency>', indent]
    return [((first.start, first.start), newline.join(lines).decode())]


EDITORS = {'dependency': _dependency_edit, 'property': _property_edit, 'platform': _platform_edit,
           'bom-import': _bom_import_edit}


def _check(raw, plan):
    """Re-read the edited pom: every edit must now hold exactly its planned value."""
    project = parse_pom(raw)
    for edit in plan['edits']:
        if edit['kind'] == 'bom-import':
            managed, found = _imports(raw, project, edit['coordinates'])
            if len(found) != 1 or managed.named('dependency')[0] is not found[0] \
                    or _text(raw, found[0].child('version')) != edit['to']:
                raise EditError('check-failed', 'the edited pom does not hold the planned BOM import first')
        elif edit['kind'] == 'platform':
            _platform_edit(raw, project, dict(edit, **{'from': edit['to'], 'to': '0'}), final=True)
        else:
            EDITORS[edit['kind']](raw, project, dict(edit, **{'from': edit['to'], 'to': '0'}))


def apply_edits(raw, plan):
    """The edited bytes of a pom for a canonical plan, or EditError. Nothing outside the planned
    spans changes."""
    plan = validate_plan(plan)
    project = parse_pom(raw)
    splices = []
    for edit in plan['edits']:
        splices += EDITORS[edit['kind']](raw, project, edit)
    splices.sort(key=lambda s: s[0])
    for (left, right) in zip(splices, splices[1:]):
        if left[0][1] > right[0][0] or left[0] == right[0]:
            raise EditError('ambiguous', 'two edits change the same span')
    edited = raw
    for (start, end), value in reversed(splices):
        edited = edited[:start] + value.encode() + edited[end:]
    try:
        _check(edited, plan)
    except EditError as error:
        raise EditError('check-failed', f'the edited pom does not re-read as planned: {error}') from error
    return edited


def _lines(raw):
    """The lines of raw as git splits them: at b'\\n' only, each keeping its end. str.splitlines
    would also split at CR, U+2028, U+2029, NEL and other characters legal in XML text."""
    parts = raw.split(b'\n')
    lines = [part + b'\n' for part in parts[:-1]] + ([parts[-1]] if parts[-1] else [])
    return [line.decode('utf-8') for line in lines]


def unified_diff(before, after, path):
    """A git-style unified diff of one file, which `git apply` and the runtime's strict applier
    accept (including a last line without a newline)."""
    old, new = _lines(before), _lines(after)
    out = [f'diff --git a/{path} b/{path}\n']
    for line in difflib.unified_diff(old, new, f'a/{path}', f'b/{path}'):
        out.append(line)
        if not line.endswith('\n'):
            out.append('\n\\ No newline at end of file\n')
    return ''.join(out).encode('utf-8') if len(out) > 1 else b''


def _read_pom(source, module):
    """The pom path, bytes and stat, reading no symbolic link on the way. O_NONBLOCK keeps a FIFO
    planted as pom.xml from blocking the open; anything but a regular file refuses."""
    path = source
    for part in ([] if module == '.' else module.split('/')):
        path = os.path.join(path, part)
        if not stat.S_ISDIR(os.lstat(path).st_mode):
            raise EditError('unsafe-path', 'the module is not a plain directory')
    path = os.path.join(path, 'pom.xml')
    try:
        fd = os.open(path, os.O_RDONLY | getattr(os, 'O_NOFOLLOW', 0) | getattr(os, 'O_NONBLOCK', 0))
    except OSError as error:
        if error.errno == errno.ELOOP:
            raise EditError('unsafe-path', 'pom.xml is a symbolic link') from error
        raise
    with os.fdopen(fd, 'rb') as handle:
        info = os.fstat(handle.fileno())
        if not stat.S_ISREG(info.st_mode):
            raise EditError('unsafe-path', 'pom.xml is not a regular file')
        raw = handle.read(MAX_POM_BYTES + 1)
    return path, raw, info


def _write_pom(path, edited, info):
    """Replace the pom atomically: a temporary file in its directory, then os.replace, which
    renames over the directory entry and never follows a link. The entry must still be the regular
    file that was read (same device, inode and change time), so a swap after the read refuses."""
    directory = os.path.dirname(path)
    fd, temporary = tempfile.mkstemp(prefix='.pom.xml.', suffix='.tmp', dir=directory)
    try:
        with os.fdopen(fd, 'wb') as handle:
            handle.write(edited)
            handle.flush()
            os.fchmod(handle.fileno(), stat.S_IMODE(info.st_mode))
            os.fsync(handle.fileno())
        current = os.lstat(path)
        if not stat.S_ISREG(current.st_mode) or (current.st_dev, current.st_ino, current.st_ctime_ns) != (
                info.st_dev, info.st_ino, info.st_ctime_ns):
            raise EditError('unsafe-path', 'pom.xml changed after it was read')
        os.replace(temporary, path)
    except BaseException:
        try:
            os.unlink(temporary)
        except FileNotFoundError:
            pass
        raise


def run(source, plan, write=False):
    """Apply plan to source/<module>/pom.xml. Returns (result, diff); result['applied'] says
    whether the edit was made. Writes the pom only when write is set and every check passed."""
    result = {'schema': RESULT_SCHEMA, 'pipeline': PIPELINE, 'applied': False, 'manifest': None, 'edits': [],
              'diffBytes': 0, 'diffSHA256': None, 'refusal': None, 'reason': None}
    try:
        plan = validate_plan(plan)
        result['manifest'] = manifest_path(plan['module'])
        result['edits'] = plan['edits']
        path, raw, info = _read_pom(source, plan['module'])
        edited = apply_edits(raw, plan)
        diff = unified_diff(raw, edited, result['manifest'])
        if write:
            _write_pom(path, edited, info)
    except MarkerError as error:
        result.update(refusal='invalid-plan', reason=str(error)[:300])
        return result, b''
    except EditError as error:
        result.update(refusal=error.code, reason=str(error)[:300])
        return result, b''
    except OSError:
        result.update(refusal='unreadable', reason='pom.xml cannot be read or written')
        return result, b''
    result.update(applied=True, diffBytes=len(diff), diffSHA256=hashlib.sha256(diff).hexdigest())
    return result, diff


def _plan_from_args(args):
    if args.plan is not None:
        try:
            return json.loads(args.plan, object_pairs_hook=_pairs)
        except (json.JSONDecodeError, RecursionError) as error:
            raise MarkerError('the plan is not valid JSON') from error
    with open(args.marker_file, 'rb') as handle:
        body = handle.read(MAX_BODY_BYTES + 1)
    if len(body) > MAX_BODY_BYTES:
        raise MarkerError('the marker file exceeds its size bound')
    body = body.decode('utf-8', 'strict')
    return parse_marker(body)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    commands = parser.add_subparsers(dest='command', required=True)
    for name in ('apply', 'check'):
        command = commands.add_parser(name)
        given = command.add_mutually_exclusive_group(required=True)
        given.add_argument('--plan', help='the marker JSON object')
        given.add_argument('--marker-file', help='a file (such as an issue body) holding the marker line')
        if name == 'apply':
            command.add_argument('--source', required=True, help='the repository checkout')
            command.add_argument('--write', action='store_true', help='write the edited pom.xml')
            command.add_argument('--diff', help='write the unified diff here')
            command.add_argument('--result', help='write the JSON result here (default: stdout)')
    args = parser.parse_args(argv)
    try:
        plan = validate_plan(_plan_from_args(args))
    except (MarkerError, UnicodeDecodeError, OSError) as error:
        reason = str(error)[:300] if isinstance(error, MarkerError) else 'the marker cannot be read'
        print(json.dumps({'schema': RESULT_SCHEMA, 'applied': False, 'refusal': 'invalid-plan', 'reason': reason}),
              file=sys.stderr)
        return 2
    if args.command == 'check':
        print(json.dumps(plan, separators=(',', ':')))
        return 0
    result, diff = run(args.source, plan, write=args.write)
    if args.diff:
        with open(args.diff, 'wb') as handle:
            handle.write(diff)
    text = json.dumps(result, separators=(',', ':'))
    if args.result:
        with open(args.result, 'w', encoding='utf-8') as handle:
            handle.write(text)
    else:
        print(text)
    return 0 if result['applied'] else 1


if __name__ == '__main__':
    sys.exit(main())
