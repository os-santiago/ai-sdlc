"""Deterministic dependency dispositions: not affected, or already fixed (#1732).

A dependency advisory names a package and the version that fixes it. Before any generation, the
module's resolved dependency set decides whether a change is needed at all:

- the module does not resolve the package: disposition not_affected, VEX justification
  component_not_present;
- every resolved version of the package is at or above the fixed version: not_affected,
  vulnerable_code_not_present (the fixed version is already in use, for example managed by a
  platform BOM);
- otherwise the advisory is affected and the flow continues (the deterministic Maven update,
  #1570, or generation).

The advisory only says what to check. The decision comes from the resolved dependency data: the
output of `maven-dependency-plugin:list` for the module on the base revision, which resolves the
whole tree (transitive dependencies, BOM imports, parents, exclusions and every scope). Anything
the check cannot prove ends as `undetermined`, never as not_affected: a failed or truncated
resolution, a malformed listing, a configuration that narrows the listing (check_effective_pom), a
run whose overrides changed what resolves (check_baseline), a profile the build environment decides
(check_profiles), a module mismatch, a version whose order against the fixed
version depends on a qualifier or a separator (decide_version), an absent package next to a
possible relocation or sibling (related_artifacts), or a package the issue names but no finding
states (unchecked_packages). Relocations to unrelated names and shaded copies are invisible to a
dependency listing; the record claims nothing about them.

Advisory sources (parse_advisory):

- a machine-readable marker, one canonical line of its own:

      <!-- ai-sdlc-dependency-check: {"ecosystem":"maven","module":"...","packages":[{"advisories":[...],
           "coordinates":"group:artifact","fixed":"1.10.0","installed":"1.9"}]} -->

  (on one line; "installed" is optional). The intake does not file it yet: it keeps only the fix of
  the affected range its finding matched, which is no global threshold (see below);
- a plain issue's reported finding, one quoted line per package in a fixed grammar (FINDING):

      > rest-villains: CVE-2022-42889 critical, package org.apache.commons:commons-text@1.9, fixed in 1.10.0.

"fixed" is read as a global threshold: every version at or above it is fixed. An advisory whose
fixes are per release branch (for example Log4j's 2.3.1 and 2.12.2 next to 2.15.0) must state the
lowest version from which every later version is fixed, or the check would count a later, still
vulnerable branch as fixed. A source that cannot state that threshold must not name the package.

Outputs (decide): a disposition record (RESULT_SCHEMA) with the evidence per package, an OpenVEX
statement for a not_affected disposition (vex_document) and a fixed-template issue comment
(render_comment) built only from validated tokens, never from advisory or issue prose.

Stdlib only and self-contained, like maven_update: a later catalog task can embed this file as it
is.
"""
import argparse
import datetime
import hashlib
import html
import json
import os
import re
import stat
import sys
import unicodedata
import xml.etree.ElementTree as ElementTree

RESULT_SCHEMA = 'ai-sdlc.dependency-disposition/v1'
MARKER_PREFIX = '<!-- ai-sdlc-dependency-check: '
MARKER_SUFFIX = ' -->'
# Any spelling of the marker name (ASCII-only folding, any separators), as maven_update.MARKER_NAME:
# outside its one line a body holds none, so a near-miss second marker refuses the body.
MARKER_NAME = re.compile(r'ai[\W_]*sdlc[\W_]*dependency[\W_]*check', re.ASCII | re.IGNORECASE)
COMMENT_MARKER = '<!-- ai-sdlc:dependency-disposition v1 -->'
RESOLVER = 'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:list'
# The independent count of the same run (check_complete): the same plugin's tree goal.
TREE_RESOLVER = 'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:tree'
# The effective POM of the same run (check_effective_pom): what configures both goals.
EFFECTIVE_POM_RESOLVER = 'org.apache.maven.plugins:maven-help-plugin:3.6.0:effective-pom'
# Every editable parameter of maven-dependency-plugin 3.8.1's list and tree goals, as its plugin
# descriptor (META-INF/maven/plugin.xml) declares them; a test compares this set with the
# descriptor's, kept as fixtures/vulnerability-intake/dependency-disposition/
# maven-dependency-plugin-3.8.1-list-tree-parameters.json. A pom <configuration> wins over -D, so any
# of them configured for the plugin could narrow both goals alike, which the cross-check cannot see.
DEPENDENCY_PLUGIN = 'maven-dependency-plugin'
DEPENDENCY_PLUGIN_PARAMETERS = frozenset((
    # list
    'appendOutput', 'classifier', 'excludeArtifactIds', 'excludeClassifiers', 'excludeGroupIds', 'excludeReactor',
    'excludeScope', 'excludeTransitive', 'excludeTypes', 'includeArtifactIds', 'includeClassifiers',
    'includeGroupIds', 'includeParents', 'includeScope', 'includeTypes', 'markersDirectory',
    'outputAbsoluteArtifactFilename', 'outputEncoding', 'outputFile', 'outputScope', 'overWriteIfNewer',
    'overWriteReleases', 'overWriteSnapshots', 'prependGroupId', 'silent', 'skip', 'skipDuringIncrementalBuild',
    'sort', 'type',
    # tree (appendOutput, outputEncoding, outputFile and skip are shared)
    'excludes', 'includes', 'outputType', 'scope', 'tokens', 'verbose',
))
POM_NAMESPACE = 'http://maven.apache.org/POM/4.0.0'
# The profiles Maven reports for the project and its parents (check_profiles): the same help plugin's
# all-profiles goal, run in the baseline (no overrides).
PROFILES_RESOLVER = 'org.apache.maven.plugins:maven-help-plugin:3.6.0:all-profiles'
# Every property the task passes on Maven's command line, in either run (a test compares this set with
# the task's). A profile keyed on one of them is decided by the task, not by the repository.
TASK_PROPERTIES = frozenset((
    'appendOutput', 'artifact', 'classifier', 'excludeArtifactIds', 'excludeClassifiers', 'excludeGroupIds',
    'excludeReactor', 'excludes', 'excludeScope', 'excludeTransitive', 'excludeTypes', 'includeArtifactIds',
    'includeClassifiers', 'includeGroupIds', 'includeParents', 'includes', 'includeScope', 'includeTypes',
    'markersDirectory', 'maven.repo.local.tail', 'maven.repo.local.tail.ignoreAvailability', 'mdep.outputScope',
    'mdep.prependGroupId', 'mdep.skip', 'output', 'outputAbsoluteArtifactFilename', 'outputEncoding', 'outputFile',
    'outputType', 'overWriteIfNewer', 'overWriteReleases', 'overWriteSnapshots', 'scope', 'silent', 'skip', 'sort',
    'tokens', 'type', 'verbose',
))
# A property a profile may be keyed on: letters, digits and hyphens only. Every system property the JVM
# and the Maven launcher set has a dot or an underscore (java.version, os.name, user.home,
# maven.repo.local, guice_custom_class_loading; environment variables are env.NAME), as the pinned
# image's list shows (a test reads it from fixtures/vulnerability-intake/dependency-disposition/
# maven-system-properties.json). Such a name is set only by whoever builds (-Dnative), never by the
# environment, so the profile is inactive (or, with !, active) in the task and in a default build alike.
PROFILE_PROPERTY = re.compile(r'[A-Za-z0-9][A-Za-z0-9-]{0,99}')
PROFILE_ID = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}')

MAX_MARKER_BYTES = 4096
MAX_BODY_BYTES = 256 * 1024
MAX_LIST_BYTES = 2 * 1024 * 1024
MAX_LIST_LINES = 20000
MAX_POM_BYTES = 8 * 1024 * 1024  # a Quarkus module's effective POM is about 440 KB (its BOMs)
MAX_MODEL_BYTES = 1024 * 1024  # one raw POM of the module or a parent, as the maven step bounds the module's
MAX_MODELS = 16                # the module and its parents
MAX_PROFILES = 256
MAX_PACKAGES = 16
MAX_ADVISORIES = 32
MAX_RESOLVED_SHOWN = 8

# The intake's grammars (maven_update.COORDINATE and VERSION, vuln_schema identifiers).
COORDINATE = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}')
VERSION = re.compile(r'[0-9][0-9A-Za-z._+-]{0,63}')
ADVISORY = re.compile(r'CVE-[0-9]{4}-[0-9]{4,7}|GHSA(?:-[23456789cfghjmpqrvwx]{4}){3}')
SEGMENT = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}')
# The repository grammar of the dependency_dispositions column check (migration 0102), which the task reuses.
REPOSITORY = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]{0,99}/[A-Za-z0-9][A-Za-z0-9._-]{0,99}')
REVISION = re.compile(r'[0-9a-f]{40}')
SEVERITY = ('critical', 'high', 'medium', 'low', 'unknown')

# A plain issue's reported finding: a quoted line, module, advisory, severity, package, an optional
# installed version and the fixed version.
FINDING = re.compile(
    r'> (?P<module>[A-Za-z0-9_.][A-Za-z0-9_./-]{0,199}): (?P<advisory>CVE-[0-9]{4}-[0-9]{4,7}|GHSA(?:-[23456789cfghjmpqrvwx]{4}){3}) '
    r'(?P<severity>critical|high|medium|low|unknown), package (?P<group>[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}):'
    r'(?P<artifact>[A-Za-z0-9_][A-Za-z0-9_.-]{0,99})(?:@(?P<installed>[0-9][0-9A-Za-z._+-]{0,63}))?, '
    r'fixed in (?P<fixed>[0-9][0-9A-Za-z._+-]{0,63})\.')
# Any line that names an advisory and a package or a fix (any prefix: a list item, a full-width or
# NBSP-prefixed quote, after NFKC normalization; any case or spacing) but does not match FINDING
# refuses the body, so a finding in another shape never silently drops a package from the check.
# Two independent linear searches (no nested .*, which backtracks quadratically on 'CVE-' * 8192).
FINDING_ID = re.compile(r'CVE|GHSA', re.IGNORECASE | re.ASCII)
FINDING_WORD = re.compile(r'package|fixed', re.IGNORECASE | re.ASCII)


def finding_like(line):
    """Whether a line names an advisory and a package or a fix, in any order and shape."""
    return FINDING_ID.search(line) is not None and FINDING_WORD.search(line) is not None


# A Maven group:artifact named anywhere in an issue body. Every one must be a package the advisory
# checks; prose that happens to look like one only makes the result undetermined, so the detectors
# err towards naming too much (a false name costs a disposition, a missed one would be unsafe).
# NAMED_COORDINATE: dotted or not (log4j:log4j, g.b:2fa, g.b:_core): an artifact with a letter or _
# (not a time such as 16:36), not preceded by `$`, `{` or a name character, and followed by neither
# a name character, a `/` that starts no version (pkg:maven/g/a; log4j:log4j/1.2.17 counts), an
# address (@host) nor another name segment (urn:ai-sdlc:x, ${script:javascript:x}). What may follow
# a `:` is a version or what stands for one: a digit (:1, as in group:artifact[:type]:version), a
# range (:[1.2,1.3), :(,1.3]), a property (:${v}), RELEASE or LATEST, or a packaging then `:`
# (:jar:1).
NAMED_COORDINATE = re.compile(
    r'(?<![\w.:/@${-])([A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*):'
    r'((?=[A-Za-z0-9_.-]*[A-Za-z_])[A-Za-z0-9_][A-Za-z0-9_.-]*)'
    r'(?![A-Za-z0-9_.-]|/(?![0-9])'
    r'|:(?![0-9]|[\[(]|\$\{|RELEASE|LATEST|(?:jar|pom|war|test-jar|aar|zip|bundle|maven-plugin):)|@[^0-9])',
    re.ASCII)
# NAMED_DOTTED: any dotted group:artifact, digit-led too (g.b:2fa, g.b:123), whatever follows it
# (g.b:a: prose, g.b:a:RELEASE, g.b:a:[1.0,2.0), g.b:a:${v}, g.b:a/..., g.b:a@host, $g.b:a) except
# a URL's `//`; the whole artifact is taken, so `g.b:abc//host` never names a prefix such as g.b:ab.
# A dotted group is rarely anything but a Maven coordinate, so it keeps every form the first
# detector (3424d787) named.
NAMED_DOTTED = re.compile(
    r'(?<![\w.:/@-])([A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)+):([A-Za-z0-9_][A-Za-z0-9_.-]*)(?![A-Za-z0-9_.-]|//)', re.ASCII)
# NAMED_WRAPPED: a coordinate in braces, ${log4j:log4j} or {log4j:log4j}: NAMED_COORDINATE refuses
# `$` and `{` before a group for ${script:javascript:x}, which has a further segment before `}`.
# A lookup such as ${env:HOME} counts too (a false name only costs a disposition).
NAMED_WRAPPED = re.compile(
    r'\{([A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*):((?=[A-Za-z0-9_.-]*[A-Za-z_])[A-Za-z0-9_][A-Za-z0-9_.-]*)\}', re.ASCII)

# What a rendered body shows but its source hides: HTML entities (log4j&#58;log4j renders as
# log4j:log4j; decoded up to a few nested levels, each pass linear), Markdown backslash escapes of
# ASCII punctuation (log4j\:log4j) and invisible characters inside a coordinate (a zero-width space,
# a soft hyphen, a variation selector): every format character (Cf) and the other default-ignorable
# code points, which render as nothing.
MAX_ENTITY_PASSES = 4
MARKDOWN_ESCAPE = re.compile(r'\\([!-/:-@\[-`{-~])', re.ASCII)
IGNORABLE = frozenset((0x034F, 0x115F, 0x1160, 0x17B4, 0x17B5, 0x3164, 0xFFA0, *range(0x180B, 0x1810),
                       *range(0xFE00, 0xFE10), *range(0xE0000, 0xE1000)))


def _invisible(char):
    return unicodedata.category(char) == 'Cf' or ord(char) in IGNORABLE


# A decimal character reference above U+10FFFF renders as U+FFFD, but html.unescape converts its
# digits with int(), which refuses more than 4300 of them (ValueError, leading zeros included). Each
# one is bounded first, exactly as html.unescape renders it: leading zeros dropped, and a number of
# more than 7 digits (above U+10FFFF) replaced by U+FFFD. Hexadecimal references convert without a
# limit.
DECIMAL_REFERENCE = re.compile(r'&#([0-9]+)(;?)', re.ASCII)


def _bounded_reference(match):
    digits = match[1].lstrip('0') or '0'
    return '\ufffd' if len(digits) > 7 else f'&#{digits}{match[2]}'


# Characters that render as a colon but that NFKC keeps (U+2236 RATIO, U+A789 MODIFIER LETTER COLON
# and the colon confusables of Unicode's confusables.txt; U+FE30 before NFKC turns it into '..').
COLON_LOOKALIKES = str.maketrans(dict.fromkeys(map(chr, (
    0x02D0, 0x02F8, 0x0589, 0x05C3, 0x0703, 0x0704, 0x0903, 0x0A83, 0x1361, 0x1365, 0x16EC, 0x1803, 0x1804,
    0x1809, 0x205A, 0x2236, 0x2982, 0xA4FD, 0xA789, 0xFE30)), ':'))


def _decoded(text):
    """text with its character references decoded, nested up to MAX_ENTITY_PASSES levels;
    AdvisoryError if the decoder still refuses (fail closed: the body is refused rather than read
    without its entities)."""
    for _ in range(MAX_ENTITY_PASSES):
        try:
            decoded = html.unescape(DECIMAL_REFERENCE.sub(_bounded_reference, text))
        except (ValueError, OverflowError) as error:
            raise AdvisoryError('the body holds a character reference that cannot be decoded') from error
        if decoded == text:
            break
        text = decoded
    return text


def _colons(text):
    return text.translate(COLON_LOOKALIKES)


def _nfkc(text):
    return unicodedata.normalize('NFKC', text)


def _without_invisible(text):
    return ''.join(char for char in text if not _invisible(char))


def _unescaped(text):
    return MARKDOWN_ESCAPE.sub(r'\1', text)


# The steps from the written body to what it renders, in order. Each step can reveal a coordinate
# but can also hide one: a decoded or mapped colon after an artifact reads as a further name segment
# (log4j&#58;log4j∶ x), and a removed character joins a coordinate to the next word. So the
# detectors read every subset of the steps (readings), never only the end of the chain.
READING_STEPS = (_decoded, _colons, _nfkc, _without_invisible, _unescaped)


def readings(body):
    """Every text that applies a subset of READING_STEPS to body, in order: at most 32, and as many
    as the steps change (one for a body they leave alone). Each step is linear."""
    texts = {body}
    for step in READING_STEPS:
        texts |= {step(text) for text in texts}
    return texts


def visible_text(text):
    """text as it renders: every step of READING_STEPS (entities decoded, colon look-alikes read as
    colons, NFKC, invisible characters removed, Markdown escapes resolved)."""
    for step in READING_STEPS:
        text = step(text)
    return text


# A pom.xml snippet: <groupId>g</groupId> and <artifactId>a</artifactId> in one element. POM_TAG is
# any tag (a namespace prefix and attributes allowed; a trailing `/` closes it at once) and the text
# up to the next tag. Whitespace after `/` is matched only once a `/` is consumed, the name is
# followed only by whitespace, `/` or `>`, and the attributes stop at the first `<` or `>`, so a
# scan is linear.
POM_TAG = re.compile(r'<\s*(?:(/)\s*)?(?:[A-Za-z_][\w.-]{0,99}:)?([A-Za-z_][\w.-]{0,99})((?:[\s/][^<>]*)?)>([^<]*)',
                     re.ASCII)
# The same tag with quoted attribute values, which may hold `>` (<groupId data-x=">">). Every
# alternative starts with a different character and none crosses a `<`, so a failed match gives
# back each repetition once and every scan stops at the next `<`: linear without a length bound,
# which would only drop a long tag's pair. POM_TAG reads the same text too, so an unclosed quote
# (<groupId a=">) still ends at the first `>`.
POM_TAG_QUOTED = re.compile(
    r'<\s*(?:(/)\s*)?(?:[A-Za-z_][\w.-]{0,99}:)?([A-Za-z_][\w.-]{0,99})'
    r'((?:[\s/](?:[^<>"\']|"[^"<]*"|\'[^\'<]*\')*)?)>([^<]*)', re.ASCII)
# Elements that hold a groupId/artifactId pair of their own: each keeps its own fields, and its
# parent's fields are restored when it closes (an <exclusions> block between a dependency's groupId
# and artifactId). An unknown element separates nothing, so its fields can only pair with more.
POM_ELEMENTS = frozenset(('project', 'parent', 'dependencies', 'dependency', 'dependencymanagement', 'exclusions',
                          'exclusion', 'build', 'plugins', 'plugin', 'pluginmanagement', 'extensions', 'extension',
                          'annotationprocessorpaths', 'path', 'profiles', 'profile', 'reporting', 'reportplugins',
                          'reportplugin', 'modules', 'module', 'executions', 'execution', 'configuration'))
MAX_POM_PAIRS = 64  # per element: all groupId x artifactId pairs up to this, else each with its nearest


CDATA_MARK = re.compile(r'<!\[CDATA\[|\]\]>')
# A comment opens with <!-- and ends with --> or --!> (HTML parsers accept both).
COMMENT_MARK = re.compile(r'<!--|--!?>')


def _pom_readings(text):
    """text with CDATA markers removed (<![CDATA[log4j]]> is log4j), read once without its comments
    (log<!-- x -->4j is log4j) and once with only the comment markers removed (a commented-out
    dependency still names its package). A comment that never closes is kept. Linear: one scan over
    the markers."""
    text = CDATA_MARK.sub('', text)
    kept, at, opened = [], 0, None
    for mark in COMMENT_MARK.finditer(text):
        if opened is None and mark.group() == '<!--':
            opened = mark.start()
        elif opened is not None and mark.group() != '<!--':
            kept.append(text[at:opened])
            at, opened = mark.end(), None
    kept.append(text[at:])
    return {''.join(kept), COMMENT_MARK.sub('', text)}


def pom_coordinates(text):
    """The group:artifact pairs of pom XML in text (in each of _pom_readings): in each element, every
    groupId with every artifactId, read with POM_TAG and with POM_TAG_QUOTED (or, past MAX_POM_PAIRS, each field with the nearest earlier field
    of the other kind, so the output stays linear). Only values that are coordinates are paired, so
    no pair is longer than two coordinates. A snippet may open or close elements it does not show: a
    closing tag outside any open element ends the current fields, one that names an element open
    further out closes every element up to it, one that names no open element is ignored, and
    fields still open at the end are paired."""
    named = set()

    def pair(fields):
        groups = [value for kind, value in fields if kind == 'groupid' and COORDINATE.fullmatch(value)]
        artifacts = [value for kind, value in fields if kind == 'artifactid' and COORDINATE.fullmatch(value)]
        if len(groups) * len(artifacts) <= MAX_POM_PAIRS:
            named.update(f'{g}:{a}' for g in groups for a in artifacts)
        else:
            last = {}
            for kind, value in fields:
                other = last.get('artifactid' if kind == 'groupid' else 'groupid')
                if other is not None and COORDINATE.fullmatch(value) and COORDINATE.fullmatch(other):
                    named.add(f'{value}:{other}' if kind == 'groupid' else f'{other}:{value}')
                last[kind] = value

    for reading, tag in [(r, t) for r in _pom_readings(text) for t in (POM_TAG, POM_TAG_QUOTED)]:
        current, fields, parents, open_count = None, [], [], {}
        for match in tag.finditer(reading):
            closing, name, attributes, value = match.groups()
            name = name.lower()
            if name in POM_ELEMENTS:
                if not closing:
                    if not attributes.endswith('/'):
                        parents.append((current, fields))
                        open_count[name] = open_count.get(name, 0) + 1
                        current, fields = name, []
                elif open_count.get(name):
                    while True:  # each pop matches one push: linear
                        pair(fields)
                        closed = current
                        open_count[closed] -= 1
                        current, fields = parents.pop()
                        if closed == name:
                            break
                elif current is None:
                    pair(fields)
                    fields = []
            elif name in ('groupid', 'artifactid') and not closing:
                fields.append((name, value.strip()))
        for level in (fields, *(f for _, f in parents)):
            pair(level)
    return named


# One resolved artifact of `maven-dependency-plugin:list -DoutputFile=...`:
# group:artifact:type[:classifier]:version:scope, then optionally " (optional)" and the JPMS module
# name the plugin appends (" -- module name", optionally " (auto)" or " [auto]").
TOKEN = r'[A-Za-z0-9_.+-]{1,200}'
LISTED = re.compile(
    rf'   (?P<group>{TOKEN}):(?P<artifact>{TOKEN}):(?P<type>{TOKEN})(?::(?P<classifier>{TOKEN}))?:(?P<version>{TOKEN}):'
    r'(?P<scope>compile|provided|runtime|test|system|import)'
    r'(?: \(optional\))?(?: -- module [A-Za-z0-9_.$]{1,200}(?: \(auto\)| \[auto\])?)?')
LIST_HEADER = 'The following files have been resolved:'
# `maven-dependency-plugin:tree -DoutputFile=...` (text): the project line group:artifact:packaging:version,
# then one line per resolved artifact, indented by depth: each ancestor level is "|  " while that
# ancestor has a later sibling and "   " once it was the last ("\- "), then "+- " or "\- ".
TREE_ROOT = re.compile(rf'(?P<group>{TOKEN}):(?P<artifact>{TOKEN}):(?P<type>{TOKEN}):(?P<version>{TOKEN})')
TREE_NODE = re.compile(
    rf'(?P<indent>(?:\|  |   )*)(?P<branch>[+\\])- '
    rf'(?P<group>{TOKEN}):(?P<artifact>{TOKEN}):(?P<type>{TOKEN})(?::(?P<classifier>{TOKEN}))?:(?P<version>{TOKEN}):'
    r'(?P<scope>compile|provided|runtime|test|system|import)(?: \(optional\))?')

# Outcomes and justifications (OpenVEX / CSAF VEX justification names).
NOT_AFFECTED = 'not_affected'
AFFECTED = 'affected'
UNDETERMINED = 'undetermined'
COMPONENT_NOT_PRESENT = 'component_not_present'
VULNERABLE_CODE_NOT_PRESENT = 'vulnerable_code_not_present'
# Package statuses.
NOT_PRESENT = 'not-present'
FIXED = 'fixed'
VULNERABLE = 'vulnerable'
UNKNOWN = 'unknown'

# Stable reason codes of an undetermined result (result['reason']); the prose stays out of records.
REASONS = frozenset((
    'resolution-failed',     # the resolver did not exit 0
    'resolution-malformed',  # the listing or effective POM is not the resolver's output for this project
    'resolution-too-large',  # the listing (or its tree) exceeds its bound
    'resolution-incomplete', # the listing may be cut off: no final newline, or no matching tree of the same run
    'resolution-narrowed',   # the effective POM configures a list or tree parameter of the dependency plugin
    'resolution-drift',      # a baseline resolution without the run's overrides resolved other artifacts
    'resolution-profile-conditional',  # a profile of the module or a parent depends on the environment
    'module-mismatch',       # the listing was resolved for another module than the advisory names
    'version-order-unknown', # a resolved version cannot be ordered against the fixed version
    'related-package-present',  # a named package is absent but a possible relocation or sibling resolves
    'unchecked-package',     # the issue names a package that no reported finding states
    'provided-scope-only',   # a fixed package resolves in provided or system scope: the server may supply its own copy
    'uncovered-profile-dependencies',  # a profile outside the default build declares dependencies or repositories
    'uncovered-profile-properties',    # a profile outside the default build overrides a property a version uses
    'profile-dependencies',  # a covered (default-only) profile declares dependencies or repositories: -P !id drops them
    'profile-properties',    # a covered (default-only) profile overrides a property a version uses: -P !id drops it
))

# Scopes whose artifact the runtime, not the application, supplies: a fixed version there proves nothing
# about the copy that runs (#1732 stage 3 design review, V5).
SUPPLIED_SCOPES = frozenset(('provided', 'system'))
# Elements of a profile that change the resolution without a property. Refused in every profile: an
# uncovered one may be turned on, and a covered one turned off by an explicit -P !id (#1805).
UNCOVERED_REFUSED = ('dependencies', 'dependencyManagement', 'repositories')
PROPERTY_REFERENCE = re.compile(r'\$\{([^${}]{1,200})\}')

# Qualifiers Maven orders as the release itself (ComparableVersion aliases of "").
RELEASE_ALIASES = frozenset(('', 'ga', 'final', 'release'))
# Qualifiers Maven orders before the release: alpha, beta, milestone, rc (and cr), snapshot, and
# their one-letter forms followed by a number.
# `_` is no separator for Maven: rc_1, alpha_1 and snapshot_0 are unknown qualifiers that sort after
# the release, so they never match here.
PRE_RELEASE = re.compile(r'(?:alpha|beta|milestone|rc|cr|snapshot|[abm](?=[0-9]))[0-9.-]*', re.ASCII)
NUMERIC = re.compile(r'[0-9]+(?:\.[0-9]+)*')
DOUBLED_SEPARATOR = re.compile(r'[._+-]{2}')
# Release tails Maven orders as the release itself whatever their separator (checked against
# ComparableVersion in the differential test).
RELEASE_TAILS = tuple(sep + alias for sep in ('.', '-') for alias in ('ga', 'final', 'release'))


class AdvisoryError(ValueError):
    pass


class ListingError(ValueError):
    def __init__(self, code, reason):
        assert code in REASONS, code
        super().__init__(reason)
        self.code = code


# -- Advisory -------------------------------------------------------------------------------------

def valid_module(module):
    """A clean relative module directory ('.' for the root), as the intake's manifests use."""
    if module == '.':
        return True
    if not isinstance(module, str) or not module or len(module) > 200 or module.startswith('/'):
        return False
    return all(SEGMENT.fullmatch(part) and part not in ('.', '..') for part in module.split('/'))


def validate_advisory(advisory):
    """The canonical advisory (packages sorted by coordinates, each with sorted advisories) or
    AdvisoryError."""
    if not isinstance(advisory, dict) or set(advisory) != {'ecosystem', 'module', 'packages'}:
        raise AdvisoryError('the advisory must hold exactly ecosystem, module and packages')
    if advisory['ecosystem'] != 'maven':
        raise AdvisoryError('only the maven ecosystem is checked')
    if not valid_module(advisory['module']):
        raise AdvisoryError('the module is not a clean relative directory')
    packages = advisory['packages']
    if not isinstance(packages, list) or not 1 <= len(packages) <= MAX_PACKAGES:
        raise AdvisoryError('packages must hold 1 to 16 entries')
    seen, every, canonical = set(), set(), []
    for package in packages:
        if (not isinstance(package, dict)
                or not {'advisories', 'coordinates', 'fixed'} <= set(package) <= {'advisories', 'coordinates', 'fixed', 'installed'}):
            raise AdvisoryError('a package holds exactly advisories, coordinates, fixed and optionally installed')
        coordinates = package['coordinates']
        parts = coordinates.split(':') if isinstance(coordinates, str) else []
        if len(parts) != 2 or not all(COORDINATE.fullmatch(p) for p in parts):
            raise AdvisoryError('coordinates must be group:artifact')
        if coordinates in seen:
            raise AdvisoryError('a package is named twice')
        seen.add(coordinates)
        ids = package['advisories']
        if (not isinstance(ids, list) or not 1 <= len(ids) <= MAX_ADVISORIES
                or not all(isinstance(i, str) and ADVISORY.fullmatch(i) for i in ids) or len(set(ids)) != len(ids)):
            raise AdvisoryError('a package names 1 to 32 distinct CVE or GHSA identifiers')
        every.update(ids)
        for key in ('fixed', 'installed'):
            if key in package and not (isinstance(package[key], str) and VERSION.fullmatch(package[key])):
                raise AdvisoryError(f'{key} must be a release version')
        canonical.append(dict({key: package[key] for key in sorted(package)}, advisories=sorted(ids)))
    if len(every) > MAX_ADVISORIES:
        raise AdvisoryError('the advisory names more than 32 identifiers')
    return {'ecosystem': 'maven', 'module': advisory['module'],
            'packages': sorted(canonical, key=lambda p: p['coordinates'])}


def advisory_ids(advisory):
    """Every identifier an advisory or record names, sorted."""
    return sorted({i for package in advisory['packages'] for i in package['advisories']})


def render_marker(advisory):
    """The marker line for an advisory; AdvisoryError when it is invalid or too large."""
    canonical = validate_advisory(advisory)
    line = MARKER_PREFIX + json.dumps(canonical, separators=(',', ':'), sort_keys=True, ensure_ascii=True) + MARKER_SUFFIX
    if len(line.encode()) > MAX_MARKER_BYTES:
        raise AdvisoryError('the marker exceeds its size bound')
    return line


def _pairs(pairs):
    keys = [key for key, _ in pairs]
    if len(set(keys)) != len(keys):
        raise AdvisoryError('duplicate key in the marker')
    return dict(pairs)


def parse_marker(body):
    """The canonical advisory of the one marker line in body, None when the body names no marker,
    or AdvisoryError. Like maven_update.parse_marker: the prefix exactly once on a line of its own
    (a trailing CR allowed), no other line spelling the marker name, and byte-identical to the
    marker rendered again."""
    lines = body.split('\n')
    named = [n for n, line in enumerate(lines) if MARKER_NAME.search(line)]
    if not named:
        return None
    head = MARKER_PREFIX.rstrip()
    if body.count(head) != 1 or len(named) != 1:
        raise AdvisoryError('the body names the dependency-check marker more than once or misspelled')
    line = lines[named[0]]
    line = line[:-1] if line.endswith('\r') else line
    if not line.startswith(MARKER_PREFIX) or not line.endswith(MARKER_SUFFIX):
        raise AdvisoryError('the dependency-check marker must be on a line of its own')
    if len(line.encode()) > MAX_MARKER_BYTES:
        raise AdvisoryError('the marker exceeds its size bound')
    try:
        advisory = json.loads(line[len(MARKER_PREFIX):-len(MARKER_SUFFIX)], object_pairs_hook=_pairs)
    except (json.JSONDecodeError, RecursionError) as error:
        raise AdvisoryError('the marker is not valid JSON') from error
    advisory = validate_advisory(advisory)
    if render_marker(advisory) != line:
        raise AdvisoryError('the marker is not in canonical form')
    return advisory


def parse_findings(body):
    """The advisory of a plain issue's reported finding lines (FINDING), None when it has none, or
    AdvisoryError. Every line must name the same module; a line that looks like a finding but does
    not match the grammar refuses the body."""
    entries, hidden = [], False
    for raw in body.split('\n'):
        line = raw.rstrip('\r').strip(' ')
        opened = hidden  # inside an HTML comment: invisible when rendered
        if '<!--' in line:
            hidden = '-->' not in line.rsplit('<!--', 1)[-1]
        elif hidden and '-->' in line:
            hidden = False
        if line.startswith(MARKER_PREFIX):
            continue  # parse_marker reads the marker line
        match = FINDING.fullmatch(line)
        if match and not opened:
            entries.append(match)
        elif match or finding_like(unicodedata.normalize('NFKC', line)):
            raise AdvisoryError('a line names a finding outside the visible finding grammar')
    if not entries:
        return None
    modules = {m['module'].rstrip('/') for m in entries}
    if len(modules) != 1:
        raise AdvisoryError('the reported findings name more than one module')
    packages, ids = {}, {}
    for m in entries:
        coordinates = f'{m["group"]}:{m["artifact"]}'
        package = {'coordinates': coordinates, 'fixed': m['fixed']}
        if m['installed']:
            package['installed'] = m['installed']
        if packages.get(coordinates, package) != package:
            raise AdvisoryError('the reported findings give one package two fixed or installed versions')
        packages[coordinates] = package
        ids.setdefault(coordinates, set()).add(m['advisory'])
    return validate_advisory({'ecosystem': 'maven', 'module': modules.pop(),
                              'packages': [dict(p, advisories=sorted(ids[c])) for c, p in packages.items()]})


def unchecked_packages(body, advisory):
    """The group:artifact coordinates an issue body names that the advisory does not check, sorted.
    A finding that names spring-beans while the issue also names another package of the same
    advisory must not read as the advisory's disposition.

    The body is read in every reading (readings): as written, as it renders (visible_text) and every
    reading in between, since each step can reveal one coordinate and hide another; the union of all
    is checked."""
    checked = {p['coordinates'] for p in advisory['packages']}
    named = set()
    for text in readings(body):
        named.update(f'{g}:{a.rstrip(".")}' for rx in (NAMED_COORDINATE, NAMED_DOTTED, NAMED_WRAPPED)
                     for g, a in rx.findall(text))
        named.update(pom_coordinates(text))
    return sorted(c for c in named - checked
                  if len(c.split(':')) == 2 and all(COORDINATE.fullmatch(part) for part in c.split(':')))


def parse_advisory(body):
    """(advisory, source) of an issue body: the intake marker when present ('marker'), else the
    reported finding lines ('issue'), else (None, None). AdvisoryError when either is malformed or
    when the body holds both (two sources could disagree on what to check)."""
    if not isinstance(body, str) or len(body.encode()) > MAX_BODY_BYTES:
        raise AdvisoryError('the body is not bounded text')
    marked = parse_marker(body)
    findings = parse_findings(body)
    if marked and findings:
        raise AdvisoryError('the body holds both a dependency-check marker and reported finding lines')
    if marked:
        return marked, 'marker'
    if findings:
        return findings, 'issue'
    return None, None


# -- Resolved dependencies ------------------------------------------------------------------------

def parse_listing(text):
    """The resolved artifacts of a maven-dependency-plugin list output: a list of
    {group, artifact, type, classifier, version, scope}, or ListingError. Every non-empty line must
    be the header or an artifact (or the plugin's '   none' for a module without dependencies)."""
    if len(text.encode()) > MAX_LIST_BYTES or text.count('\n') > MAX_LIST_LINES:
        raise ListingError('resolution-too-large', 'the dependency listing exceeds its bound')
    artifacts, header, none = [], False, False
    for raw in text.split('\n'):
        line = raw.rstrip('\r')
        if not line.strip():
            continue
        if line == LIST_HEADER:
            if header:
                # An aggregator or appended run; the check binds one listing to one module.
                raise ListingError('resolution-malformed', 'the dependency listing holds more than one resolver header')
            header = True
            continue
        if line == '   none':
            none = True
            continue
        match = LISTED.fullmatch(line)
        if not match or not header:
            raise ListingError('resolution-malformed', 'the dependency listing holds a line that is not a resolved artifact')
        artifacts.append({key: match[key] or '' for key in ('group', 'artifact', 'type', 'classifier', 'version', 'scope')})
    if not header or (none and artifacts):
        raise ListingError('resolution-malformed', 'the dependency listing has no resolver header')
    if not artifacts and not none:
        # A listing cut after its header must never read as "nothing resolved".
        raise ListingError('resolution-malformed', 'the dependency listing has neither artifacts nor none')
    return artifacts


def parse_tree(text):
    """The resolved artifacts of a maven-dependency-plugin tree output (text), as the multiset of
    (group, artifact, type, classifier, version, scope) keys, or ListingError resolution-incomplete.

    The tree is read strictly: the project line first, then nodes whose indentation follows from the
    branches above them. A tree cut at a line boundary leaves a "+- " branch without its later
    sibling, which is refused, unless the cut falls exactly after the last child of every open
    level; check_complete then also needs the listing to agree."""
    if len(text.encode()) > MAX_LIST_BYTES or text.count('\n') > MAX_LIST_LINES:
        raise ListingError('resolution-too-large', 'the dependency tree exceeds its bound')
    if not text.endswith('\n'):
        raise ListingError('resolution-incomplete', 'the dependency tree does not end with a newline')
    lines = [line for line in text.split('\n') if line.strip()]
    if not lines or not TREE_ROOT.fullmatch(lines[0]):
        raise ListingError('resolution-incomplete', 'the dependency tree has no project line')
    keys, open_levels = [], []  # open_levels[d]: the branch of the latest node at depth d ('+' or '\\')
    for line in lines[1:]:
        match = TREE_NODE.fullmatch(line)
        if not match:
            raise ListingError('resolution-incomplete', 'the dependency tree holds a line that is not a node')
        indent, depth = match['indent'], len(match['indent']) // 3
        if depth > len(open_levels):
            raise ListingError('resolution-incomplete', 'a dependency tree node skips a level')
        # Every ancestor level reads "|  " while its branch has a later sibling ("+- "), else "   ".
        if any(indent[3 * d:3 * d + 3] != ('|  ' if open_levels[d] == '+' else '   ') for d in range(depth)):
            raise ListingError('resolution-incomplete', 'a dependency tree node is indented inconsistently')
        if depth < len(open_levels):
            # A sibling at this depth: the previous one must have announced it ("+- "), and every
            # deeper level must have closed with its last child ("\\- ").
            if open_levels[depth] != '+' or any(b == '+' for b in open_levels[depth + 1:]):
                raise ListingError('resolution-incomplete', 'a dependency tree branch ends without its last child')
            del open_levels[depth:]
        open_levels.append(match['branch'])
        keys.append(tuple(match[k] or '' for k in ('group', 'artifact', 'type', 'classifier', 'version', 'scope')))
    if '+' in open_levels:
        raise ListingError('resolution-incomplete', 'the dependency tree ends inside a branch')
    return keys


def check_complete(listing, artifacts, tree):
    """ListingError unless the listing is whole: it ends with a newline (the plugin ends it with a
    blank line, so a cut inside the last line shows), and the tree goal of the same run resolved
    exactly the same artifacts (a multiset of keys; the listing's order and its module names do not
    count). A listing cut at a line boundary looks complete on its own; this independent count is
    what refuses it. tree None stands for a tree that exceeded its bound."""
    if not listing.endswith('\n'):
        raise ListingError('resolution-incomplete', 'the dependency listing does not end with a newline')
    if tree is None:
        raise ListingError('resolution-too-large', 'the dependency tree exceeds its bound')
    if not isinstance(tree, str) or not tree:
        raise ListingError('resolution-incomplete', 'no dependency tree of the same run')
    listed = sorted(tuple(a[k] for k in ('group', 'artifact', 'type', 'classifier', 'version', 'scope')) for a in artifacts)
    keys = parse_tree(tree)
    if sorted(keys) != listed:
        raise ListingError('resolution-incomplete', 'the dependency listing and the tree of the same run differ')
    return keys


def _local(tag):
    return tag.rsplit('}', 1)[-1] if isinstance(tag, str) else ''


def _children(element, name):
    return [child for child in element if _local(child.tag) == name]


def _child_text(element, name, default=None):
    found = _children(element, name)
    if len(found) > 1:
        raise ListingError('resolution-malformed', 'the effective POM repeats an element')
    return (found[0].text or '').strip() if found else default


def check_effective_pom(text, tree):
    """ListingError unless text is the effective POM of the project the tree resolved, and it configures
    no parameter of the list or tree goal of maven-dependency-plugin.

    A plugin <configuration> wins over the command line, so a filter configured there (in the pom,
    its pluginManagement, a parent fetched through the repository manager, or an active profile)
    narrows the listing and the tree alike, and the cross-check cannot see it. Every plugin element
    of that artifactId anywhere in the document is read (build, pluginManagement, reporting, and
    inactive profiles too, which only costs a disposition): its plugin-level configuration, the
    default-cli execution's (the one command-line goals use) and every reportSet's. None stands for an
    effective POM that exceeded its bound, '' for a missing one (a resolver failure)."""
    if text is None:
        raise ListingError('resolution-too-large', 'the effective POM exceeds its bound')
    if not isinstance(text, str) or not text:
        raise ListingError('resolution-failed', 'no effective POM of the same run')
    if len(text.encode()) > MAX_POM_BYTES:
        raise ListingError('resolution-too-large', 'the effective POM exceeds its bound')
    # No document type, so no entity can be declared or expanded.
    if '<!DOCTYPE' in text or '<!ENTITY' in text:
        raise ListingError('resolution-malformed', 'the effective POM declares a document type')
    try:
        root = ElementTree.fromstring(text)
    except ElementTree.ParseError:
        raise ListingError('resolution-malformed', 'the effective POM is not well-formed XML') from None
    if root.tag not in ('{%s}project' % POM_NAMESPACE, 'project'):
        raise ListingError('resolution-malformed', 'the effective POM is not one project')
    # Bound to the tree's project line: an effective POM of another artifact proves nothing.
    match = TREE_ROOT.fullmatch(tree.split('\n', 1)[0])
    coordinates = (_child_text(root, 'groupId'), _child_text(root, 'artifactId'), _child_text(root, 'packaging', 'jar'),
                   _child_text(root, 'version'))
    if not match or coordinates != (match['group'], match['artifact'], match['type'], match['version']):
        raise ListingError('resolution-malformed', 'the effective POM is not the project the tree resolved')
    for plugin in root.iter():
        if _local(plugin.tag) != 'plugin' or _child_text(plugin, 'artifactId') != DEPENDENCY_PLUGIN:
            continue
        configurations = _children(plugin, 'configuration')
        for executions in _children(plugin, 'executions'):
            for execution in _children(executions, 'execution'):
                if _child_text(execution, 'id', 'default') == 'default-cli':
                    configurations += _children(execution, 'configuration')
        for report_sets in _children(plugin, 'reportSets'):
            for report_set in _children(report_sets, 'reportSet'):
                configurations += _children(report_set, 'configuration')
        for configuration in configurations:
            if any(_local(child.tag) in DEPENDENCY_PLUGIN_PARAMETERS for child in configuration):
                raise ListingError('resolution-narrowed', 'the effective POM configures the dependency plugin')


def check_baseline(baseline, artifacts):
    """ListingError unless the baseline listing resolved exactly the listing's artifacts.

    The baseline is the same plugin's list goal run with none of the overrides the decided run
    passes, read from its log. An override is also an input of profile activation: a profile
    activated by a property's absence (!mdep.skip) or by a value the run sets can add, remove or pin
    dependencies in the decided run only. A pom property that narrows the plain goal shows the other
    way. Either way the two runs differ, and the result is resolution-drift; the order of lines and
    the JPMS module names do not count. None stands for a baseline that exceeded its bound, '' for a
    missing one (a resolver failure)."""
    if baseline is None:
        raise ListingError('resolution-too-large', 'the baseline listing exceeds its bound')
    if not isinstance(baseline, str) or not baseline:
        raise ListingError('resolution-failed', 'no baseline listing')
    keys = ('group', 'artifact', 'type', 'classifier', 'version', 'scope')
    try:
        resolved = parse_listing(baseline)
    except ListingError:
        raise ListingError('resolution-drift', 'the baseline listing is not a whole listing') from None
    if sorted(tuple(a[k] for k in keys) for a in resolved) != sorted(tuple(a[k] for k in keys) for a in artifacts):
        raise ListingError('resolution-drift', 'the baseline resolved other artifacts than the decided run')
    return resolved



PROFILES_HEADER = re.compile(
    rf'\[INFO\] Listing Profiles for Project: (?P<group>{TOKEN}):(?P<artifact>{TOKEN}):(?P<type>{TOKEN}):(?P<version>{TOKEN})')
PROFILE_LINE = re.compile(
    r'  Profile Id: (?P<id>[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}) \(Active: (?:true|false), Source: (?P<source>pom|settings)\)')


def parse_reported_profiles(text, tree):
    """The ids of the profiles Maven reported from the project and its parents (Source: pom), from
    the all-profiles goal's block of the baseline log, bound to the tree's project. Any line that is
    not one of the goal's own shapes refuses the block (resolution-malformed)."""
    if text is None:
        raise ListingError('resolution-too-large', 'the reported profiles exceed their bound')
    if not isinstance(text, str) or not text:
        raise ListingError('resolution-failed', 'no reported profiles')
    root = TREE_ROOT.fullmatch(tree.split('\n', 1)[0])
    headers, ids, none = 0, set(), False
    for line in text.split('\n'):
        header = PROFILES_HEADER.fullmatch(line)
        profile = PROFILE_LINE.fullmatch(line)
        if header:
            headers += 1
            if not root or header.groupdict() != root.groupdict():
                raise ListingError('resolution-malformed', 'the reported profiles are not the tree\'s project')
        elif profile:
            if profile['source'] == 'pom':
                ids.add(profile['id'])
        elif line == '[WARNING] No profiles detected!':
            none = True
        elif line not in ('', '[INFO]', '[INFO] '):
            raise ListingError('resolution-malformed', 'the reported profiles hold a line all-profiles does not write')
    if headers != 1 or (none and ids):
        raise ListingError('resolution-malformed', 'the reported profiles are not one project\'s')
    return ids


def _model(text):
    if '<!DOCTYPE' in text or '<!ENTITY' in text:
        raise ListingError('resolution-malformed', 'a POM of the model declares a document type')
    try:
        root = ElementTree.fromstring(text)
    except ElementTree.ParseError:
        raise ListingError('resolution-malformed', 'a POM of the model is not well-formed XML') from None
    if root.tag not in ('{%s}project' % POM_NAMESPACE, 'project'):
        raise ListingError('resolution-malformed', 'a POM of the model is not a project')
    return root


def _model_parent(root):
    """(group, artifact, version, relativePath) of the parent root declares, or None; relativePath
    None means the repository only (an empty element)."""
    parents = _children(root, 'parent')
    if not parents:
        return None
    if len(parents) > 1:
        raise ListingError('resolution-malformed', 'a POM of the model repeats an element')
    parent = parents[0]
    coordinates = tuple(_child_text(parent, name) for name in ('groupId', 'artifactId', 'version'))
    if not all(isinstance(c, str) and COORDINATE.fullmatch(c) for c in coordinates):
        # Ranges, properties (${revision}) and missing parts are not resolved here: refused.
        raise ListingError('resolution-malformed', 'a parent is not plain group:artifact:version')
    relative = _child_text(parent, 'relativePath', '../pom.xml')
    return (*coordinates, relative or None)


def _model_coordinates(root):
    parent = _model_parent(root)
    return (_child_text(root, 'groupId', parent and parent[0]), _child_text(root, 'artifactId'),
            _child_text(root, 'version', parent and parent[2]))


def _read_model(path):
    flags = os.O_RDONLY | getattr(os, 'O_NOFOLLOW', 0)
    with os.fdopen(os.open(path, flags), 'rb') as handle:
        if not stat.S_ISREG(os.fstat(handle.fileno()).st_mode):
            raise ListingError('resolution-malformed', 'a POM of the model is not a regular file')
        data = handle.read(MAX_MODEL_BYTES + 1)
    if len(data) > MAX_MODEL_BYTES:
        raise ListingError('resolution-too-large', 'a POM of the model exceeds its bound')
    try:
        return data.decode('utf-8')
    except UnicodeDecodeError:
        raise ListingError('resolution-malformed', 'a POM of the model is not UTF-8') from None


def _checkout_model(checkout, relative):
    """The text of checkout/relative (a POM, or a directory's pom.xml), '' when there is none. Every
    component must be a real directory or file, never a symbolic link."""
    current = checkout
    parts = [part for part in relative.split('/') if part not in ('', '.')]
    for index, part in enumerate(parts + ['pom.xml']):
        if index == len(parts) and not os.path.isdir(current):
            break
        if part == '..':
            raise ListingError('resolution-malformed', 'a parent path climbs out of the checkout')
        current = os.path.join(current, part)
        try:
            mode = os.lstat(current).st_mode
        except FileNotFoundError:
            return ''
        if stat.S_ISLNK(mode):
            raise ListingError('resolution-malformed', 'a parent path crosses a symbolic link')
    return _read_model(current)


def read_models(checkout, module, repositories):
    """The module's POM and every parent POM, in order, as Maven 3.9 finds them: a parent from its
    relativePath in the checkout (default ../pom.xml) when that file has the parent's coordinates,
    otherwise from the first local repository that holds it (the private one, then the cache); a
    parent fetched from a repository has its own parent from a repository too. A list of
    {'source', 'coordinates', 'text'}; ListingError when the chain cannot be read as Maven did."""
    checkout = os.path.realpath(checkout)
    location = '' if module == '.' else module
    text = _checkout_model(checkout, location)
    if not text:
        raise ListingError('resolution-failed', 'the module has no POM')
    models, seen = [], set()
    while True:
        root = _model(text)
        coordinates = _model_coordinates(root)
        if coordinates in seen or len(models) >= MAX_MODELS:
            raise ListingError('resolution-malformed', 'the parent chain is cyclic or too long')
        seen.add(coordinates)
        models.append({'source': 'checkout' if location is not None else 'repository',
                       'coordinates': ':'.join(c or '' for c in coordinates), 'text': text})
        parent = _model_parent(root)
        if parent is None:
            return models
        group, artifact, version, relative = parent
        text = ''
        if location is not None and relative is not None:
            candidate = os.path.normpath(os.path.join(location or '.', relative))
            if candidate == '..' or candidate.startswith('../') or os.path.isabs(candidate):
                # Outside the checkout: Maven would read a file there; none may exist.
                if os.path.lexists(os.path.join(checkout, candidate)):
                    raise ListingError('resolution-malformed', 'a parent path climbs out of the checkout')
            else:
                text = _checkout_model(checkout, candidate)
                if text and _model_coordinates(_model(text)) != (group, artifact, version):
                    text = ''  # another project: Maven falls back to the repository
                if text:
                    if not os.path.isdir(os.path.join(checkout, candidate)):
                        candidate = os.path.dirname(candidate)
                    location = '' if candidate in ('', '.') else candidate
        if not text:
            location = None
            for repository in repositories:
                path = os.path.join(repository, *group.split('.'), artifact, version, f'{artifact}-{version}.pom')
                try:
                    text = _read_model(path)
                    break
                except FileNotFoundError:
                    continue
            if not text:
                raise ListingError('resolution-malformed', 'a parent POM is in no local repository')


def check_profiles(models, reported, tree):
    """ListingError unless no profile of the module or a parent depends on the build environment, and
    the walked chain has exactly the profiles Maven reported for the project.

    The task and a default build share no environment: the JDK, the OS, files (user.home), the
    environment variables and the properties the task sets differ. A profile activated by jdk, os,
    file, an env.* or dotted (system) property, a property the task passes, or a property value with
    an expression (${env.X}) is therefore refused
    (resolution-profile-conditional), active or not, in a parent fetched from the repository too
    (the child's effective POM never shows a parent's profiles). Allowed: activeByDefault, and a plain
    undotted property the build passes itself (-Dnative), which neither the task nor a default build
    sets. The disposition holds for the default-profile build: profiles reachable only by -P or by such
    a property are listed in the evidence. A profile is covered (only an explicit -P !id turns it off, and
    check_uncovered refuses what that would drop) only when it is activeByDefault and every sibling of its POM is too: Maven turns
    off a POM's activeByDefault profiles when any other profile of that POM is activated (-P or its
    property), and turns off a negated property profile with -Dprop. Every other profile is uncovered
    and listed (uncovered), and check_uncovered refuses those that could change the resolution.
    models is read_models' list, or the ListingError it raised."""
    if isinstance(models, ListingError):
        raise models
    if not models:
        raise ListingError('resolution-failed', 'no POM of the model')
    reported_ids = parse_reported_profiles(reported, tree)
    walked, explicit, keyed, count, uncovered, tokens, every = set(), set(), set(), 0, [], set(), []
    for model in models:
        # Maven activates a POM's activeByDefault profiles only when no other profile of the same POM is
        # active, and a production build can activate any explicit or property-keyed sibling.
        declared = []
        for profiles in _children(_model(model['text']), 'profiles'):
            for profile in _children(profiles, 'profile'):
                count += 1
                if count > MAX_PROFILES:
                    raise ListingError('resolution-too-large', 'the model has too many profiles')
                profile_id = _child_text(profile, 'id', 'default')
                if not PROFILE_ID.fullmatch(profile_id):
                    raise ListingError('resolution-malformed', 'a profile id is not plain')
                walked.add(profile_id)
                activations = _children(profile, 'activation')
                if len(activations) > 1:
                    raise ListingError('resolution-malformed', 'a profile repeats its activation')
                by_default, prop = False, None
                for condition in (activations[0] if activations else ()):
                    name = _local(condition.tag)
                    if name == 'activeByDefault' and (condition.text or '').strip() in ('true', 'false'):
                        by_default = by_default or condition.text.strip() == 'true'
                        continue
                    if name != 'property' or prop is not None:
                        raise ListingError('resolution-profile-conditional',
                                           'a profile is activated by the build environment')
                    key = _child_text(condition, 'name') or ''
                    plain = key[1:] if key.startswith('!') else key
                    # A value is interpolated too (${env.X}, ${java.version}): only a literal one.
                    if (not PROFILE_PROPERTY.fullmatch(plain) or plain in TASK_PROPERTIES
                            or '$' in (_child_text(condition, 'value') or '')
                            or any(_local(c.tag) not in ('name', 'value') for c in condition)):
                        raise ListingError('resolution-profile-conditional',
                                           'a profile is keyed on a property the environment or the task sets')
                    # Positive or negated (!name, !value): either way a production build decides it with
                    # -Dprop, so it is uncovered. A negated one runs in the listing, a positive one does not.
                    prop = plain
                if prop is not None:
                    keyed.add(f'{profile_id}:{prop}')
                    token = f'{profile_id}:{prop}'
                else:
                    if not by_default:
                        explicit.add(profile_id)
                    token = profile_id
                declared.append((profile, by_default and prop is None, token))
                every.append(profile)
        for index, (profile, default_only, token) in enumerate(declared):
            # A default profile is covered only while every sibling is default-only too: activating any
            # other sibling turns it off.
            if not default_only or any(not other for i, (_, other, _) in enumerate(declared) if i != index):
                uncovered.append(profile)
                tokens.add(token)
    if walked != reported_ids:
        raise ListingError('resolution-malformed', 'the walked parent chain has other profiles than Maven reported')
    try:
        check_uncovered(models, uncovered, every)
        veto = None
    except ListingError as error:
        # Applied by decide only to a result that would be not_affected: a vulnerable version the
        # verified listing holds stays affected (#1732 stage 3 review).
        veto = error
    return {'uncoveredVeto': veto, 'models': [{'source': m['source'], 'coordinates': m['coordinates'], 'sha256': _digest(m['text'])}
                       for m in models],
            'explicitOnly': sorted(explicit), 'propertyKeyed': sorted(keyed), 'uncovered': sorted(tokens)}


def _references(text):
    return set(PROPERTY_REFERENCE.findall(text or ''))


def version_properties(roots):
    """The property names a version, or any field of a dependency or parent, of the model roots reads,
    directly or through the values of properties the roots define (transitively)."""
    used, definitions = set(), {}
    for root in roots:
        for element in root.iter():
            name = _local(element.tag)
            if name in ('dependency', 'parent'):
                for field in element.iter():
                    used |= _references(field.text)
            elif name == 'version':
                used |= _references(element.text)
            elif name == 'properties':
                for prop in element:
                    definitions.setdefault(_local(prop.tag), set()).update(_references(prop.text))
    pending = list(used)
    while pending:
        for reference in definitions.get(pending.pop(), ()):
            if reference not in used:
                used.add(reference)
                pending.append(reference)
    return used


def check_uncovered(models, uncovered, every=()):
    """ListingError when a profile could change the resolution the disposition holds for:
    - an uncovered profile (one a production build can turn on or off) declares dependencies,
      dependency management or repositories (uncovered-profile-dependencies), or overrides a property
      that a version (or a dependency or parent field) of the chain reads (uncovered-profile-properties):
      a production build that activates it could resolve another version (#1732 stage 3 design
      review, V5);
    - any other profile of every (a covered, default-only one) declares them (profile-dependencies),
      or overrides such a property (profile-properties): an explicit -P !id drops even a lone default
      profile from a production build (#1805, and its audit P2).
    A production -Dprop= may still override a version property: the documented assumption is that
    production passes no -D override of a property a version reads."""
    for profile in uncovered:
        if any(_children(profile, name) for name in UNCOVERED_REFUSED):
            raise ListingError('uncovered-profile-dependencies',
                               'a profile outside the default build declares dependencies or repositories')
    for profile in every:
        if any(_children(profile, name) for name in UNCOVERED_REFUSED):
            raise ListingError('profile-dependencies', 'a default profile declares dependencies or repositories')
    if not uncovered and not every:
        return
    used = version_properties([_model(m['text']) for m in models])
    overrides = lambda profile: any(_local(prop.tag) in used for properties in _children(profile, 'properties')
                                    for prop in properties)
    for profile in uncovered:
        if overrides(profile):
            raise ListingError('uncovered-profile-properties',
                               'a profile outside the default build overrides a property a version reads')
    for profile in every:
        if overrides(profile):
            raise ListingError('profile-properties', 'a default profile overrides a property a version reads')


# -- Version order ---------------------------------------------------------------------------------

def _split(version):
    """(numeric release prefix as ints, lower-case qualifier without its leading separator)."""
    match = NUMERIC.match(version)
    if not match:
        return None, None
    numbers = [int(part) for part in match.group().split('.')]
    qualifier = version[match.end():].lower()
    if qualifier[:1] in ('.', '-'):
        qualifier = qualifier[1:]
    return numbers, qualifier


def _release_rank(qualifier):
    """-1 for a pre-release qualifier, 0 for a release alias, None when Maven's order of the
    qualifier against the release is not one this check claims (anything else)."""
    if qualifier in RELEASE_ALIASES:
        return 0
    if PRE_RELEASE.fullmatch(qualifier):
        return -1
    return None


def _numeric_text(version):
    return NUMERIC.match(version).group()


def decide_version(resolved, fixed):
    """True when resolved is at or above fixed in Maven's order, False when below, None when the
    order cannot be claimed. Conservative by construction: it compares the numeric release
    prefixes (dot-separated integers, missing parts zero, as Maven does); when they differ that
    decides. When they are equal it decides only between release aliases ('', ga, final, release)
    and pre-release qualifiers (alpha, beta, milestone, rc, cr, snapshot): any other qualifier (a
    vendor build such as .redhat-00001, sp, a date) returns None, so a qualifier never makes a
    version count as fixed."""
    if not (isinstance(resolved, str) and VERSION.fullmatch(resolved) and isinstance(fixed, str) and VERSION.fullmatch(fixed)):
        return None
    if DOUBLED_SEPARATOR.search(resolved) or DOUBLED_SEPARATOR.search(fixed):
        return None  # Maven reads "1..2" as 1.0.2; the numeric prefix here would stop at the first dot
    r_numbers, r_qualifier = _split(resolved)
    f_numbers, f_qualifier = _split(fixed)
    if r_numbers is None or f_numbers is None:
        return None
    width = max(len(r_numbers), len(f_numbers))
    r_numbers += [0] * (width - len(r_numbers))
    f_numbers += [0] * (width - len(f_numbers))
    if r_numbers != f_numbers:
        return r_numbers > f_numbers
    r_rank, f_rank = _release_rank(r_qualifier), _release_rank(f_qualifier)
    if r_rank is None or f_rank is None:
        return None
    if r_rank != f_rank:
        return r_rank > f_rank
    # Equal ranks: Maven tokenizes "1.0-rc-1" and "1.0.rc-1" differently, so the raw tails after
    # the numeric prefix, separators included, must be identical for an order to be claimed.
    r_tail = resolved[NUMERIC.match(resolved).end():].lower()
    f_tail = fixed[NUMERIC.match(fixed).end():].lower()
    if r_rank == 0 and r_tail in ('', *RELEASE_TAILS) and f_tail in ('', *RELEASE_TAILS):
        return True
    return True if r_tail == f_tail and len(r_numbers) == len(f_numbers) and _numeric_text(resolved) == _numeric_text(fixed) else None


# -- Decision ----------------------------------------------------------------------------------------

def _digest(text):
    return hashlib.sha256(text.encode()).hexdigest()


def _related_group(a, b):
    return a == b or a.endswith('.' + b) or b.endswith('.' + a) or a.startswith(b + '.') or b.startswith(a + '.')


def related_artifacts(coordinates, artifacts, present=False):
    """Resolved coordinates that could be the named package under another name, sorted and unique:
    the same artifactId in any group (a group relocation such as org.hibernate:hibernate-core to
    org.hibernate.orm), or, in a related group, the same leading artifactId segments.

    For an absent package one segment is enough (mysql:mysql-connector-java relocated to
    com.mysql:mysql-connector-j; spring-webmvc next to an absent spring-beans). For a present
    package, two are required, so that siblings such as commons-text and commons-lang3 do not count:
    com.mysql:mysql-connector-j next to mysql:mysql-connector-java still does."""
    group, artifact = coordinates.split(':')
    need = 2 if present else 1
    prefix = artifact.split('-')[:need]
    if len(prefix) < need:
        prefix = None  # a one-segment name: only the same artifactId elsewhere counts
    return sorted({f'{a["group"]}:{a["artifact"]}' for a in artifacts
                   if (a['group'], a['artifact']) != (group, artifact)
                   and (a['artifact'] == artifact
                        or (prefix is not None and _related_group(a['group'], group) and a['artifact'].split('-')[:need] == prefix))})


def decide(advisory, source, listing, *, repository, revision, module, unchecked, tree, effective_pom, baseline,
           models, profiles, resolver_exit=0):
    """The disposition record of advisory against the resolved listing of module at revision.

    resolver_exit is the resolver's exit code: anything but 0 is undetermined. The listing must
    have been resolved for the advisory's module; None stands for a listing that exceeded its bound
    when it was read, and '' for a missing or empty one (a resolver failure). tree is required (no
    default): the dependency:tree output of the same run, which check_complete compares with the
    listing; '' (missing) or a tree that disagrees makes the result undetermined, and None stands for
    a tree that exceeded its bound. effective_pom is required too: the effective POM of the same run,
    which check_effective_pom binds to the tree's project and refuses when it configures a list or
    tree parameter of the dependency plugin. baseline is required: the list goal's output of a run
    with none of the overrides, which check_baseline compares with the listing (resolution-drift).
    models (read_models' chain of the module's and its parents' POMs, or the ListingError it raised)
    and profiles (the baseline's all-profiles block) are required: check_profiles refuses a profile
    the build environment decides (resolution-profile-conditional).
    unchecked is required (no default, so an embedder cannot forget it): the
    packages the issue names that the advisory does not check (unchecked_packages); any makes the
    result undetermined. The record holds only validated tokens and
    counts."""
    advisory = validate_advisory(advisory)
    if source not in ('marker', 'issue'):
        raise AdvisoryError('the advisory source is marker or issue')
    if not (isinstance(repository, str) and REPOSITORY.fullmatch(repository)):
        raise AdvisoryError('the repository must be owner/name')
    if not (isinstance(revision, str) and REVISION.fullmatch(revision)):
        raise AdvisoryError('the revision must be a full commit SHA')
    if not valid_module(module):
        raise AdvisoryError('the resolved module is not a clean relative directory')
    if not isinstance(unchecked, (list, tuple)):
        raise AdvisoryError('unchecked must be the list unchecked_packages returns')
    record = {'schema': RESULT_SCHEMA, 'repository': repository, 'revision': revision, 'module': advisory['module'],
              'ecosystem': 'maven', 'advisories': advisory_ids(advisory), 'advisorySource': source,
              'outcome': UNDETERMINED, 'justification': None, 'reason': None, 'packages': [],
              'resolution': {'tool': RESOLVER, 'exitCode': resolver_exit if isinstance(resolver_exit, int) else None,
                             'artifacts': None, 'sha256': None,
                             'crossCheck': {'tool': TREE_RESOLVER, 'artifacts': None, 'sha256': None},
                             'effectivePom': {'tool': EFFECTIVE_POM_RESOLVER, 'sha256': None},
                             'baseline': {'tool': RESOLVER, 'overrides': False, 'artifacts': None, 'sha256': None},
                             'profiles': {'tool': PROFILES_RESOLVER, 'scope': 'default-profile-build', 'models': None,
                                          'explicitOnly': None, 'propertyKeyed': None, 'uncovered': None, 'sha256': None}}}
    try:
        if module != advisory['module']:
            raise ListingError('module-mismatch', 'the listing was resolved for another module')
        if resolver_exit != 0:
            raise ListingError('resolution-failed', 'the resolver did not complete')
        if listing is None:
            raise ListingError('resolution-too-large', 'the dependency listing exceeds its bound')
        if not isinstance(listing, str) or not listing:
            # A missing or empty file is a resolver failure, never "nothing resolved".
            raise ListingError('resolution-failed', 'the dependency listing is missing or empty')
        artifacts = parse_listing(listing)
        tree_keys = check_complete(listing, artifacts, tree)
        check_effective_pom(effective_pom, tree)
        baseline_artifacts = check_baseline(baseline, artifacts)
        profile_evidence = check_profiles(models, profiles, tree)
        if unchecked:
            raise ListingError('unchecked-package', 'the issue names a package the advisory does not check')
    except ListingError as error:
        record['reason'] = error.code
        record['packages'] = [dict(p, status=UNKNOWN, resolved=[]) for p in advisory['packages']]
        return record
    record['resolution'].update(artifacts=len(artifacts), sha256=_digest(listing))
    record['resolution']['crossCheck'].update(artifacts=len(tree_keys), sha256=_digest(tree))
    record['resolution']['effectivePom']['sha256'] = _digest(effective_pom)
    record['resolution']['baseline'].update(artifacts=len(baseline_artifacts), sha256=_digest(baseline))
    veto = profile_evidence.pop('uncoveredVeto')
    record['resolution']['profiles'].update(profile_evidence, sha256=_digest(profiles))
    for package in advisory['packages']:
        group, artifact = package['coordinates'].split(':')
        found = sorted({(a['version'], a['scope'], a['type'], a['classifier']) for a in artifacts
                        if a['group'] == group and a['artifact'] == artifact})
        orders = [decide_version(version, package['fixed']) for version, _, _, _ in found]
        related = related_artifacts(package['coordinates'], artifacts, present=bool(found))
        supplied = any(scope in SUPPLIED_SCOPES for _, scope, _, _ in found)
        if any(order is False for order in orders):
            status = VULNERABLE  # affected either way: the flow continues
        elif related or supplied:
            status = UNKNOWN
        elif not found:
            status = NOT_PRESENT
        elif all(order is True for order in orders):
            status = FIXED
        else:
            status = UNKNOWN
        resolved = [{'version': v, 'scope': s, 'type': t, **({'classifier': c} if c else {})} for v, s, t, c in found]
        # The aggregates cover every variant, not only the ones shown.
        entry = dict(package, status=status, resolved=resolved[:MAX_RESOLVED_SHOWN], resolvedCount=len(resolved),
                     lowestResolved=lowest_version([v for v, _, _, _ in found]) if found else None,
                     scopes=sorted({s for _, s, _, _ in found}))
        if related:
            entry['related'] = related[:MAX_RESOLVED_SHOWN]
        if supplied:
            entry['supplied'] = True
        record['packages'].append(entry)
    statuses = {p['status'] for p in record['packages']}
    if VULNERABLE in statuses:
        record['outcome'] = AFFECTED
    elif veto is not None:
        record['reason'] = veto.code
    elif UNKNOWN in statuses:
        record['reason'] = ('related-package-present' if any('related' in p for p in record['packages'])
                            else 'provided-scope-only' if any(p.get('supplied') for p in record['packages'])
                            else 'version-order-unknown')
    elif statuses == {NOT_PRESENT}:
        record.update(outcome=NOT_AFFECTED, justification=COMPONENT_NOT_PRESENT)
    else:
        record.update(outcome=NOT_AFFECTED, justification=VULNERABLE_CODE_NOT_PRESENT)
    return record


# -- Evidence: VEX statement and issue comment ---------------------------------------------------

def _purl(coordinates, version=None):
    group, artifact = coordinates.split(':')
    return f'pkg:maven/{group}/{artifact}' + (f'@{version}' if version else '')


def product_id(record):
    """The product of a disposition: the repository at the revision, qualified by the module."""
    module = '' if record['module'] == '.' else '#' + record['module']
    return f'pkg:github/{record["repository"].lower()}@{record["revision"]}{module}'


def _justification(packages):
    return COMPONENT_NOT_PRESENT if all(p['status'] == NOT_PRESENT for p in packages) else VULNERABLE_CODE_NOT_PRESENT


def impact_statement(record, packages=None):
    """A fixed-template impact statement built from validated tokens only, for packages (default:
    every package of the record)."""
    packages = record['packages'] if packages is None else packages
    if _justification(packages) == COMPONENT_NOT_PRESENT:
        names = ', '.join(p['coordinates'] for p in packages)
        return (f'Module {record["module"]} does not resolve {names} in any scope at revision {record["revision"]} '
                f'({record["resolution"]["artifacts"]} resolved artifacts, {RESOLVER}); these exact coordinates only: '
                'a relocation to an unrelated name or a shaded copy is not detected.')
    parts = []
    for p in packages:
        if p['status'] == NOT_PRESENT:
            parts.append(f'{p["coordinates"]} is not resolved')
        else:
            versions = ', '.join(sorted({r['version'] for r in p['resolved']}))
            parts.append(f'{p["coordinates"]} resolves to {versions}, at or above the fixed version {p["fixed"]}')
    return f'In module {record["module"]} at revision {record["revision"]}: ' + '; '.join(parts) + f' ({RESOLVER}).'


def _timestamp(value):
    if not (isinstance(value, str) and re.fullmatch(r'[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z', value)):
        return False
    try:
        datetime.datetime.strptime(value, '%Y-%m-%dT%H:%M:%SZ')
    except ValueError:
        return False
    return True


def vex_document(record, timestamp):
    """An OpenVEX 0.2.0 document for a not_affected record, or None. One statement per identifier,
    naming only the packages that identifier concerns, with its own justification. The document id
    is derived from the record and the timestamp, so one id and version always name one content."""
    if record['outcome'] != NOT_AFFECTED:
        return None
    if not _timestamp(timestamp):
        raise AdvisoryError('the timestamp must be a valid RFC 3339 UTC time to the second')
    statements = []
    for advisory in record['advisories']:
        packages = [p for p in record['packages'] if advisory in p['advisories']]
        subcomponents = []
        for p in packages:
            if p['status'] == NOT_PRESENT:
                subcomponents.append({'@id': _purl(p['coordinates'])})
            else:
                subcomponents.extend({'@id': _purl(p['coordinates'], v)} for v in sorted({r['version'] for r in p['resolved']}))
        statements.append({'vulnerability': {'name': advisory},
                           'products': [{'@id': product_id(record), 'subcomponents': subcomponents}],
                           'status': NOT_AFFECTED, 'justification': _justification(packages),
                           'impact_statement': impact_statement(record, packages)})
    digest = _digest(json.dumps({'record': record, 'timestamp': timestamp}, sort_keys=True, separators=(',', ':')))
    return {
        '@context': 'https://openvex.dev/ns/v0.2.0',
        '@id': f'urn:ai-sdlc:vex:{digest}',
        'author': 'ai-sdlc dependency disposition',
        'timestamp': timestamp,
        'version': 1,
        'statements': statements,
    }


HEADLINES = {
    COMPONENT_NOT_PRESENT: 'Not affected: the package is not present',
    VULNERABLE_CODE_NOT_PRESENT: 'Not affected: the fixed version is already in use',
}
RESULT_WORDS = {NOT_PRESENT: 'not resolved in any scope', FIXED: 'fixed version in use',
                VULNERABLE: 'below the fixed version', UNKNOWN: 'order not determined'}


def render_comment(record):
    """The fixed-template issue comment of a not_affected record, or None for any other outcome
    (an affected or undetermined advisory continues in the flow and is not commented here)."""
    if record['outcome'] != NOT_AFFECTED:
        return None
    revision = record['revision'][:12]
    lines = [
        COMMENT_MARKER,
        f'**{HEADLINES[record["justification"]]}** (VEX `{NOT_AFFECTED}`, justification `{record["justification"]}`)',
        '',
        f'AI-SDLC resolved the dependencies of module `{record["module"]}` at `{revision}` before any generation. '
        f'For {", ".join(record["advisories"])}, no change is needed, so none was made.',
        '',
        '| Package | Advisories | Fixed in (advisory) | Resolved in the module | Result |',
        '|---|---|---|---|---|',
    ]
    for p in record['packages']:
        resolved = ', '.join(f'{r["version"]} ({r["scope"]})' for r in p['resolved']) or 'none'
        if p.get('resolvedCount', 0) > len(p['resolved']):
            resolved += f', and {p["resolvedCount"] - len(p["resolved"])} more'
        lines.append(f'| `{p["coordinates"]}` | {", ".join(p["advisories"])} | {p["fixed"]} | {resolved} | '
                     f'{RESULT_WORDS[p["status"]]} |')
    lines += [
        '',
        f'Evidence: `{RESOLVER}` on the base revision resolved {record["resolution"]["artifacts"]} artifacts '
        f'(all scopes, transitive dependencies included); SHA-256 of the listing `{record["resolution"]["sha256"]}`. '
        'The disposition record and its VEX statement are kept with the run.',
        '',
        'The check used the package and fixed version that the advisory states. If the advisory names another '
        'package or a different fixed version, correct the reported finding and label the issue again.',
    ]
    return '\n'.join(lines) + '\n'


# -- CLI -----------------------------------------------------------------------------------------------

class Oversized(AdvisoryError):
    pass


def _read(path, bound, errors='strict'):
    with open(path, 'rb') as handle:
        data = handle.read(bound + 1)
    if len(data) > bound:
        raise Oversized(f'{os.path.basename(path)} exceeds its size bound')
    return data.decode('utf-8', errors)


def _resolver_output(path, bound=MAX_LIST_BYTES):
    """A resolver output file as text: '' when it is missing or unreadable (a resolver failure), None
    when it exceeds its bound. Undecodable bytes become U+FFFD, which no listing or tree line accepts
    (resolution-malformed or resolution-incomplete, never a refusal without a record)."""
    try:
        if not os.path.isfile(path):
            return ''
        return _read(path, bound, errors='replace')
    except Oversized:
        return None
    except OSError:
        return ''


# -- Bounded summary (the Tekton result routing reads) ----------------------------------------------

# The summary travels as a JSON string inside the step's termination message. The kubelet bounds each
# container's message at 4096 bytes and a pod's at 12 KiB, shared by this pod's five containers, so a
# step's whole message stays within 2457 bytes (the task test pins it). SUMMARY_BUDGET bounds the
# summary as Go marshals it (quotes and backslashes escaped, <, > and & as \u00XX), which leaves room
# for Tekton's own entries. A summary over budget is replaced by a minimal undetermined one, never
# truncated (#1732 stage 3 design review, V7).
SUMMARY_BUDGET = 2300
SUMMARY_FIELDS = ('advisories', 'advisorySource', 'comment', 'issueSHA256', 'justification', 'listingArtifacts',
                  'listingSHA256', 'listingVerified', 'mavenExitCode', 'module', 'outcome', 'packages', 'reason',
                  'recordSHA256', 'repository', 'revision', 'treeArtifacts', 'uncoveredProfiles', 'vex',
                  'wrapperMavenVersion')
# The reasons the decide step sets itself (every other reason is the check's record reason).
SUMMARY_REASONS = ('check-error', 'check-refused', 'issue-too-large', 'no-advisory', 'summary-too-large')


def lowest_version(versions):
    """The version every other one is at or above in Maven's order, or None when that cannot be claimed."""
    for candidate in sorted(set(versions)):
        if all(other == candidate or decide_version(other, candidate) is True for other in versions):
            return candidate
    return None


def summary_packages(record):
    """The minimal per-package rows of a record: coordinates, fixed version, status, lowest resolved
    version, resolved count and scopes. Only validated tokens."""
    rows = []
    for p in record['packages']:
        resolved = p.get('resolved') or []
        rows.append({'coordinates': p['coordinates'], 'fixed': p['fixed'], 'status': p['status'],
                     'lowestResolved': p['lowestResolved'] if 'lowestResolved' in p else
                     (lowest_version([r['version'] for r in resolved]) if resolved else None),
                     'resolvedCount': p.get('resolvedCount', len(resolved)),
                     'scopes': p['scopes'] if 'scopes' in p else sorted({r['scope'] for r in resolved})})
    return rows


def uncovered_profiles(record):
    """The tokens of the profiles the check found uncovered (an id, or id:property for a keyed one): the
    same list check_uncovered refused on, never a re-derivation."""
    return list(record['resolution']['profiles'].get('uncovered') or [])


def marshalled_size(text):
    """The bytes text takes as a JSON string marshalled by Go's encoding/json, or more: ASCII-escaped
    here (Go keeps UTF-8), plus the HTML escapes Go adds for <, > and &."""
    return len(json.dumps(text)) + 5 * sum(text.count(c) for c in '<>&')


def encode_summary(summary):
    """The compact JSON of summary, or of its minimal undetermined form when it exceeds SUMMARY_BUDGET.
    Every field of SUMMARY_FIELDS is present in either form."""
    if sorted(summary) != sorted(SUMMARY_FIELDS):
        raise ValueError('a summary has exactly the summary fields')
    text = json.dumps(summary, separators=(',', ':'), sort_keys=True)
    if marshalled_size(text) <= SUMMARY_BUDGET:
        return text
    minimal = dict(summary, outcome=UNDETERMINED, justification=None, reason='summary-too-large', advisories=[],
                   packages=[], uncoveredProfiles=[], comment=False, vex=False)
    return json.dumps(minimal, separators=(',', ':'), sort_keys=True)


def _write(directory, name, text):
    path = os.path.join(directory, name)
    flags = os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, 'O_NOFOLLOW', 0)
    with os.fdopen(os.open(path, flags, 0o644), 'w', encoding='utf-8') as handle:
        handle.write(text)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    sub = parser.add_subparsers(dest='command', required=True)
    advisory = sub.add_parser('advisory', help='print the advisory an issue body names (JSON), or null')
    advisory.add_argument('--issue', required=True, help='the issue body (Markdown)')
    check = sub.add_parser('decide', help='decide the disposition from a resolved dependency listing')
    check.add_argument('--issue', required=True, help='the issue body (Markdown)')
    check.add_argument('--dependency-list', required=True, help='maven-dependency-plugin list output for the module')
    check.add_argument('--dependency-tree', required=True,
                       help='maven-dependency-plugin tree output of the same run, the independent count that '
                            'detects a cut-off listing')
    check.add_argument('--effective-pom', required=True,
                       help='maven-help-plugin effective-pom output of the same run, refused when it configures '
                            'the dependency plugin')
    check.add_argument('--baseline-list', required=True,
                       help='maven-dependency-plugin list output of a run without any override, refused '
                            '(resolution-drift) when it resolved other artifacts')
    check.add_argument('--reported-profiles', required=True,
                       help='maven-help-plugin all-profiles block of the baseline run, which the walked parent '
                            'chain must match')
    check.add_argument('--checkout', required=True, help='the checkout root the module and local parents are read from')
    check.add_argument('--local-repository', action='append', required=True,
                       help='a local repository parent POMs are read from, in Maven\'s order (repeatable)')
    check.add_argument('--resolver-exit', type=int, default=0, help="the resolver's exit code")
    check.add_argument('--module', required=True, help='the module the listing was resolved for')
    check.add_argument('--repository', required=True)
    check.add_argument('--revision', required=True, help='the full commit SHA the listing was resolved at')
    check.add_argument('--timestamp', required=True, help='RFC 3339 UTC time for the VEX document')
    check.add_argument('--out', required=True, help='directory for disposition.json, comment.md and vex.json')
    args = parser.parse_args(argv)
    try:
        body = _read(args.issue, MAX_BODY_BYTES)
        found, source = parse_advisory(body)
        if args.command == 'advisory':
            print(json.dumps(found and dict(found, source=source), sort_keys=True))
            return 0
        if found is None:
            print('the issue names no dependency advisory', file=sys.stderr)
            return 3
        listing, tree, effective_pom, baseline, profiles, models = '', '', '', '', '', []
        if args.resolver_exit == 0:
            # Missing or empty: resolution-failed; oversized: resolution-too-large.
            listing = _resolver_output(args.dependency_list)
            tree = _resolver_output(args.dependency_tree)
            effective_pom = _resolver_output(args.effective_pom, MAX_POM_BYTES)
            baseline = _resolver_output(args.baseline_list)
            profiles = _resolver_output(args.reported_profiles)
            if valid_module(args.module):
                try:
                    models = read_models(args.checkout, args.module, args.local_repository)
                except ListingError as error:
                    models = error
                except OSError:
                    models = ListingError('resolution-malformed', 'a POM of the model cannot be read')
        record = decide(found, source, listing, repository=args.repository, revision=args.revision, tree=tree,
                        effective_pom=effective_pom, baseline=baseline, models=models, profiles=profiles,
                        module=args.module, resolver_exit=args.resolver_exit, unchecked=unchecked_packages(body, found))
        vex = vex_document(record, args.timestamp)
        comment = render_comment(record)
    except (AdvisoryError, OSError, UnicodeDecodeError, ValueError) as error:
        print(f'refused: {error}', file=sys.stderr)
        return 2
    try:
        os.makedirs(args.out, exist_ok=True)
    except OSError as error:
        print(f'refused: {error}', file=sys.stderr)
        return 2
    _write(args.out, 'disposition.json', json.dumps(record, indent=2, sort_keys=True) + '\n')
    for name in ('comment.md', 'vex.json'):
        try:
            os.unlink(os.path.join(args.out, name))
        except FileNotFoundError:
            pass
    if comment:
        _write(args.out, 'comment.md', comment)
    if vex:
        _write(args.out, 'vex.json', json.dumps(vex, indent=2, sort_keys=True) + '\n')
    print(json.dumps({'outcome': record['outcome'], 'justification': record['justification'], 'reason': record['reason']},
                     sort_keys=True))
    return 0


if __name__ == '__main__':
    sys.exit(main())
