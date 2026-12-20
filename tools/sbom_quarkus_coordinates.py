"""Check a syft CycloneDX SBOM strictly and correct Quarkus fast-jar Maven coordinates.

syft takes a jar's groupId from META-INF/maven/**/pom.properties. A jar built
without one (every OpenTelemetry and gRPC jar, for example) gets a guessed
groupId (pkg:maven/io.opentelemetry.api/opentelemetry-api instead of
pkg:maven/io.opentelemetry/opentelemetry-api), which hides it from
purl-matching advisories. Quarkus names every fast-jar library
lib/main/<groupId>.<artifactId>-<version>.jar (lib/boot alike), and that name
carries the real groupId.

The document is decoded as JSON, never as text: any input that is not one
complete JSON object (truncated, trailing data, a stray character, a
duplicate key, NaN, a number that is not finite such as 1e400) is refused,
and so is one without a Maven package (a purl
pkg:maven/<groupId>/<artifactId>@<version>, each part non-empty, with
optional key=value qualifiers and a subpath; every part, raw and
percent-decoded, free of whitespace, control characters and lone
surrogates, with no raw # ? @ & = inside a part, unique qualifier keys,
and no "/" in the groupId or artifactId even percent-encoded). A component is rewritten only when all of
these hold; anything that does not match exactly is left as syft wrote it:

- syft's java-archive-cataloger found it at exactly one
  /deployments/lib/main or /deployments/lib/boot path, not inside another
  archive (syft:metadata:virtualPath equals that path);
- it has no group and no pom.properties evidence: no property named
  syft:metadata:-:groupID or syft:metadata:-:artifactID (names compared after
  JSON decoding, so an escaped spelling is the same name), and its properties
  are a list of {"name": string, "value": string} objects;
- the file name is exactly <group>.<name>-<version>.jar with syft's own name
  and version, the name holds no dot, <name>-<version> has exactly one
  "-<digit>" boundary (the artifactId/version split is the only one
  possible), and the purl is pkg:maven/<x>/<name>@<version> with no
  qualifier.

Then group and purl become <group>, and the property
ai-sdlc:maven:coordinates=quarkus-fast-jar-filename records why. A candidate
that fails a later rule keeps syft's coordinates and gets
ai-sdlc:maven:coordinates=syft-inferred. bom-ref, cpe and dependencies are not
rewritten (bom-ref is an opaque identifier).

The output is canonical: json.dumps(indent=2, ensure_ascii=True) of the
decoded document in syft's key order plus one line feed, so the same input
always gives the same bytes. With --subject-name, --subject-version and
--commit-time (the Tekton sbom step), it also checks the subject and replaces
the two volatile fields: serialNumber (derived from <name>@<version>) and
metadata.timestamp (the commit time).

The Tekton task runtime/k8s/deploy/tekton-ci/ci/task-oci-image-append.yaml
embeds a byte-identical copy of this file; a test keeps them equal.
Standard library only.
"""

import argparse
import datetime
import hashlib
import json
import math
import re
import sys
import unicodedata
import urllib.parse

PROPERTY = 'ai-sdlc:maven:coordinates'
FROM_NAME = 'quarkus-fast-jar-filename'
INFERRED = 'syft-inferred'
POM_EVIDENCE = ('syft:metadata:-:groupID', 'syft:metadata:-:artifactID')
LIB_PATH = re.compile(r'/deployments/lib/(?:main|boot)/[A-Za-z0-9._-]+\.jar')
NAME = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_-]*')
VERSION = re.compile(r'[0-9][A-Za-z0-9._-]*')
GROUP = re.compile(r'[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)*')
PURL = re.compile(r'pkg:maven/([A-Za-z0-9._-]+)/(.+)')
BOUNDARY = re.compile(r'-[0-9]')
QUALIFIER_KEY = re.compile(r'[A-Za-z0-9._-]+')
PERCENT = re.compile(r'%(?![0-9A-Fa-f]{2})')
RAW_SEPARATORS = '#?@&='


class Refused(Exception):
    """The input is not a document this program accepts."""


def _unique(pairs):
    keys = [key for key, _ in pairs]
    if len(keys) != len(set(keys)):
        raise Refused('a JSON object repeats a key')
    return dict(pairs)


def _constant(name):
    raise Refused('the document holds %s, which is not JSON' % name)


def _float(text):
    value = float(text)
    if not math.isfinite(value):
        raise Refused('the document holds the number %s, which is not finite' % text)
    return value


def decode(data):
    """One complete JSON object, or Refused."""
    try:
        text = data.decode('utf-8')
        document = json.loads(text, object_pairs_hook=_unique, parse_constant=_constant, parse_float=_float)
    except (UnicodeDecodeError, ValueError, RecursionError) as error:
        raise Refused('the document is not valid JSON: %s' % error) from None
    if not isinstance(document, dict):
        raise Refused('the document is not a JSON object')
    return document


def _properties(component):
    """The component's properties as (name, value) pairs, or None when they
    are not a list of exactly {"name": string, "value": string}."""
    properties = component.get('properties')
    if not isinstance(properties, list):
        return None
    pairs = []
    for item in properties:
        if not (isinstance(item, dict) and set(item) == {'name', 'value'}
                and isinstance(item['name'], str) and isinstance(item['value'], str)):
            return None
        pairs.append((item['name'], item['value']))
    return pairs


def _candidate_path(pairs):
    """The lib/main or lib/boot path of a top-level jar syft found once, or None."""
    names = [name for name, _ in pairs]
    values = dict(pairs)
    if any(names.count(key) != 1 for key in ('syft:package:foundBy', 'syft:location:0:path', 'syft:metadata:virtualPath')):
        return None
    if values['syft:package:foundBy'] != 'java-archive-cataloger' or 'syft:location:1:path' in values:
        return None
    path = values['syft:location:0:path']
    if values['syft:metadata:virtualPath'] != path or not LIB_PATH.fullmatch(path):
        return None
    return path


def _group_from_name(component, path):
    name, version, purl = component.get('name'), component.get('version'), component.get('purl')
    if not all(isinstance(v, str) for v in (name, version, purl)):
        return None
    if not (NAME.fullmatch(name) and VERSION.fullmatch(version)):
        return None
    base = path.rsplit('/', 1)[1]
    suffix = '.%s-%s.jar' % (name, version)
    if len(base) <= len(suffix) or not base.endswith(suffix):
        return None
    group = base[:-len(suffix)]
    if not GROUP.fullmatch(group) or len(BOUNDARY.findall('%s-%s' % (name, version))) != 1:
        return None
    match = PURL.fullmatch(purl)
    if not match or match.group(2) != '%s@%s' % (name, version):
        return None
    return group


def _clean(text):
    """No whitespace or control character: C0, DEL, C1 (category Cc), any
    character str.isspace() accepts, or a Unicode separator (Zs, Zl, Zp);
    and no lone surrogate (category Cs: the text must encode as UTF-8)."""
    return not any(c.isspace() or unicodedata.category(c) in ('Cc', 'Cs', 'Zs', 'Zl', 'Zp') for c in text)


def _segment(raw):
    """A purl segment decoded, or None: no raw separator (# ? @ & =; they
    must be percent-encoded inside a segment), every % starts a two-digit
    escape, the escapes decode to UTF-8, and the result is non-empty and
    clean."""
    if not raw or any(c in RAW_SEPARATORS for c in raw) or PERCENT.search(raw):
        return None
    try:
        value = urllib.parse.unquote(raw, encoding='utf-8', errors='strict')
    except UnicodeDecodeError:
        return None
    return value if value and _clean(value) else None


def maven_purl(purl):
    """Whether purl is pkg:maven/<groupId>/<artifactId>@<version>, with
    optional ?key=value&... qualifiers (keys unique, compared
    case-insensitively) and #sub/path, every part non-empty and free of
    whitespace and control characters, raw and decoded; the groupId and
    artifactId hold no "/" even percent-encoded (as GROUP requires)."""
    if not isinstance(purl, str) or not _clean(purl) or not purl.startswith('pkg:maven/'):
        return False
    rest, _, subpath = purl[len('pkg:maven/'):].partition('#')
    if '#' in purl and not all(_segment(s) not in (None, '.', '..') for s in subpath.split('/')):
        return False
    rest, mark, qualifiers = rest.partition('?')
    if mark:
        keys = set()
        for pair in qualifiers.split('&'):
            key, equals, value = pair.partition('=')
            if not (equals and QUALIFIER_KEY.fullmatch(key) and _segment(value) is not None) or key.lower() in keys:
                return False
            keys.add(key.lower())
    path, at, version = rest.rpartition('@')
    if not at or _segment(version) is None or '/' in version:
        return False
    parts = [_segment(part) for part in path.split('/')]
    return len(parts) == 2 and all(part is not None and '/' not in part for part in parts)


def correct(component):
    """The component with corrected coordinates, and FROM_NAME, INFERRED or
    None (not a candidate: returned unchanged)."""
    if not isinstance(component, dict) or 'group' in component:
        return component, None
    pairs = _properties(component)
    if pairs is None or any(name in POM_EVIDENCE or name == PROPERTY for name, _ in pairs):
        return component, None
    path = _candidate_path(pairs)
    if path is None:
        return component, None
    group = _group_from_name(component, path)
    verdict = FROM_NAME if group else INFERRED
    corrected = {}
    for key, value in component.items():
        if key == 'name' and group:
            corrected['group'] = group
        if key == 'purl' and group:
            value = 'pkg:maven/%s/%s@%s' % (group, component['name'], component['version'])
        if key == 'properties':
            value = value + [{'name': PROPERTY, 'value': verdict}]
        corrected[key] = value
    return corrected, verdict


def serial_number(subject):
    """A UUID-shaped serial derived from <name>@<version> (version nibble 8)."""
    h = hashlib.sha256(subject.encode()).hexdigest()
    return 'urn:uuid:%s-%s-8%s-8%s-%s' % (h[0:8], h[8:12], h[13:16], h[17:20], h[20:32])


def process(data, subject_name=None, subject_version=None, commit_time=None):
    """(canonical output bytes, summary) or Refused."""
    document = decode(data)
    if document.get('bomFormat') != 'CycloneDX' or document.get('specVersion') != '1.5':
        raise Refused('the SBOM is not CycloneDX 1.5')
    components = document.get('components')
    if not isinstance(components, list):
        raise Refused('the SBOM has no component list')
    metadata = document.get('metadata')
    if subject_name is not None:
        subject = metadata.get('component') if isinstance(metadata, dict) else None
        if not (isinstance(subject, dict) and subject.get('name') == subject_name
                and subject.get('version') == subject_version):
            raise Refused('the SBOM does not describe %s@%s' % (subject_name, subject_version))
        if not (isinstance(document.get('serialNumber'), str) and isinstance(metadata.get('timestamp'), str)):
            raise Refused('the SBOM lacks serialNumber or metadata.timestamp')
        document['serialNumber'] = serial_number('%s@%s' % (subject_name, subject_version))
        metadata['timestamp'] = datetime.datetime.fromtimestamp(commit_time, datetime.timezone.utc).strftime(
            '%Y-%m-%dT%H:%M:%SZ')
    created = metadata['timestamp'] if subject_name is not None else '-'
    counts = {FROM_NAME: 0, INFERRED: 0}
    for index, component in enumerate(components):
        components[index], verdict = correct(component)
        if verdict:
            counts[verdict] += 1
    maven = sum(1 for c in components
                if isinstance(c, dict) and maven_purl(c.get('purl')))
    if not maven:
        raise Refused('the SBOM lists no Maven package; the fast-jar was not inventoried')
    try:
        output = (json.dumps(document, indent=2, ensure_ascii=True, allow_nan=False) + '\n').encode()
    except (ValueError, TypeError, RecursionError) as error:
        raise Refused('the document cannot be written as JSON: %s' % error) from None
    return output, {'components': len(components), 'maven': maven, 'corrected': counts[FROM_NAME],
                    'inferred': counts[INFERRED], 'created': created}


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('input', help="syft's cyclonedx-json@1.5 output")
    parser.add_argument('output', help='where the checked, corrected document is written')
    parser.add_argument('--subject-name', help='the image name metadata.component must carry')
    parser.add_argument('--subject-version', help='the image digest metadata.component must carry')
    parser.add_argument('--commit-time', help='seconds since the epoch, the new metadata.timestamp')
    parser.add_argument('--max-bytes', type=int, default=16 << 20, help='the largest input and output accepted')
    parser.add_argument('--summary', help='write "<components> <maven> <corrected> <inferred> <timestamp or ->" here')
    args = parser.parse_args(argv)
    step = (args.subject_name, args.subject_version, args.commit_time)
    if any(v is not None for v in step) and not all(v is not None for v in step):
        parser.error('--subject-name, --subject-version and --commit-time go together')
    commit_time = None
    if args.commit_time is not None:
        if not re.fullmatch(r'0|[1-9][0-9]{0,9}', args.commit_time):
            parser.error('commit-time must be seconds since the epoch')
        commit_time = int(args.commit_time)
    try:
        with open(args.input, 'rb') as handle:
            data = handle.read(args.max_bytes + 1)
        if len(data) > args.max_bytes:
            raise Refused('the SBOM is over %d bytes' % args.max_bytes)
        output, summary = process(data, args.subject_name, args.subject_version, commit_time)
        if len(output) > args.max_bytes:
            raise Refused('the corrected SBOM is over %d bytes' % args.max_bytes)
    except Refused as error:
        print('sbom: %s' % error, file=sys.stderr)
        return 1
    with open(args.output, 'wb') as handle:
        handle.write(output)
    if args.summary:
        with open(args.summary, 'w', encoding='ascii') as handle:
            handle.write('%(components)d %(maven)d %(corrected)d %(inferred)d %(created)s\n' % summary)
    print('Maven coordinates: %(corrected)d from Quarkus fast-jar names, %(inferred)d left as syft inferred them'
          % summary, file=sys.stderr)
    return 0


if __name__ == '__main__':
    sys.exit(main())
