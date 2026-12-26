"""Platform (BOM) upgrades for BOM-managed Maven dependency findings (issue #1497).

A Maven module that imports a platform bill of materials (scope import,
type pom), such as the Quarkus BOM, gets most of its versions from it. A
vulnerable package that the module does not declare with its own version is
fixed by moving the BOM to a release that manages a fixed version, not by a
per-package pin. This module computes that release deterministically, with
no model:

- prepare() reads each module's pom.xml (from a file or the repository at the
  indexed commit) and, for each BOM import whose version is a literal or a
  property defined in the pom, reads the BOM's maven-metadata.xml and POMs
  from one configured Maven repository: HTTPS only, no redirects, bounded
  size, count and time (or a local repository directory for air-gapped
  installations and tests). Any read or parse failure drops the module from
  the platform path with a warning: its findings keep the per-package path.
- select() picks, among the BOM's releases in the installed major line that
  are newer than the installed one, the release that fixes the most
  findings, and the lowest such release.

Invariants (everything else fails closed):

- Versions: only the strict grammar VERSION_GRAMMAR (numbers, optionally a
  Final, jre or android qualifier) is ranked or compared, by one comparator
  (compare). A finding whose installed, fixed or managed version is outside
  it is not fixable by a platform upgrade.
- Coordinates: every groupId, artifactId and property name that reaches a
  decision or an issue matches COORDINATE after property resolution. Unknown
  coordinates cannot establish absence: a module pom with any interpolated
  dependency coordinate (other than a BOM import's version property), or a
  BOM with an interpolated managed coordinate, is refused.
- XML: one strict path (parse_xml) for the module pom, the BOM POMs and the
  metadata: UTF-8 only (no byte-order mark, no other declared encoding, no
  undecodable bytes), no DTD or entity declaration, bounded size.
- Structure: a singleton element that appears twice is ambiguous and raises
  PlatformError (a missing one is simply absent).
- One management key: Maven manages groupId:artifactId:type:classifier, while
  a finding names only groupId:artifactId. Coverage is claimed for a finding
  only when its package has exactly one key (type jar, no classifier) across
  the module (dependencies, dependencyManagement, profiles, plugin
  dependencies) and every BOM read (installed and candidates, used or not),
  and the module does not own it: no explicit version (declared), no
  versionless management entry of its own, no exclusion that matches it
  (wildcards included), no build extension of it. Anything else is refused
  per package with "coverage cannot be proven" (analyze_pom refused and
  exclusions, Managed.variants, assign).
- Effective model: coverage is claimed only from dependencyManagement that
  Maven would apply exactly as read, whatever profiles are active. The
  planner never emulates parent inheritance, profile activation, nested BOM
  imports or relocation; a model where any of them could change what a BOM
  manages, or what a module pins, is refused (check_bom_model,
  check_module_model):
  - BOM (the installed one and every candidate alike): modelVersion 4.0.0,
    no parent, only known top-level elements, no relocation, no managed entry
    of scope import (or with an interpolated scope), and every profile holds
    only elements that cannot touch dependencyManagement (id, activation,
    build, ...), so a profile's activation never needs evaluating.
  - Module pom: modelVersion 4.0.0, no parent, and no profile with
    dependencyManagement (a profile-scoped pin or BOM import).

Rendering and arming live in vuln_issues (render_platform_upgrade, plan).
"""
import functools
import os
from pathlib import Path
import re
import unicodedata
import xml.etree.ElementTree as ET
import xml.parsers.expat

DEFAULT_REPOSITORY = 'https://repo1.maven.org/maven2'
REPOSITORY_URL = re.compile(r'https://[A-Za-z0-9.-]{1,253}(?::[0-9]{1,5})?(?:/[A-Za-z0-9._~%+-]{1,200}){0,8}/?')
COORDINATE = re.compile(r'[A-Za-z0-9_.-]{1,100}')
PACKAGE = re.compile(r'[A-Za-z0-9_.-]{1,100}:[A-Za-z0-9_.-]{1,100}')
PROPERTY_REF = re.compile(r'\$\{([A-Za-z0-9_.-]{1,100})\}')
# The only versions ranked or compared: 1 to 5 numeric segments, optionally one release qualifier
# (Final) or build flavor of one release line (jre, android), as Quarkus (3.33.2.1, 4.1.140.Final),
# Jackson and Guava (33.7.2-jre) publish them. Maven orders "-1" below ".1" and has qualifier rules
# this module does not reimplement, so any other form is refused rather than guessed.
VERSION_GRAMMAR = re.compile(r'(0|[1-9][0-9]{0,8})(?:\.(0|[1-9][0-9]{0,8})){0,4}(?:[.-](Final|jre|android))?')
MAX_MANIFEST_BYTES = 1024 * 1024
MAX_POM_BYTES = 4 * 1024 * 1024
MAX_METADATA_BYTES = 1024 * 1024
MAX_IMPORTS = 8
DEFAULT_MAX_CANDIDATES = 64
FETCH_SECONDS = 30
DEPENDENCY_FIELDS = ('groupId', 'artifactId', 'version', 'type', 'scope', 'classifier')
XML_DECLARATION = re.compile(r'<\?xml\b[^>]*\?>')
DECLARED_ENCODING = re.compile(r'''\bencoding\s*=\s*["']([^"']*)["']''')


class PlatformError(ValueError):
    """A manifest, BOM or metadata read failed or is outside the supported shape. Messages carry
    validated coordinates and paths only, never response bodies."""


# ---------------------------------------------------------------- versions

def valid_version(version):
    return isinstance(version, str) and bool(VERSION_GRAMMAR.fullmatch(version))


def _version_key(version):
    numbers = [int(n) for n in re.findall(r'[0-9]+', version)]
    while numbers and numbers[-1] == 0:
        numbers.pop()
    return numbers


def _ordered(left, right):
    """compare, with the version string as a stable tie-break for equal releases (1.1 and 1.1.0), so
    ranking never depends on set or input order."""
    return compare(left, right) or (left > right) - (left < right)


def compare(left, right):
    """The one comparator for ranking and fix checks, on VERSION_GRAMMAR versions only: numeric
    segments in order, trailing zeros ignored; Final is the release itself and jre/android are
    flavors of the same release (33.7.2-jre meets 33.7.2-android). Raises PlatformError otherwise."""
    if not (valid_version(left) and valid_version(right)):
        raise PlatformError('version outside the supported grammar')
    a, b = _version_key(left), _version_key(right)
    return (a > b) - (a < b)


def major(version):
    return int(re.match(r'[0-9]+', version).group()) if valid_version(version) else None


def candidates(versions, installed):
    """Releases of the installed major line newer than the installed one, ascending. Only
    VERSION_GRAMMAR versions qualify, so Alpha, Beta, milestone, CR, RC, SNAPSHOT and any other
    qualified form never do."""
    if not valid_version(installed):
        raise PlatformError('the installed BOM version is outside the supported grammar')
    line = major(installed)
    found = {v for v in versions if valid_version(v) and major(v) == line and compare(v, installed) > 0}
    return sorted(found, key=functools.cmp_to_key(_ordered))


# ---------------------------------------------------------------- XML

POM_NAMESPACE = 'http://maven.apache.org/POM/4.0.0'
XSI_NAMESPACE = 'http://www.w3.org/2001/XMLSchema-instance'
# The attributes of the Maven 4.0.0 model outside plugin configuration (inheritance flags only).
MODEL_ATTRIBUTES = {
    'project': frozenset(('child.project.url.inherit.append.path',)),
    'scm': frozenset(('child.scm.connection.inherit.append.path', 'child.scm.developerConnection.inherit.append.path',
                      'child.scm.url.inherit.append.path')),
    'site': frozenset(('child.site.url.inherit.append.path',)),
}
REFERENCE = re.compile(r'&([^;\s]{0,32});?')
PREDEFINED = frozenset(('amp', 'lt', 'gt', 'quot', 'apos'))
COMMENT = re.compile(r'<!--.*?-->', re.S)


def check_canonical_pom(raw, text, what):
    """The canonical XML subset the planner reasons about; any POM outside it is refused, because
    Maven's non-namespace-aware reader and ElementTree can read the same bytes differently.

    Read lexically (expat with namespace processing off, so qualified names stay raw): element
    names unprefixed; on <project> only xmlns (the POM 4.0.0 namespace), xmlns:xsi (the XSI
    namespace), xsi:schemaLocation and the model's inheritance flag; elsewhere only the model's
    inheritance flags (scm, site), and unprefixed attributes inside a <configuration> subtree
    (combine.children and plugin-defined ones); no CDATA section, processing instruction or
    DOCTYPE; no character or entity reference other than the five predefined ones."""
    def refuse(reason):
        raise PlatformError(f'{what} is outside the canonical POM subset ({reason}); coverage cannot be proven')

    for match in REFERENCE.finditer(COMMENT.sub('', text)):
        if match.group(1) not in PREDEFINED or not match.group(0).endswith(';'):
            refuse('a character or entity reference other than the five predefined ones')
    stack = []

    def start(name, attributes):
        if ':' in name:
            refuse('a prefixed element')
        # The configuration state is inherited per level, so no ancestor walk per element.
        configuration = (stack[-1] if stack else False) or name == 'configuration'
        for key, value in attributes.items():
            if not stack and name == 'project' and (
                    (key == 'xmlns' and value == POM_NAMESPACE) or (key == 'xmlns:xsi' and value == XSI_NAMESPACE)
                    or key == 'xsi:schemaLocation'):
                continue
            if key in MODEL_ATTRIBUTES.get(name, ()) and value in ('true', 'false'):
                continue
            if configuration and ':' not in key and not key.startswith('xmlns'):
                continue
            refuse('an attribute outside the model')
        stack.append(configuration)

    def forbid(reason):
        return lambda *args: refuse(reason)

    parser = xml.parsers.expat.ParserCreate()
    parser.StartElementHandler = start
    parser.EndElementHandler = lambda name: stack.pop()
    parser.StartCdataSectionHandler = forbid('a CDATA section')
    parser.ProcessingInstructionHandler = forbid('a processing instruction')
    parser.StartDoctypeDeclHandler = forbid('a DOCTYPE')
    try:
        parser.Parse(raw, True)
    except xml.parsers.expat.ExpatError:
        raise PlatformError(f'{what} is not well-formed XML') from None


def parse_xml(raw, limit, what, pom=False):
    """The one XML path: bounded, UTF-8 only, no DTD or entity declaration, well-formed, and for a
    POM the canonical subset (check_canonical_pom)."""
    if not isinstance(raw, (bytes, bytearray)) or len(raw) > limit:
        raise PlatformError(f'{what} exceeds the size bound')
    raw = bytes(raw)
    if raw[:3] == b'\xef\xbb\xbf' or raw[:2] in (b'\xff\xfe', b'\xfe\xff') or b'\x00' in raw:
        raise PlatformError(f'{what} is not plain UTF-8 (byte-order mark or NUL)')
    try:
        text = raw.decode('utf-8', errors='strict')
    except UnicodeDecodeError:
        raise PlatformError(f'{what} is not valid UTF-8') from None
    declaration = XML_DECLARATION.match(text)
    if declaration:
        encoding = DECLARED_ENCODING.search(declaration.group())
        if encoding and encoding.group(1).lower() not in ('utf-8', 'utf8'):
            raise PlatformError(f'{what} declares an encoding other than UTF-8')
    upper = text.upper()
    if '<!DOCTYPE' in upper or '<!ENTITY' in upper:
        raise PlatformError(f'{what} declares a DTD or entity')
    if pom:
        check_canonical_pom(raw, text, what)
    try:
        return ET.fromstring(raw)
    except (ET.ParseError, ValueError):
        raise PlatformError(f'{what} is not well-formed XML') from None


def _local(tag):
    return tag.rsplit('}', 1)[-1] if isinstance(tag, str) else ''


def _children(node, name):
    return [c for c in node if _local(c.tag) == name]


def _one(node, name, where):
    """The single child element name, None when absent; two are ambiguous and raise."""
    if node is None:
        return None
    found = _children(node, name)
    if len(found) > 1:
        raise PlatformError(f'{where} has more than one <{name}>')
    return found[0] if found else None


def _path(node, where, *names):
    for name in names:
        node = _one(node, name, where)
        if node is None:
            return None
    return node


# Maven's XML reader (Xpp3, trimming on) trims with Java String.trim(): only characters up to U+0020.
# Python's str.strip() also removes U+00A0, U+2007, U+3000 and others, which would read "&#160;jar"
# as "jar" where Maven keeps a different type, so the one trim is java_trim.
JAVA_TRIM = ''.join(chr(c) for c in range(0x21))


def java_trim(text):
    return text.strip(JAVA_TRIM)


def _text(node):
    """An element's text as Maven reads it (java_trim), None when absent or structured."""
    if node is None or len(node):
        return None
    return java_trim(node.text or '')


def _unsafe(text):
    """Whether a trimmed value still holds whitespace or a control, format or separator character
    (U+00A0, U+2007, U+202F, U+FEFF, U+3000, U+0085, an inner space...)."""
    return any(c.isspace() or unicodedata.category(c)[0] in 'CZ' for c in text)


def _strict(node, where):
    """_text for a coordinate, type, classifier, scope or version: a value that java_trim leaves with
    whitespace or control characters is refused rather than guessed."""
    text = _text(node)
    if text is not None and _unsafe(text):
        raise PlatformError(f'{where} has a coordinate or version with whitespace or control characters that Maven '
                            'does not trim')
    return text


def _default(text, default):
    """Maven's default for an absent element only: an empty element keeps its (empty) value."""
    return default if text is None else text


def _leaf(node, name, where):
    return _strict(_one(node, name, where), where)


def _properties(root, where):
    """project/properties as name -> value; a property defined twice is ambiguous and raises."""
    properties = {}
    node = _one(root, 'properties', where)
    for prop in node if node is not None else []:
        name = _local(prop.tag)
        if name in properties:
            raise PlatformError(f'{where} defines a property more than once')
        properties[name] = _text(prop)
    return properties


# ---------------------------------------------------------------- module pom

# A BOM version "${name}" is editable only when name is a plain POM property: Maven resolves model
# fields (project.*, pom.*), the base directory, build timestamp, environment, settings, session,
# user (-D) and Java system properties from sources the pom's <properties> do not control (several
# of them before the pom's properties), so editing a same-named property would not move the BOM.
# The name must match EDITABLE_PROPERTY and must not be, or start with, a reserved name
# (case-insensitive, since environment names are on some platforms).
EDITABLE_PROPERTY = re.compile(r'[A-Za-z][A-Za-z0-9_-]*(?:\.[A-Za-z0-9_-]+)*')
RESERVED_PROPERTY_PREFIXES = ('project.', 'pom.', 'env.', 'settings.', 'session.', 'maven.', 'java.', 'javax.',
                              'jdk.', 'sun.', 'os.', 'user.', 'file.', 'line.', 'path.', 'awt.', 'native.',
                              'stdout.', 'stderr.', 'mojo.', 'plugin.', 'parent.', 'build.', 'basedir.',
                              'baseuri.', 'localrepository.', 'reactorprojects.', 'executedproject.')
RESERVED_PROPERTY_NAMES = frozenset(('basedir', 'baseuri', 'project', 'pom', 'env', 'settings', 'session',
                                     'localrepository', 'reactorprojects', 'executedproject', 'parent',
                                     'version', 'groupid', 'artifactid', 'packaging', 'name', 'description', 'url',
                                     'build', 'modelversion'))


def editable_property(name):
    """Whether a pom <properties> entry named name is what Maven substitutes for ${name}."""
    lowered = name.lower() if isinstance(name, str) else ''
    return (bool(EDITABLE_PROPERTY.fullmatch(name or '')) and lowered not in RESERVED_PROPERTY_NAMES
            and not lowered.startswith(RESERVED_PROPERTY_PREFIXES))


def analyze_pom(raw):
    """The BOM imports and the dependencies declared with a version in one pom.xml.

    Returns {'imports': [...], 'declared': {'group:artifact', ...}, 'editable': {...},
    'unusable': [reason, ...]}.
    editable holds the declared packages with exactly one versioned declaration, which is in
    project/dependencies or project/dependencyManagement (not a BOM import).
    An import is usable when no unusable import precedes it, its groupId and artifactId resolve to
    COORDINATE literals, and its version is a VERSION_GRAMMAR literal or exactly "${name}", where
    name is defined once in project/properties with such a literal and is read nowhere else but
    as the version of this import or of a build plugin of the BOM's own groupId whose artifactId
    resolves to a COORDINATE literal (the platform's Maven plugin moves with it)."""
    where = 'The manifest'
    root = parse_xml(raw, MAX_MANIFEST_BYTES, where, pom=True)
    if _local(root.tag) != 'project':
        raise PlatformError('The manifest is not a Maven project')
    check_module_model(root, where)
    properties = _properties(root, where)

    def resolve(text):
        if text is None:
            return None
        match = PROPERTY_REF.fullmatch(text)
        if match:
            text = properties.get(match.group(1))
        return text if text is not None and COORDINATE.fullmatch(text) else None

    # Unknown coordinates cannot establish absence: a dependency anywhere in the pom (profiles and
    # plugin dependencies included) whose coordinates are interpolated could be any package, pinned
    # or not, so the module is refused rather than its interpolation resolved. The one exception is
    # the version "${name}" of a BOM import in project/dependencyManagement, whose property the
    # platform shape below checks.
    managed = _path(root, where, 'dependencyManagement', 'dependencies')
    top_imports = {id(d) for d in (_children(managed, 'dependency') if managed is not None else [])
                   if _leaf(d, 'scope', where) == 'import' and _leaf(d, 'type', where) == 'pom'}
    top_managed = {id(d) for d in (_children(managed, 'dependency') if managed is not None else [])
                   if id(d) not in top_imports}
    direct = _one(root, 'dependencies', where)
    top_direct = {id(d) for d in (_children(direct, 'dependency') if direct is not None else [])}
    declared, refused = set(), {}
    # How often each package is declared with a version, and whether one of those is in
    # project/dependencies or project/dependencyManagement (not a BOM import): the deterministic
    # Maven update (maven_update) edits only a package declared so exactly once.
    versioned, top_versioned = {}, set()
    for dependency in root.iter():
        if _local(dependency.tag) != 'dependency':
            continue
        values, nodes = {}, {}
        for field in DEPENDENCY_FIELDS:
            node = _one(dependency, field, where)
            value = _strict(node, where)
            if node is not None and (value is None or '$' in value):
                if (field == 'version' and id(dependency) in top_imports and value is not None
                        and PROPERTY_REF.fullmatch(value)):
                    continue
                raise PlatformError('The manifest declares a dependency with interpolated or structured coordinates; '
                                    'unknown coordinates cannot establish that a package is not pinned')
            values[field], nodes[field] = value, node
        package = f'{values.get("groupId")}:{values.get("artifactId")}'
        if _one(dependency, 'version', where) is not None:
            declared.add(package)
            versioned[package] = versioned.get(package, 0) + 1
            if id(dependency) in top_direct or id(dependency) in top_managed:
                top_versioned.add(package)
        elif id(dependency) in top_managed:
            # A management entry of the module without a version: the module, not the BOM, owns the key.
            refused.setdefault(package, f'{package} is managed without a version in the manifest')
        if not default_key(nodes, values):
            # Another management key of the same groupId:artifactId (type aliases such as test-jar or
            # ejb-client included): a finding names only groupId:artifactId, so it cannot be told apart.
            refused.setdefault(package, f'{package} has a variant with a non-default type or classifier in the manifest')

    # A build extension is resolved with its own version, outside dependencyManagement.
    for extension in root.iter():
        if _local(extension.tag) == 'extension' and _one(extension, 'artifactId', where) is not None:
            pair = [_default(_leaf(extension, 'groupId', where), 'org.apache.maven.plugins'),
                    _leaf(extension, 'artifactId', where)]
            if any(v is None or not COORDINATE.fullmatch(v) for v in pair):
                raise PlatformError('The manifest declares a build extension with interpolated, structured or empty '
                                    'coordinates; unknown coordinates cannot establish what it resolves')
            package = f'{pair[0]}:{pair[1]}'
            refused.setdefault(package, f'{package} is a build extension in the manifest, outside dependencyManagement')

    # Exclusions remove a package from a path, so the module, not the BOM, decides whether and where it
    # resolves. Wildcards are kept as patterns; interpolated or structured exclusions are unknown.
    exclusions = []
    for exclusion in root.iter():
        if _local(exclusion.tag) != 'exclusion':
            continue
        pair = tuple(_leaf(exclusion, f, where) for f in ('groupId', 'artifactId'))
        if any(v is None or not (v == '*' or COORDINATE.fullmatch(v)) for v in pair):
            raise PlatformError('The manifest declares an exclusion with interpolated, structured or missing coordinates; '
                                'unknown coordinates cannot establish what it removes')
        exclusions.append(pair)

    # Validate the build structure used to recognize platform plugins (duplicates are ambiguous).
    build = _one(root, 'build', where)
    for section in (build, _one(build, 'pluginManagement', where)):
        plugins = _one(section, 'plugins', where)
        for plugin in _children(plugins, 'plugin') if plugins is not None else []:
            for name in ('groupId', 'artifactId', 'version'):
                _one(plugin, name, where)

    imports, unusable, imported = [], [], []
    for dependency in _children(managed, 'dependency') if managed is not None else []:
        if _leaf(dependency, 'scope', where) != 'import' or _leaf(dependency, 'type', where) != 'pom':
            continue
        group = resolve(_leaf(dependency, 'groupId', where))
        artifact = resolve(_leaf(dependency, 'artifactId', where))
        text = _leaf(dependency, 'version', where)
        name = f'{group}:{artifact}' if group and artifact else 'with non-literal coordinates'
        # Every import's coordinates, usable or not (None when not literal): an advised override may
        # add a BOM only when no import already is, or could be, that BOM.
        imported.append(f'{group}:{artifact}' if group and artifact else None)
        if unusable:
            # The first import that manages a package wins: what an unusable import manages is unknown,
            # so no later import can be assumed to control a package.
            unusable.append(f'the BOM import {name} follows an unusable import')
            continue
        if not group or not artifact or text is None:
            unusable.append(f'the BOM import {name} has no literal coordinates or version')
            continue
        entry = {'groupId': group, 'artifactId': artifact, 'version': None, 'property': None, 'plugins': [],
                 'element': dependency}
        reference = PROPERTY_REF.fullmatch(text)
        if reference is None:
            if not valid_version(text):
                unusable.append(f'the BOM import {name} version is outside the supported grammar')
                continue
            entry['version'] = text
        else:
            prop = reference.group(1)
            value = properties.get(prop)
            if not editable_property(prop):
                unusable.append(f'the BOM import {name} version property {prop} is a reserved Maven expression name '
                                '(model, environment, settings or system) that a POM property may not control; '
                                'coverage cannot be proven')
                continue
            if not valid_version(value):
                unusable.append(f'the BOM import {name} version property {prop} is not defined in the pom with a '
                                'literal version of the supported grammar')
                continue
            plugins = _property_readers(root, prop, dependency, group, resolve)
            if plugins is None:
                unusable.append(f'the BOM import {name} version property {prop} is also read outside the import '
                                'and the platform plugins, or a platform plugin has no literal artifactId')
                continue
            entry.update(version=value, property=prop, plugins=plugins)
        imports.append(entry)
    if len(imports) > MAX_IMPORTS:
        raise PlatformError('The manifest imports too many BOMs')
    for entry in imports:
        del entry['element']
    editable = {p for p in top_versioned if versioned[p] == 1}
    return {'imports': imports, 'declared': declared, 'editable': editable, 'unusable': unusable,
            'refused': refused, 'exclusions': exclusions, 'imported': imported}


def _property_readers(root, prop, bom, group, resolve):
    """The build plugins (group:artifact, COORDINATE literals) that read prop as their version, or
    None when any text, attribute or element name other than the definition, the import's version
    and those plugin versions mentions it, or such a plugin's artifactId is not a literal."""
    ref, plugins = '${' + prop + '}', set()
    plugin_parents = (['project', 'build', 'plugins', 'plugin'],
                      ['project', 'build', 'pluginManagement', 'plugins', 'plugin'])
    where = 'The manifest'

    def visit(node, parent, depth, prefix):
        # prefix: the element names from the root, kept only to the depth the checks read (6).
        name = _local(node.tag)
        if prop in node.tag and (depth, prefix) != (3, ('project', 'properties', prop)):
            return False
        if any(prop in k or prop in v for k, v in node.attrib.items()) or prop in (node.tail or ''):
            return False
        if prop in (node.text or ''):
            if java_trim(node.text or '') != ref or len(node) or name != 'version':
                return False
            if parent is bom:
                pass
            elif (depth in (5, 6) and list(prefix[:-1]) in plugin_parents
                  and resolve(_default(_leaf(parent, 'groupId', where), 'org.apache.maven.plugins')) == group):
                artifact = resolve(_leaf(parent, 'artifactId', where))
                if artifact is None:
                    return False
                plugins.add(f'{group}:{artifact}')
            else:
                return False
        return True

    # Iterative (an explicit stack) with a bounded prefix, so a deeply nested but size-bounded pom
    # exhausts neither recursion nor memory.
    stack = [(root, None, 1, (_local(root.tag),))]
    while stack:
        node, parent, depth, prefix = stack.pop()
        if not visit(node, parent, depth, prefix):
            return None
        stack.extend((c, node, depth + 1, prefix + (_local(c.tag),) if depth < 6 else prefix) for c in reversed(node))
    return sorted(plugins)


# ---------------------------------------------------------------- effective model

MODEL_VERSION = '4.0.0'
# The top-level elements of the 4.0.0 model that cannot change the dependencyManagement a BOM exports
# to an importer, once relocation, profiles and nested imports are checked. Anything else (parent, a
# newer model's mixins, an unknown element) refuses the BOM.
BOM_TOP_LEVEL = frozenset((
    'modelVersion', 'groupId', 'artifactId', 'version', 'packaging', 'name', 'description', 'url',
    'inceptionYear', 'organization', 'licenses', 'developers', 'contributors', 'mailingLists', 'prerequisites',
    'scm', 'issueManagement', 'ciManagement', 'distributionManagement', 'properties', 'dependencyManagement',
    'dependencies', 'repositories', 'pluginRepositories', 'build', 'reporting', 'modules', 'profiles'))
# The profile elements that cannot change a BOM's exported dependencyManagement. A profile holding
# only these is inert for coverage whether or not it is active, so its activation is never
# evaluated; any other element (dependencyManagement first of all) refuses the BOM. Properties are
# inert because interpolation is never resolved: a managed version that reads one is unknown, and an
# interpolated coordinate or scope refuses the BOM.
BOM_PROFILE_INERT = frozenset((
    'id', 'activation', 'build', 'reporting', 'modules', 'repositories', 'pluginRepositories', 'dependencies',
    'properties'))


def _element_names(node):
    return {_local(c.tag) for c in node if isinstance(c.tag, str)}


def _model_version(root, where):
    if _leaf(root, 'modelVersion', where) != MODEL_VERSION:
        raise PlatformError(f'{where} is not a Maven {MODEL_VERSION} model; coverage cannot be proven')


def _profiles(root):
    return [p for section in _children(root, 'profiles') for p in _children(section, 'profile')]


def check_module_model(root, where):
    """Refuse a module pom whose effective dependencyManagement depends on what the planner does not
    read: a parent POM (its pins win over the module's imports) or a profile with
    dependencyManagement (a profile-scoped pin or BOM import, whose activation is not evaluated)."""
    _model_version(root, where)
    if _children(root, 'parent'):
        raise PlatformError(f'{where} inherits from a parent POM, whose dependencyManagement is not read; '
                            'coverage cannot be proven')
    if any(_children(profile, 'dependencyManagement') for profile in _profiles(root)):
        raise PlatformError(f'{where} has a profile with dependencyManagement (a pin or BOM import whose activation '
                            'is not evaluated); coverage cannot be proven')


def check_bom_model(root, what):
    """Refuse a BOM whose exported dependencyManagement may differ from its own top-level list as
    read (BOM_TOP_LEVEL, BOM_PROFILE_INERT, no relocation). Nested imports: managed_versions."""
    _model_version(root, what)
    unknown = _element_names(root) - BOM_TOP_LEVEL
    if unknown:
        # Element names are input and never echoed; parent is named because it is the common case.
        detail = 'inherits from a parent POM' if unknown == {'parent'} else 'declares an element outside the model'
        raise PlatformError(f'{what} {detail}, which can change what it manages; coverage cannot be proven')
    if any(_children(section, 'relocation') for section in _children(root, 'distributionManagement')):
        raise PlatformError(f'{what} is relocated; coverage cannot be proven')
    if any(_element_names(profile) - BOM_PROFILE_INERT for profile in _profiles(root)):
        raise PlatformError(f'{what} has a profile that can change its dependencyManagement (profile activation is '
                            'not evaluated); coverage cannot be proven')


# ---------------------------------------------------------------- BOM and metadata

def default_key(nodes, texts):
    """Whether a dependency element has Maven's default management key: no type element or exactly
    "jar", and no classifier element at all (an empty or blank classifier is the distinct key "jar:")."""
    return (nodes['type'] is None or texts['type'] == 'jar') and nodes['classifier'] is None


class Managed(dict):
    """group:artifact -> version for the default management key (type jar, no classifier), plus
    variants: the group:artifact pairs the BOM also manages under another type or classifier."""

    def __init__(self, *args, **kwargs):
        super().__init__(*args, **kwargs)
        self.variants = set()


def managed_versions(raw, what):
    """group:artifact -> version from a BOM's own dependencyManagement, refused unless that list is
    exactly what Maven exports to an importer (check_bom_model; a nested import). Entries with a classifier
    or a non-jar type are skipped. Interpolation is never resolved: an interpolated groupId,
    artifactId, type or classifier refuses the BOM, and a version outside VERSION_GRAMMAR
    (interpolated included) is recorded as unknown (None), so it never counts as a fix. A
    duplicated singleton element or a package managed twice is ambiguous and raises."""
    root = parse_xml(raw, MAX_POM_BYTES, what, pom=True)
    if _local(root.tag) != 'project':
        raise PlatformError(f'{what} is not a Maven project')
    check_bom_model(root, what)
    _properties(root, what)  # validated for duplicates; never used to resolve interpolation
    managed = Managed()
    section = _path(root, what, 'dependencyManagement', 'dependencies')
    for dependency in _children(section, 'dependency') if section is not None else []:
        # Presence, not truthiness: an empty element is a value Maven keeps (an empty classifier makes the
        # key "jar:", not "jar"), so absent and empty are never merged.
        nodes = {f: _one(dependency, f, what) for f in DEPENDENCY_FIELDS}
        texts = {f: _strict(n, what) for f, n in nodes.items()}
        for field in ('groupId', 'artifactId', 'type', 'classifier', 'scope'):
            if nodes[field] is not None and texts[field] is None:
                raise PlatformError(f'{what} manages a package with structured coordinates')
            if '$' in (texts[field] or ''):
                # An interpolated coordinate could be any package, including one listed literally, and an
                # interpolated scope could be import: it cannot establish what the BOM manages, so the
                # BOM is refused.
                raise PlatformError(f'{what} manages a package with interpolated coordinates')
        if texts['scope'] == 'import':
            # A nested BOM import manages packages this list does not show, and it is not walked.
            raise PlatformError(f'{what} imports another BOM, which is not read; coverage cannot be proven')
        group, artifact, version = texts['groupId'], texts['artifactId'], texts['version']
        if not (group is not None and artifact is not None and COORDINATE.fullmatch(group)
                and COORDINATE.fullmatch(artifact)):
            # An entry whose package cannot be named could be any package: it cannot establish absence.
            raise PlatformError(f'{what} manages a package without literal coordinates')
        if not default_key(nodes, texts):
            # Another management key of the package (groupId:artifactId:type:classifier): recorded, so a
            # finding that names only groupId:artifactId is never claimed for it.
            managed.variants.add(f'{group}:{artifact}')
            continue
        # Interpolation is not resolved: an interpolated version is unknown (never a fix, never shown).
        version = version if valid_version(version) else None
        key = f'{group}:{artifact}'
        if key in managed:
            raise PlatformError(f'{what} manages a package more than once')
        managed[key] = version if isinstance(version, str) else None
    return managed


def metadata_versions(raw, group, artifact):
    what = f'The metadata of {group}:{artifact}'
    root = parse_xml(raw, MAX_METADATA_BYTES, what)
    if _local(root.tag) != 'metadata':
        raise PlatformError(f'{what} is malformed')
    versions = _path(root, what, 'versioning', 'versions')
    found = [_text(v) for v in _children(versions, 'version')] if versions is not None else []
    if not found or len(found) > 5000:
        raise PlatformError(f'{what} lists no versions')
    return [v for v in found if valid_version(v)]


class MavenRepository:
    """Bounded reads of one Maven repository: an HTTPS base URL (no redirects; see
    vuln_fetch.download_report) or a local directory in repository layout."""

    def __init__(self, base=DEFAULT_REPOSITORY, directory=None, max_reads=DEFAULT_MAX_CANDIDATES + 2 * MAX_IMPORTS,
                 download=None):
        if directory is None and not (isinstance(base, str) and REPOSITORY_URL.fullmatch(base)):
            raise PlatformError('The Maven repository must be an https:// URL without query or credentials')
        self.base, self.directory, self.reads, self.max_reads = base.rstrip('/'), directory, 0, max_reads
        self._download = download

    def _read(self, parts, limit, what):
        self.reads += 1
        if self.reads > self.max_reads:
            raise PlatformError('Maven repository reads exceeded the bound')
        if any(not COORDINATE.fullmatch(p) or '..' in p for p in parts):
            raise PlatformError('Invalid Maven coordinate in a repository path')
        relative = '/'.join(parts)
        if self.directory is not None:
            base = os.path.realpath(self.directory)
            target = os.path.realpath(os.path.join(base, relative))
            if not target.startswith(base + os.sep):
                raise PlatformError(f'{what} is outside the Maven repository directory')
            try:
                with open(target, 'rb') as handle:  # bounded even if the file grows after any size check
                    raw = handle.read(limit + 1)
                if len(raw) > limit:
                    raise PlatformError(f'{what} exceeds the size bound')
                return raw
            except OSError:
                raise PlatformError(f'{what} is not readable from the Maven repository directory') from None
        download = self._download
        if download is None:
            import vuln_fetch
            download = vuln_fetch.download_report
        try:
            return download(f'{self.base}/{relative}', what=what, max_bytes=limit, accept='application/xml',
                            seconds=FETCH_SECONDS)
        except Exception as error:  # FetchError: host and status only
            raise PlatformError(str(error)) from None

    def versions(self, group, artifact):
        raw = self._read(group.split('.') + [artifact, 'maven-metadata.xml'], MAX_METADATA_BYTES,
                         f'The metadata of {group}:{artifact}')
        return metadata_versions(raw, group, artifact)

    def managed(self, group, artifact, version):
        if not valid_version(version):
            raise PlatformError(f'{group}:{artifact} version is outside the supported grammar')
        what = f'The POM of {group}:{artifact}:{version}'
        raw = self._read(group.split('.') + [artifact, version, f'{artifact}-{version}.pom'], MAX_POM_BYTES, what)
        return managed_versions(raw, what)


# ---------------------------------------------------------------- Maven command-line configuration

MAX_MAVEN_CONFIG_BYTES = 64 * 1024
# .mvn/maven.config holds command-line options Maven applies to every build. User properties (-D,
# --define) override pom properties such as the BOM version property, -s/-gs bring settings profiles
# whose properties are injected into the model, and -P/-f/-pl change what is built. Only options
# that cannot change the model are accepted; anything else (or anything unparsable) refuses.
SAFE_MAVEN_OPTIONS = frozenset((
    '-B', '--batch-mode', '-e', '--errors', '-X', '--debug', '-q', '--quiet', '-ntp', '--no-transfer-progress',
    '-U', '--update-snapshots', '-o', '--offline', '-V', '--show-version', '-C', '--strict-checksums', '-c',
    '--lax-checksums', '-fae', '--fail-at-end', '-ff', '--fail-fast', '-fn', '--fail-never', '-nsu',
    '--no-snapshot-updates', '--color=never', '--color=always', '--color=auto'))
THREADS = re.compile(r'(?:-T|--threads=)?[1-9][0-9]{0,3}(?:\.[0-9]{1,3})?C?')


def maven_config_reason(raw):
    """None when a .mvn/maven.config holds only options that cannot change the model, else the
    reason it refuses the platform upgrade."""
    if not isinstance(raw, (bytes, bytearray)) or len(raw) > MAX_MAVEN_CONFIG_BYTES:
        return '.mvn/maven.config exceeds the size bound'
    try:
        text = bytes(raw).decode('utf-8', errors='strict')
    except UnicodeDecodeError:
        return '.mvn/maven.config is not valid UTF-8'
    tokens = text.split()  # Maven 3.9 reads one option per line; older versions split on whitespace
    for index, token in enumerate(tokens):
        if token in SAFE_MAVEN_OPTIONS:
            continue
        if THREADS.fullmatch(token) and (token[0] == '-' or (index and tokens[index - 1] in ('-T', '--threads'))):
            continue
        if token in ('-T', '--threads') and index + 1 < len(tokens) and THREADS.fullmatch(tokens[index + 1]):
            continue
        return ('.mvn/maven.config sets an option that can change the build model (user properties such as -D or '
                '--define override pom properties)')
    return None


# ---------------------------------------------------------------- findings

def module_dir(manifest):
    return manifest.rsplit('/', 1)[0] if '/' in manifest else '.'


def eligible(finding):
    """Whether a finding can be considered for a platform upgrade of its manifest: a parsed Maven
    dependency (group:artifact coordinates) of an existing pom.xml that is the root of the
    finding's module, with one installed version and a fixed version. Versions are checked
    against the grammar by assign(), which records a reason."""
    if finding['category'] != 'dependency' or finding['triage']['method'] != 'deterministic':
        return False
    c = finding['component']
    manifest, fixed, versions = c['manifest'], c['fixedVersion'], c['versions']
    if (c['ecosystem'] != 'maven' or not PACKAGE.fullmatch(c['name']) or not manifest
            or manifest.rsplit('/', 1)[-1] != 'pom.xml' or finding['correlation']['pathExists'] is not True
            or len(versions) != 1 or fixed is None):
        return False
    directory = manifest.rsplit('/', 1)[0] if '/' in manifest else None
    return finding['module'] == directory


def manifests_needed(findings):
    return sorted({f['component']['manifest'] for f in findings if eligible(f)})


def prepare(findings, read_manifest, repository, max_candidates=DEFAULT_MAX_CANDIDATES, override_boms=None,
            override_dependents=None):
    """The platform context of each manifest with eligible findings:
    {manifest: {'declared': set, 'boms': [{groupId, artifactId, installed, property, plugins,
    installedManaged, candidates: [[version, managed], ...]}]}}, and warnings. A manifest whose
    pom, BOM or metadata cannot be read gets no context (its findings keep today's path); an
    unusable import is skipped with a warning.

    With override_boms ({groupId: 'group:artifact'} of official family BOMs; advisedOverride in the
    intake policy), each manifest's context also gets 'overrides' (advised_overrides): the family
    BOM read at each advised fixed version of the findings no candidate release fixes, at most
    MAX_OVERRIDES reads per run. override_dependents ({groupId: [pattern, ...]}; advisedOverride.dependents,
    default DEFAULT_OVERRIDE_DEPENDENTS) names the platform-managed artifacts built against each family:
    every BOM import's installed managed list is matched against it (override_dependents_of)."""
    context, warnings, budget = {}, [], {'reads': 0}
    if override_dependents is None:
        override_dependents = DEFAULT_OVERRIDE_DEPENDENTS
    by_manifest = {}
    for finding in findings:
        if eligible(finding):
            by_manifest.setdefault(finding['component']['manifest'], []).append(finding)
    for manifest, members in sorted(by_manifest.items()):
        names = {f['component']['name'] for f in members}
        try:
            pom = analyze_pom(read_manifest(manifest))
            refused = {n: r for n, r in pom['refused'].items() if n in names}
            for name in sorted(names):
                group, artifact = name.split(':', 1)
                if any(g in ('*', group) and a in ('*', artifact) for g, a in pom['exclusions']):
                    refused.setdefault(name, f'{name} is matched by an exclusion in the manifest')
            boms, platforms = [], []

            def note_variants(managed, label):
                for name in sorted(managed.variants & names):
                    refused.setdefault(name, f'{name} has a variant with a non-default type or classifier in {label}')

            for entry in pom['imports']:
                installed = repository.managed(entry['groupId'], entry['artifactId'], entry['version'])
                note_variants(installed, f'{entry["artifactId"]} {entry["version"]}')
                # Every import's installed managed list, used or not: an advised override is imported ahead
                # of all of them, so any of them can manage an artifact built against the family.
                platforms.append((f'{entry["groupId"]}:{entry["artifactId"]}', entry['version'], installed))
                relevant = names - pom['declared']
                if not relevant & set(installed):
                    continue
                releases = candidates(repository.versions(entry['groupId'], entry['artifactId']), entry['version'])
                if len(releases) > max_candidates:
                    raise PlatformError(f'{entry["groupId"]}:{entry["artifactId"]} has {len(releases)} newer releases '
                                        f'in its major line, above the bound of {max_candidates}')
                read = []
                for version in releases:
                    managed = repository.managed(entry['groupId'], entry['artifactId'], version)
                    note_variants(managed, f'{entry["artifactId"]} {version}')
                    read.append([version, {n: m for n, m in sorted(managed.items()) if n in names}])
                boms.append({'groupId': entry['groupId'], 'artifactId': entry['artifactId'],
                             'installed': entry['version'], 'property': entry['property'], 'plugins': entry['plugins'],
                             'installedManaged': {n: installed[n] for n in sorted(names & set(installed))},
                             'candidates': read})
            context[manifest] = {'declared': pom['declared'], 'editable': pom['editable'], 'boms': boms,
                                 'unusable': pom['unusable'], 'refused': refused}
            for reason in pom['unusable']:
                warnings.append(f'{manifest}: platform upgrade skips {reason}')
        except PlatformError as error:
            warnings.append(f'{manifest}: platform upgrade not planned, {error}; its findings keep the per-package path')
            continue
        if override_boms:
            context[manifest]['overrides'] = advised_overrides(members, pom, context[manifest], repository,
                                                               override_boms, budget, platforms,
                                                               override_dependents)
    return {'manifests': context, 'warnings': warnings}


# ---------------------------------------------------------------- advised dependency overrides

# Official BOMs of package families (issue #1531): {groupId: 'group:artifact'}. An advised override
# imports the family's BOM at the advised version ahead of the platform BOM, so the whole family
# moves together (an explicit entry for one artifact would leave its siblings on the platform's
# version). Only BOMs that manage nothing outside their own groupId qualify (advised_overrides).
DEFAULT_OVERRIDE_BOMS = {'io.opentelemetry': 'io.opentelemetry:opentelemetry-bom'}
MAX_OVERRIDES = 8

# Platform-managed artifacts built against a family's internals (reviewed mapping): {family groupId:
# [group:artifact pattern, ...]}, a trailing * in either part matching any suffix. A platform BOM that
# manages one of them pins it at the version it was built and tested with, and the override moves the
# family under it. Recorded case: io.quarkus:quarkus-opentelemetry of quarkus-bom 3.33.5 calls
# io.opentelemetry.exporter.internal.ExporterBuilderUtil.validateEndpoint(String), an internal API that
# changed in 1.67.0: with opentelemetry-bom 1.67.0 imported first, Quarkus fails to start (NoSuchMethodError). An override whose platform
# manages a dependent is armed only with a matching advisedOverride.compatible entry
# (vuln_issues.override_compatibility).
DEFAULT_OVERRIDE_DEPENDENTS = {
    'io.opentelemetry': ['io.quarkus:quarkus-opentelemetry*', 'io.quarkus:quarkus-micrometer-opentelemetry*',
                         'io.opentelemetry.instrumentation:*'],
}
DEPENDENT_PATTERN = re.compile(r'[A-Za-z0-9_.-]{0,100}\*?:[A-Za-z0-9_.-]{0,100}\*?')


def dependent_pattern(pattern):
    """Whether pattern is an advisedOverride.dependents entry: group:artifact, each part a literal or a
    prefix ending in *, and neither part empty."""
    return (isinstance(pattern, str) and bool(DEPENDENT_PATTERN.fullmatch(pattern))
            and all(pattern.split(':', 1)))


def _part_matches(pattern, value):
    return value.startswith(pattern[:-1]) if pattern.endswith('*') else value == pattern


def override_dependents_of(group, platforms, override_dependents, unusable=()):
    """The platform-managed dependents of the family group: [{'platform', 'platformVersion',
    'artifacts'}] for each BOM import (platforms: [(group:artifact, installed version, Managed)])
    whose installed release manages (default key or a variant) an artifact outside the family that
    matches an override_dependents[group] pattern, artifacts sorted by pattern order then name. An
    unusable import (unusable: analyze_pom's reasons) manages unknown artifacts, so with patterns for
    the family it is one entry with platform None: absence of a dependent cannot be proven."""
    patterns = override_dependents.get(group) or []
    if not patterns:
        return []
    found = []
    for coordinates, version, managed in platforms:
        keys = sorted(set(managed) | managed.variants)
        artifacts = []
        for pattern in patterns:
            pg, pa = pattern.split(':', 1)
            artifacts += [k for k in keys if k.split(':', 1)[0] != group and k not in artifacts
                          and _part_matches(pg, k.split(':', 1)[0]) and _part_matches(pa, k.split(':', 1)[1])]
        if artifacts:
            found.append({'platform': coordinates, 'platformVersion': version, 'artifacts': artifacts})
    if unusable:
        found.append({'platform': None, 'platformVersion': None, 'artifacts': [], 'reason': unusable[0]})
    return found


def override_candidates(members, manifest_context, override_boms):
    """{family BOM coordinates: [finding, ...]}: the findings whose first managing BOM import is
    usable (assign) but no candidate release of it manages a fixed version, and whose groupId has
    an official BOM in override_boms."""
    families = {}
    for finding in members:
        index, _ = assign(finding, manifest_context)
        if index is None:
            continue
        bom = manifest_context['boms'][index]
        if any(fixes(managed.get(finding['component']['name']), finding) for _, managed in bom['candidates']):
            continue
        coordinates = override_boms.get(finding['component']['name'].split(':', 1)[0])
        if coordinates is not None:
            families.setdefault(coordinates, []).append(finding)
    return families


def advised_overrides(members, pom, manifest_context, repository, override_boms, budget=None, platforms=(),
                      override_dependents=None):
    """{family BOM coordinates: override} for the findings of one manifest that only an advised
    override can fix (override_candidates). An override is {'bom', 'findings', 'reason', 'versions'}.
    reason is None when the family can have an override at all, else why not (the findings keep the
    per-package path):

    - the manifest already imports a BOM with those coordinates, or an import whose coordinates are
      not literal (it could be that BOM);
    - the manifest declares a package of the family with its own version, a versionless management
      entry or another key of it (the module, not the BOM, would select it).

    The version to import is not chosen here: findings is every candidate, before the intake's
    filters and gates, and the target must come only from the findings the issue covers
    (vuln_issues.plan_overrides, select_override). So versions is {fixed version: read} for each
    distinct advised fixed version of the family, a read being {'managed': {package: version or None},
    'packages', 'reason'}: managed has a key for every package of the manifest's findings in the family
    that the BOM manages, with None when its version is unknown (interpolated) or only a variant is
    managed; a package the BOM does not manage has no key: the family BOM at that version, with reason None or why it cannot be used:

    - the BOM cannot be read, or is outside the model check_bom_model accepts (no parent, no nested
      import, no relocation, inert profiles), or the read bound is spent: MAX_OVERRIDES family BOM reads
      per run, counted in budget ({'reads': n}, shared by prepare across manifests), so the reads the
      intake grants for overrides never take the platform path's;
    - it manages any package outside its own groupId (it would move more than the family).

    Whether it fixes every covered finding is decided with the covered findings (select_override).

    dependents is override_dependents_of the family: the platform-managed artifacts built against it.
    Whether the platform and family versions are known compatible depends on the version to import, so
    it is decided when the override is planned (vuln_issues.override_compatibility)."""
    families = override_candidates(members, manifest_context, override_boms)
    override_dependents = DEFAULT_OVERRIDE_DEPENDENTS if override_dependents is None else override_dependents
    overrides = {}
    budget = {'reads': 0} if budget is None else budget
    for count, (coordinates, family) in enumerate(sorted(families.items())):
        group, artifact = coordinates.split(':', 1)
        # Every package of the manifest's findings in the family, not only the override's: the
        # planner also checks the packages a platform upgrade covers (vuln_issues.plan_overrides).
        names = sorted({f['component']['name'] for f in members if f['component']['name'].split(':', 1)[0] == group})
        entry = {'bom': coordinates, 'findings': [f['fingerprint'] for f in family], 'reason': None, 'versions': {},
                 'dependents': override_dependents_of(group, platforms, override_dependents, pom.get('unusable') or ())}
        overrides[coordinates] = entry
        family_owned = sorted(p for p in set(pom['declared']) | set(pom['refused']) if p.split(':', 1)[0] == group)
        if count >= MAX_OVERRIDES:
            entry['reason'] = f'more than {MAX_OVERRIDES} advised overrides in one manifest'
        elif coordinates in pom['imported']:
            entry['reason'] = f'the manifest already imports {coordinates}; its version moves by a platform upgrade instead'
        elif None in pom['imported']:
            entry['reason'] = 'the manifest has a BOM import with non-literal coordinates, which could be the family BOM'
        elif family_owned:
            entry['reason'] = (f'the manifest declares {family_owned[0]} itself, so the family BOM would not select '
                               'its version')
        if entry['reason'] is not None:
            continue
        versions = sorted({f['component']['fixedVersion'] for f in family}, key=functools.cmp_to_key(_ordered))
        for version in versions:
            read = {'managed': {}, 'packages': 0, 'reason': None}
            entry['versions'][version] = read
            if budget['reads'] >= MAX_OVERRIDES:
                read['reason'] = f'more than {MAX_OVERRIDES} family BOM reads in one run'
                continue
            budget['reads'] += 1
            try:
                managed = repository.managed(group, artifact, version)
            except PlatformError as error:
                read['reason'] = f'the family BOM cannot be read ({error})'
                continue
            outside = sorted(p for p in set(managed) | managed.variants if p.split(':', 1)[0] != group)
            if outside:
                read['reason'] = (f'{coordinates} {version} manages {outside[0]}, outside the {group} family, so it '
                                  'would move more than the advised packages')
            else:
                # Presence is kept apart from value: a package the BOM manages at an unknown version
                # (a property, which is never resolved) or only under another key (a variant) is
                # present with the value None; a package it does not manage has no key at all.
                read.update(managed={n: managed.get(n) for n in names if n in managed or n in managed.variants},
                            packages=len(managed))
    return overrides


def select_override(override, covered):
    """The advised override for exactly the covered findings (a subset of override['findings'] that
    passed the intake's filters): {'bom', 'version', 'managed', 'familyManaged', 'packages', 'reason', 'dependents'}. The version is
    the highest advised fixed version among the covered findings only, so a finding that is filtered
    out or not covered never moves it. familyManaged is the read's managed map: a key for every family
    package among the manifest's findings that the BOM manages (value None: managed at an unknown
    version), none for a package it does not manage. reason is None, or why the family BOM at that version cannot
    be used: the family's reason, the read's reason, or a covered package it does not manage at its
    fixed version or later. dependents is the family's (advised_overrides), for the compatibility gate."""
    target = max((f['component']['fixedVersion'] for f in covered), key=functools.cmp_to_key(_ordered))
    selected = {'bom': override['bom'], 'version': target, 'managed': {}, 'familyManaged': {}, 'packages': 0,
                'reason': override['reason'], 'dependents': list(override.get('dependents') or [])}
    if selected['reason'] is not None:
        return selected
    read = override['versions'].get(target)
    if read is None:
        selected['reason'] = f'{override["bom"]} {target} was not read'
    elif read['reason'] is not None:
        selected['reason'] = read['reason']
    else:
        unfixed = [f['component']['name'] for f in covered if not fixes(read['managed'].get(f['component']['name']), f)]
        if unfixed:
            selected['reason'] = (f'{override["bom"]} {target} does not manage {unfixed[0]} at its fixed version or '
                                  'later')
        else:
            selected.update(managed={f['component']['name']: read['managed'][f['component']['name']] for f in covered},
                            familyManaged=dict(read['managed']), packages=read['packages'])
    return selected


def assign(finding, manifest_context):
    """(BOM index, None) for a finding the manifest's first managing BOM import controls, or
    (None, reason) when it stays on the per-package path."""
    c = finding['component']
    name, installed, fixed = c['name'], c['versions'][0], c['fixedVersion']
    if name in manifest_context['declared']:
        return None, f'{name} is declared with its own version in {c["manifest"]}'
    if name in manifest_context.get('refused', {}):
        # One management key per package (type jar, no classifier) that only the BOM controls, or no claim.
        return None, f'{manifest_context["refused"][name]}; coverage cannot be proven'
    if not (valid_version(installed) and valid_version(fixed)):
        return None, f'the installed or fixed version of {name} is outside the supported version grammar'
    if compare(fixed, installed) <= 0:
        return None, f'the fixed version of {name} is not above the installed one'
    for index, bom in enumerate(manifest_context['boms']):
        if name not in bom['installedManaged']:
            continue
        managed = bom['installedManaged'][name]
        if not valid_version(managed):
            return None, (f'{bom["artifactId"]} {bom["installed"]} manages {name} at a version outside the supported '
                          'version grammar')
        if compare(managed, installed) != 0:
            return None, (f'{bom["artifactId"]} {bom["installed"]} manages {name} {managed}, not the installed '
                          f'{installed}, so another declaration selects it')
        return index, None
    return None, f'no usable BOM import of {c["manifest"]} manages {name}'


def fixes(managed, finding):
    """Whether a managed version fixes a finding (both in the grammar, by compare)."""
    fixed = finding['component']['fixedVersion']
    return valid_version(managed) and valid_version(fixed) and compare(managed, fixed) >= 0


def select(bom, findings):
    """The lowest candidate release that fixes the most findings: (version, fixed fingerprints),
    or (None, empty) when no candidate fixes any. Ranking and fix checks use compare only."""
    best, chosen = 0, (None, frozenset())
    ordered = sorted((c for c in bom['candidates'] if valid_version(c[0])),
                     key=functools.cmp_to_key(lambda a, b: _ordered(a[0], b[0])))
    for version, managed in ordered:
        fixed = frozenset(f['fingerprint'] for f in findings if fixes(managed.get(f['component']['name']), f))
        if len(fixed) > best:
            best, chosen = len(fixed), (version, fixed)
    return chosen


def managed_at(bom, version, name):
    """A managed version for display: only VERSION_GRAMMAR values, otherwise None."""
    if version == bom['installed']:
        value = bom['installedManaged'].get(name)
    else:
        value = next((managed.get(name) for candidate, managed in bom['candidates'] if candidate == version), None)
    return value if valid_version(value) else None
