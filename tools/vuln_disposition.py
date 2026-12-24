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
resolution, a malformed listing, a module mismatch, or a version whose order against the fixed
version depends on a qualifier (decide_version).

Advisory sources (parse_advisory):

- the intake's machine-readable marker, one canonical line of its own in an intake issue:

      <!-- ai-sdlc-dependency-check: {"advisories":[...],"ecosystem":"maven","module":"...",
           "packages":[{"coordinates":"group:artifact","fixed":"1.10.0","installed":"1.9"}]} -->

  (on one line; "installed" is optional);
- a plain issue's reported finding, one quoted line per package in a fixed grammar (FINDING):

      > rest-villains: CVE-2022-42889 critical, package org.apache.commons:commons-text@1.9, fixed in 1.10.0.

Outputs (decide): a disposition record (RESULT_SCHEMA) with the evidence per package, an OpenVEX
statement for a not_affected disposition (vex_document) and a fixed-template issue comment
(render_comment) built only from validated tokens, never from advisory or issue prose.

Stdlib only and self-contained, like maven_update: a later catalog task can embed this file as it
is.
"""
import argparse
import hashlib
import json
import os
import re
import sys

RESULT_SCHEMA = 'ai-sdlc.dependency-disposition/v1'
MARKER_PREFIX = '<!-- ai-sdlc-dependency-check: '
MARKER_SUFFIX = ' -->'
# Any spelling of the marker name (ASCII-only folding, any separators), as maven_update.MARKER_NAME:
# outside its one line a body holds none, so a near-miss second marker refuses the body.
MARKER_NAME = re.compile(r'ai[\W_]*sdlc[\W_]*dependency[\W_]*check', re.ASCII | re.IGNORECASE)
COMMENT_MARKER = '<!-- ai-sdlc:dependency-disposition v1 -->'
RESOLVER = 'org.apache.maven.plugins:maven-dependency-plugin:3.8.1:list'

MAX_MARKER_BYTES = 4096
MAX_BODY_BYTES = 256 * 1024
MAX_LIST_BYTES = 2 * 1024 * 1024
MAX_LIST_LINES = 20000
MAX_PACKAGES = 16
MAX_ADVISORIES = 32
MAX_RESOLVED_SHOWN = 8

# The intake's grammars (maven_update.COORDINATE and VERSION, vuln_schema identifiers).
COORDINATE = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}')
VERSION = re.compile(r'[0-9][0-9A-Za-z._+-]{0,63}')
ADVISORY = re.compile(r'CVE-[0-9]{4}-[0-9]{4,7}|GHSA(?:-[23456789cfghjmpqrvwx]{4}){3}')
SEGMENT = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}')
REPOSITORY = re.compile(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9_.-]{1,100}')
REVISION = re.compile(r'[0-9a-f]{40}')
SEVERITY = ('critical', 'high', 'medium', 'low', 'unknown')

# A plain issue's reported finding: a quoted line, module, advisory, severity, package, an optional
# installed version and the fixed version.
FINDING = re.compile(
    r'> (?P<module>[A-Za-z0-9_.][A-Za-z0-9_./-]{0,199}): (?P<advisory>CVE-[0-9]{4}-[0-9]{4,7}|GHSA(?:-[23456789cfghjmpqrvwx]{4}){3}) '
    r'(?P<severity>critical|high|medium|low|unknown), package (?P<group>[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}):'
    r'(?P<artifact>[A-Za-z0-9_][A-Za-z0-9_.-]{0,99})(?:@(?P<installed>[0-9][0-9A-Za-z._+-]{0,63}))?, '
    r'fixed in (?P<fixed>[0-9][0-9A-Za-z._+-]{0,63})\.')
# A line that starts like a reported finding but does not match FINDING refuses the body, so a
# near-miss never silently drops a package from the check.
FINDING_LIKE = re.compile(r'>\s*[^\s:]+:\s*(?:CVE|GHSA)-', re.IGNORECASE)

# One resolved artifact of `maven-dependency-plugin:list -DoutputFile=...`:
# group:artifact:type[:classifier]:version:scope, then optionally " (optional)" and the JPMS module
# name the plugin appends (" -- module name", optionally " (auto)" or " [auto]").
TOKEN = r'[A-Za-z0-9_.+-]{1,200}'
LISTED = re.compile(
    rf'   (?P<group>{TOKEN}):(?P<artifact>{TOKEN}):(?P<type>{TOKEN})(?::(?P<classifier>{TOKEN}))?:(?P<version>{TOKEN}):'
    r'(?P<scope>compile|provided|runtime|test|system|import)'
    r'(?: \(optional\))?(?: -- module [A-Za-z0-9_.$]{1,200}(?: \(auto\)| \[auto\])?)?')
LIST_HEADER = 'The following files have been resolved:'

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
    'resolution-malformed',  # the listing is not the resolver's output (unknown line, no header)
    'resolution-too-large',  # the listing exceeds its bound
    'module-mismatch',       # the listing was resolved for another module than the advisory names
    'version-order-unknown', # a resolved version cannot be ordered against the fixed version
))

# Qualifiers Maven orders as the release itself (ComparableVersion aliases of "").
RELEASE_ALIASES = frozenset(('', 'ga', 'final', 'release'))
# Qualifiers Maven orders before the release: alpha, beta, milestone, rc (and cr), snapshot, and
# their one-letter forms followed by a number.
PRE_RELEASE = re.compile(r'(?:alpha|beta|milestone|rc|cr|snapshot|[abm](?=[0-9]))[0-9._-]*', re.ASCII)
NUMERIC = re.compile(r'[0-9]+(?:\.[0-9]+)*')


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
    """The canonical advisory (sorted advisories, packages sorted by coordinates) or AdvisoryError."""
    if not isinstance(advisory, dict) or set(advisory) != {'advisories', 'ecosystem', 'module', 'packages'}:
        raise AdvisoryError('the advisory must hold exactly advisories, ecosystem, module and packages')
    if advisory['ecosystem'] != 'maven':
        raise AdvisoryError('only the maven ecosystem is checked')
    if not valid_module(advisory['module']):
        raise AdvisoryError('the module is not a clean relative directory')
    ids = advisory['advisories']
    if (not isinstance(ids, list) or not 1 <= len(ids) <= MAX_ADVISORIES
            or not all(isinstance(i, str) and ADVISORY.fullmatch(i) for i in ids) or len(set(ids)) != len(ids)):
        raise AdvisoryError('advisories must be 1 to 32 distinct CVE or GHSA identifiers')
    packages = advisory['packages']
    if not isinstance(packages, list) or not 1 <= len(packages) <= MAX_PACKAGES:
        raise AdvisoryError('packages must hold 1 to 16 entries')
    seen = set()
    canonical = []
    for package in packages:
        if not isinstance(package, dict) or not {'coordinates', 'fixed'} <= set(package) <= {'coordinates', 'fixed', 'installed'}:
            raise AdvisoryError('a package holds exactly coordinates, fixed and optionally installed')
        coordinates = package['coordinates']
        parts = coordinates.split(':') if isinstance(coordinates, str) else []
        if len(parts) != 2 or not all(COORDINATE.fullmatch(p) for p in parts):
            raise AdvisoryError('coordinates must be group:artifact')
        if coordinates in seen:
            raise AdvisoryError('a package is named twice')
        seen.add(coordinates)
        for key in ('fixed', 'installed'):
            if key in package and not (isinstance(package[key], str) and VERSION.fullmatch(package[key])):
                raise AdvisoryError(f'{key} must be a release version')
        canonical.append({key: package[key] for key in sorted(package)})
    return {'advisories': sorted(ids), 'ecosystem': 'maven', 'module': advisory['module'],
            'packages': sorted(canonical, key=lambda p: p['coordinates'])}


def render_marker(advisory):
    """The intake's marker line for an advisory; AdvisoryError when it is invalid or too large."""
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
    entries = []
    for raw in body.split('\n'):
        line = raw.rstrip('\r').strip(' ')
        match = FINDING.fullmatch(line)
        if match:
            entries.append(match)
        elif FINDING_LIKE.match(line):
            raise AdvisoryError('a reported finding line does not follow the finding grammar')
    if not entries:
        return None
    modules = {m['module'].rstrip('/') for m in entries}
    if len(modules) != 1:
        raise AdvisoryError('the reported findings name more than one module')
    packages = {}
    for m in entries:
        coordinates = f'{m["group"]}:{m["artifact"]}'
        package = {'coordinates': coordinates, 'fixed': m['fixed']}
        if m['installed']:
            package['installed'] = m['installed']
        if packages.get(coordinates, package) != package:
            raise AdvisoryError('the reported findings give one package two fixed or installed versions')
        packages[coordinates] = package
    return validate_advisory({'advisories': sorted({m['advisory'] for m in entries}), 'ecosystem': 'maven',
                              'module': modules.pop(), 'packages': list(packages.values())})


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
    return artifacts


# -- Version order ---------------------------------------------------------------------------------

def _split(version):
    """(numeric release prefix as ints, lower-case qualifier without its leading separator)."""
    match = NUMERIC.match(version)
    if not match:
        return None, None
    numbers = [int(part) for part in match.group().split('.')]
    qualifier = version[match.end():].lower()
    if qualifier[:1] in ('.', '-', '_'):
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
    if r_rank == 0:
        return True
    return True if r_qualifier == f_qualifier else None


# -- Decision ----------------------------------------------------------------------------------------

def _digest(text):
    return hashlib.sha256(text.encode()).hexdigest()


def decide(advisory, source, listing, *, repository, revision, module, resolver_exit=0):
    """The disposition record of advisory against the resolved listing of module at revision.

    resolver_exit is the resolver's exit code: anything but 0 is undetermined. The listing must
    have been resolved for the advisory's module. The record holds only validated tokens and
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
    record = {'schema': RESULT_SCHEMA, 'repository': repository, 'revision': revision, 'module': advisory['module'],
              'ecosystem': 'maven', 'advisories': advisory['advisories'], 'advisorySource': source,
              'outcome': UNDETERMINED, 'justification': None, 'reason': None, 'packages': [],
              'resolution': {'tool': RESOLVER, 'exitCode': resolver_exit if isinstance(resolver_exit, int) else None,
                             'artifacts': None, 'sha256': None}}
    try:
        if module != advisory['module']:
            raise ListingError('module-mismatch', 'the listing was resolved for another module')
        if resolver_exit != 0:
            raise ListingError('resolution-failed', 'the resolver did not complete')
        artifacts = parse_listing(listing)
    except ListingError as error:
        record['reason'] = error.code
        record['packages'] = [dict(p, status=UNKNOWN, resolved=[]) for p in advisory['packages']]
        return record
    record['resolution'].update(artifacts=len(artifacts), sha256=_digest(listing))
    for package in advisory['packages']:
        group, artifact = package['coordinates'].split(':')
        found = sorted({(a['version'], a['scope'], a['type'], a['classifier']) for a in artifacts
                        if a['group'] == group and a['artifact'] == artifact})
        orders = [decide_version(version, package['fixed']) for version, _, _, _ in found]
        if not found:
            status = NOT_PRESENT
        elif any(order is False for order in orders):
            status = VULNERABLE
        elif all(order is True for order in orders):
            status = FIXED
        else:
            status = UNKNOWN
        resolved = [{'version': v, 'scope': s, 'type': t, **({'classifier': c} if c else {})} for v, s, t, c in found]
        record['packages'].append(dict(package, status=status, resolved=resolved[:MAX_RESOLVED_SHOWN],
                                       resolvedCount=len(resolved)))
    statuses = {p['status'] for p in record['packages']}
    if VULNERABLE in statuses:
        record['outcome'] = AFFECTED
    elif UNKNOWN in statuses:
        record['reason'] = 'version-order-unknown'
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
    return f'pkg:github/{record["repository"]}@{record["revision"]}{module}'


def impact_statement(record):
    """A fixed-template impact statement built from validated tokens only."""
    if record['justification'] == COMPONENT_NOT_PRESENT:
        names = ', '.join(p['coordinates'] for p in record['packages'])
        return (f'Module {record["module"]} does not resolve {names} in any scope at revision {record["revision"]} '
                f'({record["resolution"]["artifacts"]} resolved artifacts, {RESOLVER}).')
    parts = []
    for p in record['packages']:
        if p['status'] == NOT_PRESENT:
            parts.append(f'{p["coordinates"]} is not resolved')
        else:
            versions = ', '.join(sorted({r['version'] for r in p['resolved']}))
            parts.append(f'{p["coordinates"]} resolves to {versions}, at or above the fixed version {p["fixed"]}')
    return f'In module {record["module"]} at revision {record["revision"]}: ' + '; '.join(parts) + f' ({RESOLVER}).'


def vex_document(record, timestamp):
    """An OpenVEX 0.2.0 document with one statement per advisory for a not_affected record, or None.
    The document id is derived from the record, so the same evidence yields the same id."""
    if record['outcome'] != NOT_AFFECTED:
        return None
    if not (isinstance(timestamp, str) and re.fullmatch(r'[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z', timestamp)):
        raise AdvisoryError('the timestamp must be RFC 3339 UTC to the second')
    subcomponents = []
    for p in record['packages']:
        if p['status'] == NOT_PRESENT:
            subcomponents.append({'@id': _purl(p['coordinates'])})
        else:
            subcomponents.extend({'@id': _purl(p['coordinates'], v)} for v in sorted({r['version'] for r in p['resolved']}))
    digest = _digest(json.dumps(record, sort_keys=True, separators=(',', ':')))
    product = {'@id': product_id(record), 'subcomponents': subcomponents}
    return {
        '@context': 'https://openvex.dev/ns/v0.2.0',
        '@id': f'urn:ai-sdlc:vex:{digest}',
        'author': 'ai-sdlc dependency disposition',
        'timestamp': timestamp,
        'version': 1,
        'statements': [{'vulnerability': {'name': advisory}, 'products': [product], 'status': NOT_AFFECTED,
                        'justification': record['justification'], 'impact_statement': impact_statement(record)}
                       for advisory in record['advisories']],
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
        '| Package | Fixed in (advisory) | Resolved in the module | Result |',
        '|---|---|---|---|',
    ]
    for p in record['packages']:
        resolved = ', '.join(f'{r["version"]} ({r["scope"]})' for r in p['resolved']) or 'none'
        if p.get('resolvedCount', 0) > len(p['resolved']):
            resolved += f', and {p["resolvedCount"] - len(p["resolved"])} more'
        lines.append(f'| `{p["coordinates"]}` | {p["fixed"]} | {resolved} | {RESULT_WORDS[p["status"]]} |')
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

def _read(path, bound):
    with open(path, 'rb') as handle:
        data = handle.read(bound + 1)
    if len(data) > bound:
        raise AdvisoryError(f'{os.path.basename(path)} exceeds its size bound')
    return data.decode('utf-8')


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
    check.add_argument('--resolver-exit', type=int, default=0, help="the resolver's exit code")
    check.add_argument('--module', required=True, help='the module the listing was resolved for')
    check.add_argument('--repository', required=True)
    check.add_argument('--revision', required=True, help='the full commit SHA the listing was resolved at')
    check.add_argument('--timestamp', required=True, help='RFC 3339 UTC time for the VEX document')
    check.add_argument('--out', required=True, help='directory for disposition.json, comment.md and vex.json')
    args = parser.parse_args(argv)
    try:
        found, source = parse_advisory(_read(args.issue, MAX_BODY_BYTES))
        if args.command == 'advisory':
            print(json.dumps(found and dict(found, source=source), sort_keys=True))
            return 0
        if found is None:
            print('the issue names no dependency advisory', file=sys.stderr)
            return 3
        listing = _read(args.dependency_list, MAX_LIST_BYTES) if args.resolver_exit == 0 else ''
        record = decide(found, source, listing, repository=args.repository, revision=args.revision,
                        module=args.module, resolver_exit=args.resolver_exit)
        vex = vex_document(record, args.timestamp)
        comment = render_comment(record)
    except (AdvisoryError, OSError, UnicodeDecodeError) as error:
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
