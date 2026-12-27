#!/usr/bin/env python3
"""Write the release notes and summary deck of a daily pre-release (issue #1821).

Runbook: docs/operations/daily-release.md.

    python3 tools/release/daily_release.py \\
        --version v0.2.0-beta.2 --previous-tag v0.2.0-beta.1 \\
        --candidate FULL_COMMIT_SHA --checks checks.json \\
        --evidence evidence.json [--context context.json] \\
        --output OUTPUT_DIR

It refuses, before writing anything, when:

* the version is not ``vX.Y.Z-beta.N``, is not newer than every release tag,
  or already exists as a tag for another commit; the previous tag is not the
  newest release tag on the candidate's history; the candidate is already
  released under another tag or is not a full commit SHA;
* the validation evidence (spec/daily-release-evidence.schema.json) is not
  strict JSON (at most 1 MiB and 16 levels deep), has a field the schema does
  not declare or misses a required one, names another revision, is dated
  before the candidate commit or in the future, upgrades from a commit that is
  not an earlier commit of the candidate, or does not record a pass for both
  the installation and the flow;
* the evidence, the context or any commit subject the outputs show matches
  the refusal list (``sensitive_rules``): credentials, tokens, IP addresses,
  non-public hostnames, URLs, cluster domains, e-mail addresses or absolute
  home paths, after NFKC normalization. The message names the field or the
  commit and the rule, never the value;
* the check-runs listing is for another commit, is incomplete or repeats a run
  id, holds a check that is not completed with success, skipped or neutral,
  holds only skipped checks, or shows no image build and signature concluded
  success by GitHub Actions;
* the candidate is not on the main ref, does not descend from the previous
  tag, or adds no commit.

Otherwise it writes OUTPUT_DIR/release-notes.md, OUTPUT_DIR/summary-deck.html and
OUTPUT_DIR/checks.json (the check-runs listing reduced to the fields it read,
which is the one to publish and to reproduce from).
The output depends only on the inputs and the git objects: no clock, locale or
environment value reaches it (the clock only refuses evidence dated in the
future). OUTPUT_DIR must not exist; it is built in a
temporary sibling and renamed into place, so a refusal or a crash never leaves
a partial output.

Nothing is tagged, published, uploaded or fetched. Standard library only.
Exit status: 0 written, 1 refused, 2 usage error.
"""
import argparse
import datetime
import html
import json
import math
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unicodedata

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
sys.path.insert(0, str(ROOT / 'tools' / 'evaluation'))
import kit  # noqa: E402  (the evaluation kit's JSON Schema subset validator)

REPOSITORY = 'os-santiago/ai-sdlc'
EVIDENCE_SCHEMA = ROOT / 'spec' / 'daily-release-evidence.schema.json'
CONTEXT_SCHEMA = ROOT / 'spec' / 'daily-release-context.schema.json'
NOTES_NAME = 'release-notes.md'
DECK_NAME = 'summary-deck.html'
CHECKS_NAME = 'checks.json'
MAX_INPUT_BYTES = 1 << 20
# Deeper input is refused before any recursive walk (the scan, the validator);
# the deepest valid document nests four levels.
MAX_DEPTH = 16

SHA = re.compile(r'[0-9a-f]{40}')
VERSION = re.compile(r'v(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]{0,3})-beta\.([1-9][0-9]{0,3})')
PREVIOUS = re.compile(r'v(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]{0,3})\.(0|[1-9][0-9]{0,3})'
                      r'(?:-(alpha|beta|rc)\.([1-9][0-9]{0,3}))?')
STAGE_RANK = {'alpha': 0, 'beta': 1, 'rc': 2, None: 3}
OK_CONCLUSIONS = {'success', 'skipped', 'neutral'}
ACTIONS_APP = 'github-actions'
IMAGE_CHECK = re.compile(r'images \(([^()]+)\)')
SIGN_CHECK = re.compile(r'sign \(([^()]+)\)')

# -- refusal list ---------------------------------------------------------------

# Hosts that may be named in public text (commit subjects, context). Anything
# else with a hostname shape is refused.
#
# Exact hosts: public registries, module mirrors and documentation sites. A
# corporate or cloud domain is listed host by host, never as a wildcard: its
# other subdomains name someone's infrastructure (a bastion, a lab node, a
# project's private registry).
PUBLIC_EXACT_HOSTS = frozenset((
    'ghcr.io', 'quay.io', 'cdn.quay.io', 'registry.redhat.io', 'registry.access.redhat.com', 'access.redhat.com',
    'catalog.redhat.com', 'console.redhat.com', 'developers.redhat.com', 'docs.redhat.com', 'www.redhat.com',
    'redhat.com', 'redhat.io', 'mirror.openshift.com', 'docker.io', 'registry-1.docker.io', 'hub.docker.com',
    'docs.docker.com', 'docker.com', 'www.docker.com', 'gcr.io', 'mirror.gcr.io', 'mcr.microsoft.com', 'public.ecr.aws',
    'gopkg.in', 'cel.dev', 'npmjs.com', 'www.npmjs.com', 'registry.npmjs.org', 'npmjs.org', 'pypi.org',
    'files.pythonhosted.org', 'repo1.maven.org', 'repo.maven.apache.org', 'maven.org', 'central.sonatype.com',
    'apache.org', 'www.apache.org', 'cncf.io', 'www.cncf.io', 'opencontainers.org', 'json-schema.org',
    'prometheus.io', 'helm.sh', 'get.helm.sh', 'patternfly.org', 'www.patternfly.org', 'nodejs.org', 'python.org',
    'www.python.org', 'docs.python.org', 'gnu.org', 'www.gnu.org', 'mozilla.org', 'developer.mozilla.org', 'w3.org',
    'www.w3.org', 'ietf.org', 'datatracker.ietf.org', 'www.rfc-editor.org', 'slsa.dev', 'spdx.org', 'spdx.dev',
    'cyclonedx.org', 'osv.dev', 'api.osv.dev', 'nvd.nist.gov', 'semver.org', 'conventionalcommits.org',
    'www.conventionalcommits.org', 'keepachangelog.com', 'claude.com', 'docs.anthropic.com', 'kind.sigs.k8s.io',
))
# Wildcard domains: every subdomain is a public endpoint or a public
# identifier by design, so naming one discloses nothing.
PUBLIC_DOMAINS = (
    'github.com',             # GitHub-operated public endpoints (api., gist., docs., codeload.)
    'githubusercontent.com',  # GitHub's public content hosts (raw., objects., avatars.)
    'go.dev',                 # the Go project's public sites (pkg., proxy., vuln.)
    'golang.org',             # the Go module proxy and checksum database (proxy., sum.) and go/x modules
    'k8s.io',                 # Kubernetes vanity module paths, registries and API groups (sigs., registry., apps.)
    'kubernetes.io',          # Kubernetes API groups and well-known label prefixes (app., networking.)
    'openshift.io',           # OpenShift API groups (route., config., operator.): identifiers, not hosts
    'tekton.dev',             # Tekton API groups (triggers., results.) and project sites
    'knative.dev',            # Knative API groups (serving., eventing.)
    'cert-manager.io',        # cert-manager API groups (acme., certificates.)
    'kubevirt.io',            # KubeVirt API groups (cdi., instancetype.)
    'istio.io',               # Istio API groups (networking., security.)
    'coreos.com',             # API groups such as monitoring.coreos.com and operators.coreos.com
    'sigstore.dev',           # the public-good Sigstore instance (fulcio., rekor., tuf-repo-cdn.)
)
# Final labels that are file extensions, not top-level domains, even when a
# country code shares the spelling (release.py, get.sh, README.md).
FILE_EXTENSIONS = frozenset(
    'md sh py go js ts tsx jsx rs rb pl pm kt cs ps1 json yaml yml toml txt mod sum lock cfg ini xml sql html htm '
    'css scss svg png jpg jpeg gif pdf pptx docx gz xz tgz zip tar log conf j2 tpl tmpl out env csv tsv c h cc cpp '
    'hpp java class jar war so a o bin exe sig pem crt key pub asc diff patch proto bzl bazel star mk spec rpm deb '
    'wasm map lua vim el ipynb dockerfile containerfile service timer socket target repo list'.split())
# Generic and infrastructure top-level labels; every two-letter label is a
# country code (assigned or reserved) and counts too.
GENERIC_TLDS = frozenset(
    'com net org edu gov mil int info biz name pro aero coop museum mobi asia tel travel jobs cat xxx arpa dev app '
    'cloud tech site online store xyz top club shop blog page live email host network systems services solutions '
    'company digital social space website fun icu vip link click world today news media agency studio design global '
    'life art zone tools codes software computer engineering lab academy center group team works gmbh ltd inc llc '
    'corp internal local localdomain lan intranet home priv private test example invalid localhost svc cluster nip '
    'sslip onion'.split())
_LABEL = r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?'
HOSTNAME = re.compile(r'(?<![a-z0-9.-])((?:' + _LABEL + r'\.)+([a-z][a-z0-9-]{1,62}))(?![a-z0-9-])', re.I)
# A hostname-shaped token with a non-ASCII letter (a homoglyph such as the
# Cyrillic "о" in "evil.cоm", which NFKC keeps): refused, since no public host
# this tool allows has one.
NON_ASCII_HOST = re.compile(r'(?<![\w.-])[\w-]+(?:\.[\w-]+)*\.[^\W\d_]{2,}(?![\w-])')
URL = re.compile(r'(?<![a-z0-9+.-])[a-z][a-z0-9+.-]*://([^/\s?#"\'<>]*)', re.I)
DOTTED_QUAD = re.compile(r'(?<![0-9.])([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})\.([0-9]{1,3})(?![0-9])')
# In a commit subject a dotted quad is a version, not an address, when a "v"
# prefixes it or it directly follows a version word ("Bump golang to
# 1.25.5.1", "helm 3.19.0.1"); a version word elsewhere in the subject exempts
# nothing ("update allowlist for 52.14.3.9"). Private, loopback, link-local,
# shared and documentation ranges are refused regardless, and evidence,
# context and check names (versions=False) refuse every address-shaped quad.
VERSION_BEFORE = re.compile(r'\b(?:versions?|releases?|bump(?:s|ed)?|upgrade[sd]?|update[sd]?|toolchain|golang|'
                            r'python|helm|kubernetes|openshift|ocp|pin(?:s|ned)?)\s+(?:(?:to|from)\s+)?\Z', re.I)
# The second quad of a range whose first quad is a version ("from 3.19.0.1 to
# 3.19.0.2").
VERSION_RANGE_TO = re.compile(r'\s+to\s+v?')
# The longest prefix VERSION_BEFORE can need, so the check reads a bounded
# window and stays linear.
VERSION_WINDOW = 32
# (rule name, pattern) for the rules that need no further judgment. Matched
# case-insensitively on the NFKC-normalized text.
SENSITIVE = (
    ('private-key', re.compile(r'-----BEGIN [A-Z0-9 ]*(?:PRIVATE KEY|CERTIFICATE)', re.I)),
    ('kubeconfig-data', re.compile(r'(?:client-key|client-certificate|certificate-authority)-data', re.I)),
    ('token-prefix', re.compile(r'(?:\bgh[pousr]_[A-Za-z0-9]{16,}|\bgithub_pat_\w{16,}|\bglpat-[\w-]{16,}'
                                r'|\bsk-[A-Za-z0-9_-]{16,}|\bxox[abprs]-[\w-]{10,}|\bAKIA[0-9A-Z]{16}'
                                r'|\bsha256~[\w-]{16,}|\bhf_[A-Za-z0-9]{16,})')),
    ('jwt', re.compile(r'\beyJ[\w-]{6,}\.[\w-]{6,}\.', re.I)),
    # A keyword assigned a value that looks like one: at least six characters,
    # with a digit or symbol ("password=hunter2"), so prose ("No secret: is
    # stored") passes.
    ('credential-assignment', re.compile(r'\b(?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key'
                                         r'|client[_-]?secret)\b\s*[:=]\s*["\']?'
                                         r'(?=[^\s"\',;]{6,})[^\s"\',;]*[0-9_+/=.-]'
                                         # A password needs no digit: any value of six or more letters
                                         # ("password=hunterxyz", "password: correcthorse").
                                         r'|\b(?:password|passwd|pwd)\s*[:=]\s*["\']?[A-Za-z]{6,}', re.I)),
    # A scheme followed by a credential-shaped token: twelve or more token
    # characters that are not all lower-case letters ("Basic authentication"
    # and "Bearer tokens" pass).
    ('auth-header', re.compile(r'\b(?i:bearer|basic)\s+(?![a-z]+\b)[A-Za-z0-9._~+/=-]{12,}')),
    ('email', re.compile(r'(?<![A-Za-z0-9._%+-])[A-Za-z0-9._%+-]+@' + _LABEL + r'(?:\.' + _LABEL + r')+', re.I)),
    ('ipv6', re.compile(r'(?<![0-9a-z:])(?:[0-9a-f]{0,4}:){1,7}:(?:[0-9a-f]{0,4}:?){0,7}(?![0-9a-z])'
                        r'|(?<![0-9a-z:])(?:[0-9a-f]{1,4}:){2,7}[0-9a-f]{1,4}(?![0-9a-z:])', re.I)),
    ('localhost', re.compile(r'\blocalhost\b', re.I)),
    # OpenShift route prefixes followed by at least two more labels, except a
    # Kubernetes API version (apps.v1.Deployment).
    ('cluster-domain', re.compile(r'\b(?:apps|api|api-int|oauth-openshift|console-openshift-console)\.'
                                  r'(?!v[0-9]+(?:alpha[0-9]*|beta[0-9]*)?\.)' + _LABEL + r'\.' + _LABEL, re.I)),
    # Absolute paths under the usual system roots (repository paths are
    # relative, so these only name someone's machine).
    ('local-path', re.compile(r'(?<![A-Za-z0-9_.~:/-])/(?:srv|opt|var|etc|tmp|mnt|data|usr|run|media|private|proc'
                              r'|sys|dev|workspace|builds?)(?:/|\b)')),
    ('home-path', re.compile(r'(?:/home/|/Users/|~/|\\Users\\)|(?<![\w.-])/root(?![\w.-])', re.I)),
)
# Opaque secrets: a long run mixing upper case, lower case and digits (base64,
# API keys), or a long alphanumeric run with digits that is not a plain commit
# or SHA-256 digest. Paths and kebab-case words have separators or one case.
OPAQUE_MIXED = re.compile(r'[A-Za-z0-9+/=_]{24,}')
OPAQUE_ALNUM = re.compile(r'[A-Za-z0-9]{32,}')
PLAIN_DIGEST = re.compile(r'[0-9a-f]{40}|[0-9a-f]{64}')
# Dot look-alikes NFKC leaves alone (ideographic and halfwidth full stops, one
# dot leader, small full stop).
DOT_LIKE = str.maketrans({'。': '.', '｡': '.', '․': '.', '﹒': '.'})
# Every pattern starts only at the beginning of a run (a lookbehind), so a scan
# is linear in the text; longer strings are refused unscanned all the same.
MAX_SCANNED_CHARS = 4096


def normalize(text):
    """NFKC (fullwidth letters, digits and dots become ASCII), dot look-alikes
    as '.', and every Unicode decimal digit as its ASCII digit, so look-alikes
    cannot slip an address or a host past the ASCII rules."""
    text = unicodedata.normalize('NFKC', text).translate(DOT_LIKE)
    return ''.join(str(unicodedata.decimal(char)) if not char.isascii() and unicodedata.decimal(char, None) is not None
                   else char for char in text)


def public_host(host):
    host = host.lower().rstrip('.')
    return host in PUBLIC_EXACT_HOSTS or any(host == domain or host.endswith('.' + domain)
                                             for domain in PUBLIC_DOMAINS)


def _ipv6_like(text):
    """An IPv6 rule match that is really an address: it holds '::' or at least
    one hexadecimal letter, or has eight groups (a clock time such as 12:30:45
    has neither)."""
    return '::' in text or re.search('[a-f]', text, re.I) is not None or text.count(':') >= 7


def _restricted(octets):
    """Private, loopback, link-local, shared, documentation, unspecified and
    multicast ranges: the addresses that name someone's infrastructure."""
    a, b, c = octets[0], octets[1], octets[2]
    return (a in (0, 10, 127) or a >= 224 or (a == 100 and 64 <= b <= 127) or (a == 169 and b == 254)
            or (a == 172 and 16 <= b <= 31) or (a == 192 and b == 168) or (a, b, c) in ((192, 0, 2), (198, 51, 100),
                                                                                       (203, 0, 113), (192, 0, 0))
            or (a == 198 and b in (18, 19)))


def _octal(parts):
    """The octets as inet_aton reads leading-zero parts (octal), or None."""
    try:
        return [int(part, 8) if len(part) > 1 and part.startswith('0') else int(part) for part in parts]
    except ValueError:
        return None


def _ipv4(text, versions=False):
    version_end = None  # where the last version quad ended ("from 3.19.0.1 to 3.19.0.2")
    for match in DOTTED_QUAD.finditer(text):
        parts = match.groups()
        octets = [int(part) for part in parts]
        if max(octets) > 255:
            continue
        if any(len(part) > 1 and part.startswith('0') for part in parts):
            # Not a canonical address, but a resolver may still read it, as
            # decimal or as octal: refuse it when either names a restricted
            # range ("10.0.0.01", "010.0.0.1").
            octal = _octal(parts)
            if _restricted(octets) or octal is not None and max(octal) <= 255 and _restricted(octal):
                return True
            continue
        start = match.start()
        version = versions and (text[start - 1:start] in ('v', 'V') or VERSION_BEFORE.search(
            text, max(0, start - VERSION_WINDOW), start) is not None or version_end is not None
            and VERSION_RANGE_TO.fullmatch(text, version_end, start) is not None)
        if _restricted(octets) or not version:
            return True
        version_end = match.end()
    return False


def _hostname(text):
    if any(not match.group(0).isascii() and match.group(0).rsplit('.', 1)[1].lower() not in FILE_EXTENSIONS
           for match in NON_ASCII_HOST.finditer(text)):
        return True
    for match in HOSTNAME.finditer(text):
        host, last = match.group(1), match.group(2).lower()
        if last in FILE_EXTENSIONS or public_host(host):
            continue
        if len(last) == 2 and last.isalpha() or last in GENERIC_TLDS:
            return True
    return False


def _url(text):
    """A URL whose host is not a public one (a URL with no host, such as
    file:///, is refused too)."""
    for match in URL.finditer(text):
        authority = match.group(1).rsplit('@', 1)[-1]
        host = authority.rsplit(':', 1)[0] if authority.count(':') == 1 else authority
        if '@' in match.group(1) or not public_host(host):
            return True
    return False


def sensitive_rules(text, versions=False):
    """The names of the refusal-list rules that text matches, sorted. With
    versions, a dotted quad in a version position is not an address (commit
    subjects); without, every address-shaped quad is refused."""
    if len(text) > MAX_SCANNED_CHARS:
        return ['oversize-string']
    text = normalize(text)
    found = set()
    for name, pattern in SENSITIVE:
        for match in pattern.finditer(text):
            if name == 'ipv6' and not _ipv6_like(match.group(0)):
                continue
            found.add(name)
            break
    if _ipv4(text, versions):
        found.add('ipv4')
    for name, check in (('hostname', _hostname), ('url', _url)):
        if check(text):
            found.add(name)
    for match in OPAQUE_MIXED.finditer(text):
        word = match.group(0)
        if re.search('[A-Z]', word) and re.search('[a-z]', word) and re.search('[0-9]', word):
            found.add('opaque-string')
    for match in OPAQUE_ALNUM.finditer(text):
        word = match.group(0)
        if not PLAIN_DIGEST.fullmatch(word) and re.search('[A-Za-z]', word) and re.search('[0-9]', word):
            found.add('opaque-string')
    return sorted(found)


def scan(value, where='$'):
    """(path, rule) for every key and string value that matches the refusal list."""
    findings = []
    if isinstance(value, dict):
        for key, item in value.items():
            rules = sensitive_rules(key)
            # A key is named only when it is plainly not sensitive.
            path = '%s.%s' % (where, key if not rules and re.fullmatch(r'[a-z_]{1,40}', key) else '<key>')
            findings.extend((path + ' (key)', rule) for rule in rules)
            findings.extend(scan(item, path))
    elif isinstance(value, list):
        for index, item in enumerate(value):
            findings.extend(scan(item, '%s[%d]' % (where, index)))
    elif isinstance(value, str):
        findings.extend((where, rule) for rule in sensitive_rules(value))
    return findings


# -- errors and strict input ------------------------------------------------------

class Refusal(Exception):
    """A named reason not to cut the release."""

    def __init__(self, code, message):
        super().__init__('%s: %s' % (code, message))
        self.code = code


def _no_duplicates(pairs):
    keys = [key for key, _ in pairs]
    if len(keys) != len(set(keys)):
        raise ValueError('duplicate key')
    return dict(pairs)


def _no_constant(name):
    raise ValueError('non-finite number %s' % name)


def _finite_float(text):
    """A finite number; an integral one (734.0, 7.34e2) is the integer, as
    JSON Schema and the evaluation kit's reader (kit._number) count it."""
    value = float(text)
    if not math.isfinite(value):
        raise ValueError('non-finite number')
    return int(value) if value.is_integer() else value


def read_json(path, what):
    """Strict JSON: at most MAX_INPUT_BYTES, UTF-8, no duplicate keys, no NaN
    or Infinity. Raises Refusal('<what>-unreadable')."""
    code = what + '-unreadable'
    try:
        with open(path, 'rb') as handle:
            data = handle.read(MAX_INPUT_BYTES + 1)
    except OSError as error:
        raise Refusal(code, 'cannot read the %s file (%s)' % (what, error.strerror or 'error')) from None
    if len(data) > MAX_INPUT_BYTES:
        raise Refusal(code, 'the %s file is larger than %d bytes' % (what, MAX_INPUT_BYTES))
    try:
        text = data.decode('utf-8')
        value = _decode_values(text)
    except (UnicodeDecodeError, ValueError, RecursionError) as error:
        raise Refusal(code, 'the %s file is not strict JSON (%s)' % (what, type(error).__name__)) from None
    if _depth(value) > MAX_DEPTH:
        raise Refusal(code, 'the %s file nests deeper than %d levels' % (what, MAX_DEPTH))
    if not _encodable(value):
        raise Refusal(code, 'the %s file holds a string that is not valid Unicode (a lone surrogate escape)' % what)
    return value


def _encodable(value):
    """Every key and string encodes as UTF-8 (json accepts a lone \\ud800
    escape, which would only fail when the output is written)."""
    stack = [value]
    while stack:
        item = stack.pop()
        texts = []
        if isinstance(item, dict):
            texts, children = list(item), list(item.values())
        elif isinstance(item, list):
            children = item
        else:
            texts, children = ([item] if isinstance(item, str) else []), []
        for text in texts:
            try:
                text.encode('utf-8')
            except UnicodeEncodeError:
                return False
        stack.extend(children)
    return True


def _depth(value):
    """Nesting depth of a decoded JSON value, walked without recursion."""
    deepest, stack = 0, [(value, 1)]
    while stack:
        item, level = stack.pop()
        if isinstance(item, (dict, list)):
            deepest = max(deepest, level)
            if level <= MAX_DEPTH:
                stack.extend((child, level + 1) for child in (item.values() if isinstance(item, dict) else item))
    return deepest


def _decode_values(text):
    """One JSON value, or several concatenated ones (gh api --paginate
    without --slurp) as a _Concatenated list."""
    decoder = json.JSONDecoder(object_pairs_hook=_no_duplicates, parse_constant=_no_constant,
                               parse_float=_finite_float)
    values, index = [], 0
    while True:
        while index < len(text) and text[index] in ' \t\r\n':
            index += 1
        if index == len(text):
            break
        value, index = decoder.raw_decode(text, index)
        values.append(value)
    if not values:
        raise ValueError('empty')
    return values[0] if len(values) == 1 else _Concatenated(values)


class _Concatenated(list):
    """Several JSON values read from one file, in order."""


def _load_schema(path):
    schema = json.loads(path.read_text(encoding='utf-8'))
    kit.check_schema(schema)
    return schema


def _validate(value, schema, code):
    if isinstance(value, _Concatenated):
        raise Refusal(code, 'the file holds more than one JSON value')
    try:
        kit.validate(value, schema)
    except kit.KitError as error:
        raise Refusal(code, str(error)) from None


# -- arguments ----------------------------------------------------------------------

def version_key(text, pattern=PREVIOUS):
    match = pattern.fullmatch(text)
    major, minor, patch = (int(part) for part in match.group(1, 2, 3))
    if pattern is VERSION:
        return (major, minor, patch, STAGE_RANK['beta'], int(match.group(4)))
    stage = match.group(4)
    return (major, minor, patch, STAGE_RANK[stage], int(match.group(5)) if stage else 0)


def check_arguments(version, previous, candidate):
    if not VERSION.fullmatch(version):
        raise Refusal('version-format', 'the version must be vMAJOR.MINOR.PATCH-beta.N (for example v0.2.0-beta.2)')
    if not PREVIOUS.fullmatch(previous):
        raise Refusal('previous-tag-format', 'the previous tag must be vMAJOR.MINOR.PATCH[-alpha|beta|rc.N]')
    if not SHA.fullmatch(candidate):
        raise Refusal('candidate-format', 'the candidate must be a full 40-character lowercase commit SHA')
    if version_key(version, VERSION) <= version_key(previous):
        raise Refusal('version-not-newer', '%s is not newer than %s' % (version, previous))


# -- evidence, checks, context ----------------------------------------------------

def check_evidence(evidence, candidate, schema):
    if not isinstance(evidence, _Concatenated):
        findings = scan(evidence)
        if findings:
            raise Refusal('evidence-sensitive', 'refusal list matched: ' + ', '.join(
                '%s [%s]' % finding for finding in findings))
    _validate(evidence, schema, 'evidence-schema')
    if evidence['revision'] != candidate:
        raise Refusal('evidence-revision-mismatch', 'the evidence is for %s, not the candidate %s'
                      % (evidence['revision'][:12], candidate[:12]))
    if evidence['install']['result'] != 'pass':
        raise Refusal('evidence-install-not-pass', 'the %s did not pass' % evidence['install']['mode'])
    if evidence['install']['mode'] == 'upgrade' and 'from_revision' not in evidence['install']:
        raise Refusal('evidence-upgrade-without-origin', 'an upgrade must name install.from_revision')
    if evidence['flow']['outcome'] != 'pass':
        raise Refusal('evidence-outcome-not-pass', 'the flow outcome is %s, not pass' % evidence['flow']['outcome'])
    if evidence['flow']['stop_reason'] is not None:
        raise Refusal('evidence-stop-reason-on-pass', 'a passing flow cannot carry a stop reason')
    names = [stage['name'] for stage in evidence['stages']]
    if len(names) != len(set(names)):
        raise Refusal('evidence-duplicate-stage', 'stage names must be unique')
    try:
        datetime.date.fromisoformat(evidence['date'])
    except ValueError:
        raise Refusal('evidence-schema', '$.date: not a calendar date') from None


EVIDENCE_SKEW_DAYS = 1


def today():
    """The current UTC date: only used to refuse evidence dated in the
    future, never written to the output."""
    return datetime.datetime.now(datetime.timezone.utc).date()


def check_evidence_date(evidence, commit_date):
    latest = (today() + datetime.timedelta(days=EVIDENCE_SKEW_DAYS)).isoformat()
    if evidence['date'] > latest:
        raise Refusal('evidence-in-future', 'the evidence is dated %s, after %s' % (evidence['date'], latest))
    if evidence['date'] < commit_date:
        raise Refusal('evidence-predates-candidate', 'the evidence is dated %s, before the candidate commit (%s)'
                      % (evidence['date'], commit_date))


def check_runs(listing, candidate):
    """Check the candidate's check runs; return (count, image names).

    listing is one check-runs page ({"total_count": N, "check_runs": [...]}),
    a list of pages (gh api --paginate --slurp) or concatenated pages
    (gh api --paginate)."""
    pages = list(listing) if isinstance(listing, list) else [listing]
    runs, totals = [], set()
    for page in pages:
        if (not isinstance(page, dict) or not isinstance(page.get('check_runs'), list)
                or not isinstance(page.get('total_count'), int) or isinstance(page.get('total_count'), bool)):
            raise Refusal('checks-unreadable', 'expected check-runs pages with total_count and check_runs')
        totals.add(page['total_count'])
        runs.extend(page['check_runs'])
    if len(totals) != 1 or totals.pop() != len(runs):
        raise Refusal('checks-incomplete', 'the listing holds %d check runs but GitHub reported a different total;'
                      ' fetch every page (gh api --paginate --slurp)' % len(runs))
    if not runs:
        raise Refusal('checks-empty', 'the candidate has no check runs')
    # Every name goes through the refusal list before anything else reads it
    # (check names are published in checks.json); a refusal names a check run
    # by its position or id, never by its name.
    leaks = []
    for position, run in enumerate(runs):
        if not isinstance(run, dict) or not isinstance(run.get('name'), str):
            raise Refusal('checks-unreadable', 'check run at position %d has no name' % position)
        rules = sensitive_rules(run['name'])
        if rules:
            leaks.append('position %d [%s]' % (position, ', '.join(rules)))
    if leaks:
        raise Refusal('checks-sensitive', 'check run names match the refusal list: ' + ', '.join(leaks))
    red, ids, built, signed = [], set(), set(), {}
    for position, run in enumerate(runs):
        run_id = run.get('id')
        if not isinstance(run_id, int) or isinstance(run_id, bool) or run_id in ids:
            raise Refusal('checks-unreadable', 'check run ids must be unique integers (position %d)' % position)
        ids.add(run_id)
        if run.get('head_sha') != candidate:
            raise Refusal('checks-wrong-revision', 'check run %d is not for the candidate' % run_id)
        if not isinstance(run.get('status'), str) or not isinstance(run.get('conclusion'), (str, type(None))):
            raise Refusal('checks-unreadable', 'check run %d has a malformed status or conclusion' % run_id)
        if run.get('status') != 'completed' or run.get('conclusion') not in OK_CONCLUSIONS:
            red.append(run_id)
            continue
        image, sign = IMAGE_CHECK.fullmatch(run['name']), SIGN_CHECK.fullmatch(run['name'])
        if image or sign:
            # The image build and its signature are what the release rests
            # on: a skipped or neutral one built nothing, and only the
            # repository's own GitHub Actions workflows may report them.
            app = run.get('app')
            if run.get('conclusion') != 'success' or not isinstance(app, dict) or app.get('slug') != ACTIONS_APP:
                red.append(run_id)
                continue
            if image:
                built.add((image.group(1), run_id))
            else:
                signed[sign.group(1)] = run_id
    if red:
        raise Refusal('checks-red', 'not green: check runs ' + ', '.join(str(run_id) for run_id in sorted(red)))
    if all(run.get('conclusion') == 'skipped' for run in runs):
        raise Refusal('checks-empty', 'every check run was skipped')
    images = sorted({image for image, _ in built})
    if not images:
        raise Refusal('checks-no-images', 'no successful "images (...)" check run: the container images were not built')
    unsigned = sorted(run_id for image, run_id in built if image not in signed)
    if unsigned:
        raise Refusal('checks-unsigned-image', 'built but not signed: image check runs '
                      + ', '.join(str(run_id) for run_id in unsigned))
    return len(runs), images


def reduced_checks(listing):
    """The check-runs listing as published with the release: only the fields
    this tool reads (no summaries, URLs, node ids or app details), runs
    ordered by id, one page. Reproduction reads it like the original. Call it
    after check_runs, which refuses a name that matches the refusal list."""
    pages = list(listing) if isinstance(listing, list) else [listing]
    runs = sorted((run for page in pages for run in page['check_runs']), key=lambda run: run['id'])
    reduced = [{'id': run['id'], 'name': run['name'], 'head_sha': run['head_sha'], 'status': run['status'],
                'conclusion': run['conclusion'],
                'app': {'slug': run['app']['slug']} if isinstance(run.get('app'), dict)
                and isinstance(run['app'].get('slug'), str) else None}
               for run in runs]
    return json.dumps({'total_count': len(reduced), 'check_runs': reduced}, indent=2, sort_keys=True,
                      ensure_ascii=True) + '\n'


def check_context(context, schema):
    if not isinstance(context, _Concatenated):
        findings = scan(context)
        if findings:
            raise Refusal('context-sensitive', 'refusal list matched: ' + ', '.join(
                '%s [%s]' % finding for finding in findings))
    _validate(context, schema, 'context-schema')


# -- git ----------------------------------------------------------------------------

# Inherited variables that would make git read another repository than --repo.
GIT_LOCATION_VARIABLES = frozenset((
    'GIT_DIR', 'GIT_WORK_TREE', 'GIT_INDEX_FILE', 'GIT_OBJECT_DIRECTORY', 'GIT_ALTERNATE_OBJECT_DIRECTORIES',
    'GIT_COMMON_DIR', 'GIT_NAMESPACE', 'GIT_CEILING_DIRECTORIES', 'GIT_DISCOVERY_ACROSS_FILESYSTEM',
    'GIT_REPLACE_REF_BASE', 'GIT_NO_REPLACE_OBJECTS', 'GIT_GRAFT_FILE', 'GIT_SHALLOW_FILE'))


def git(repo, *args, check=True):
    environment = {key: value for key, value in os.environ.items() if key not in GIT_LOCATION_VARIABLES}
    environment.update(LC_ALL='C', GIT_TERMINAL_PROMPT='0', GIT_PAGER='cat', TZ='UTC')
    result = subprocess.run(['git', '-C', str(repo), '-c', 'log.showSignature=false', '-c', 'core.quotepath=off',
                             '-c', 'i18n.logOutputEncoding=UTF-8', '-c', 'log.mailmap=false', *args],
                            capture_output=True, stdin=subprocess.DEVNULL, env=environment, check=False)
    if check and result.returncode != 0:
        raise Refusal('git-failed', 'git %s exited %d' % (args[0], result.returncode))
    return result


def _commit(repo, ref):
    result = git(repo, 'rev-parse', '--verify', '--quiet', '--end-of-options', ref + '^{commit}', check=False)
    value = result.stdout.decode('ascii', 'replace').strip()
    return value if result.returncode == 0 and SHA.fullmatch(value) else None


def check_history(repo, version, previous, candidate, main_ref):
    """Return (previous tag commit, candidate committer UTC date)."""
    shallow = git(repo, 'rev-parse', '--is-shallow-repository', check=False).stdout.decode('ascii', 'replace').strip()
    if shallow != 'false':
        raise Refusal('git-shallow', 'the repository is a shallow clone, so ancestry cannot be checked '
                      '(git fetch --unshallow origin)')
    if _commit(repo, candidate) != candidate:
        raise Refusal('git-unknown-commit', 'the candidate is not a commit in this repository (fetch main)')
    previous_commit = _commit(repo, 'refs/tags/' + previous)
    if previous_commit is None:
        raise Refusal('git-unknown-tag', 'tag %s is not in this repository (git fetch --tags)' % previous)
    # An existing tag is accepted only when it names the candidate, so a
    # published release can be reproduced but a version is never reused.
    existing = git(repo, 'rev-parse', '--verify', '--quiet', 'refs/tags/' + version, check=False)
    if existing.returncode == 0 and _commit(repo, 'refs/tags/' + version) != candidate:
        raise Refusal('tag-exists', 'tag %s already exists for another commit' % version)
    main_commit = _commit(repo, main_ref)
    if main_commit is None:
        raise Refusal('git-unknown-commit', 'the main ref %s does not resolve (git fetch origin main)' % main_ref)
    if git(repo, 'merge-base', '--is-ancestor', candidate, main_commit, check=False).returncode != 0:
        raise Refusal('git-not-on-main', 'the candidate is not on %s' % main_ref)
    if previous_commit == candidate:
        raise Refusal('git-nothing-to-release', 'the candidate is the commit of %s' % previous)
    if git(repo, 'merge-base', '--is-ancestor', previous_commit, candidate, check=False).returncode != 0:
        raise Refusal('git-not-descendant', 'the candidate does not descend from %s' % previous)
    check_tags(repo, version, previous, candidate)
    stamp = git(repo, 'show', '-s', '--format=%ct', candidate).stdout.decode('ascii').strip()
    commit_date = datetime.datetime.fromtimestamp(int(stamp), datetime.timezone.utc).date().isoformat()
    return previous_commit, commit_date


def release_tags(repo):
    """{tag: commit} for every tag of the release form (vX.Y.Z[-stage.N])."""
    output = git(repo, 'for-each-ref', '--format=%(refname:strip=2)%00%(objectname)%00%(*objectname)',
                 'refs/tags/v*').stdout.decode('utf-8', 'replace')
    tags = {}
    for line in output.splitlines():
        name, target, peeled = (line.split('\x00') + ['', ''])[:3]
        if PREVIOUS.fullmatch(name):
            tags[name] = peeled or target
    return tags


def check_tags(repo, version, previous, candidate):
    """The new version is newer than every release tag; the candidate is not
    released under another tag; the previous tag is the newest release tag on
    the candidate's history (so no release is skipped in the notes)."""
    every = release_tags(repo)
    # Reproducing a published release: its own tag names the candidate, and
    # later releases may exist, so only the tags on its history count.
    reproducing = every.get(version) == candidate
    tags = {name: commit for name, commit in every.items() if name != version}
    already = sorted(name for name, commit in tags.items() if commit == candidate)
    if already:
        raise Refusal('git-already-released', 'the candidate is already released as %s' % ', '.join(already))
    behind = [name for name, commit in tags.items()
              if git(repo, 'merge-base', '--is-ancestor', commit, candidate, check=False).returncode == 0]
    if reproducing:
        # A later version tagged on an earlier commit was published after
        # this release; it does not count against reproducing it.
        behind = [name for name in behind if version_key(name) < version_key(version, VERSION)]
    newest = max(behind if reproducing else tags, key=version_key)
    if version_key(version, VERSION) <= version_key(newest):
        raise Refusal('version-not-newer', '%s is not newer than the existing tag %s' % (version, newest))
    latest = max(behind, key=version_key)
    if latest != previous:
        raise Refusal('previous-not-latest', 'the newest release tag before the candidate is %s, not %s'
                      % (latest, previous))


def check_upgrade_origin(repo, evidence, candidate):
    """An upgrade starts from a known commit on the candidate's history."""
    install = evidence['install']
    if install['mode'] != 'upgrade':
        return
    origin = install['from_revision']
    if origin == candidate:
        raise Refusal('evidence-upgrade-origin', 'an upgrade cannot start from the candidate itself')
    if _commit(repo, origin) != origin:
        raise Refusal('evidence-upgrade-origin', 'install.from_revision is not a commit in this repository')
    if git(repo, 'merge-base', '--is-ancestor', origin, candidate, check=False).returncode != 0:
        raise Refusal('evidence-upgrade-origin', 'install.from_revision is not an ancestor of the candidate')


PR_SUFFIX = re.compile(r'\s*\(#([1-9][0-9]{0,6})\)\s*$')
MERGE_SUBJECT = re.compile(r'Merge pull request #([1-9][0-9]{0,6}) from \S+$')
CONVENTIONAL = re.compile(r'(feat|fix|perf|refactor|docs|test|tests|build|ci|chore|revert|security|style)'
                          r'(?:\([^)]{0,60}\))?!?:\s')
CONTROL = re.compile(r'[\x00-\x1f\x7f\u2028\u2029\u202a-\u202e\u2066-\u2069]')
GROUPS = (
    ('features', 'Features'),
    ('fixes', 'Fixes'),
    ('security', 'Security'),
    ('docs', 'Documentation'),
    ('ci', 'CI and build'),
    ('maintenance', 'Maintenance'),
    ('other', 'Other changes'),
)
TYPE_GROUP = {'feat': 'features', 'fix': 'fixes', 'perf': 'fixes', 'security': 'security', 'docs': 'docs',
              'build': 'ci', 'ci': 'ci', 'refactor': 'maintenance', 'test': 'maintenance',
              'tests': 'maintenance', 'chore': 'maintenance', 'revert': 'maintenance', 'style': 'maintenance'}


def classify(title):
    match = CONVENTIONAL.match(title)
    if match:
        return TYPE_GROUP[match.group(1)]
    if re.match(r'(?:fix|fixes|fixed)\b', title, re.I):
        return 'fixes'
    return 'other'


def changes(repo, previous_commit, candidate, overrides=None):
    """First-parent commits in previous..candidate, newest first, as dicts with
    sha, number (PR number or None), title and group.

    Every rendered title goes through the refusal list: a commit subject (or
    merge body line) naming a host, address, path or credential refuses the
    release, naming the commit and the rule, never the text. overrides maps a
    full commit SHA to a replacement title from the context file, for a
    subject that cannot be published as it stands."""
    output = git(repo, 'log', '--first-parent', '--no-color', '--format=%H%x00%s%x00%b%x00',
                 '%s..%s' % (previous_commit, candidate)).stdout.decode('utf-8', 'replace')
    fields = output.split('\x00')
    overrides = overrides or {}
    items, leaks, unneeded = [], [], []
    for index in range(0, len(fields) - 2, 3):
        sha, subject, body = fields[index].strip(), fields[index + 1], fields[index + 2]
        if not SHA.fullmatch(sha):
            raise Refusal('git-failed', 'unexpected git log output')
        number, title = None, subject
        merge = MERGE_SUBJECT.match(subject)
        if merge:
            number = int(merge.group(1))
            title = next((line for line in body.splitlines() if line.strip()), subject)
        else:
            suffix = PR_SUFFIX.search(subject)
            if suffix:
                number, title = int(suffix.group(1)), subject[:suffix.start()]
        original = CONTROL.sub(' ', title).strip()[:300] or '(no subject)'
        redacted = sha in overrides
        if redacted and not sensitive_rules(original, versions=True):
            unneeded.append(sha[:12])
        title = (CONTROL.sub(' ', overrides[sha]).strip()[:300] or '(no subject)') if redacted else original
        rules = sensitive_rules(title, versions=True)
        if rules:
            leaks.append('%s [%s]' % (sha[:12], ', '.join(rules)))
        items.append({'sha': sha, 'number': number, 'title': title, 'group': classify(title), 'redacted': redacted})
    # A replacement title is for a listed subject that cannot be published:
    # the key must be a full SHA of a commit in this release, and its subject
    # must match the refusal list. Neither refusal echoes the key or a title.
    in_range = {item['sha'] for item in items}
    # in_range holds only full SHAs (checked above), so a short, upper-case or
    # padded key is unknown too.
    unknown = sum(1 for key in overrides if key not in in_range)
    if unknown:
        raise Refusal('override-unknown-commit',
                      '%d title_overrides key(s) are not the full SHA of a commit in this release' % unknown)
    if unneeded:
        raise Refusal('override-unneeded', 'title_overrides replaces a subject that already passes the refusal '
                      'list (remove the entry): ' + ', '.join(unneeded))
    if leaks:
        raise Refusal('history-sensitive', 'commit subjects match the refusal list (give each a title_overrides '
                      'entry in the context file): ' + ', '.join(leaks))
    if not items:
        raise Refusal('git-nothing-to-release', 'no commit between the previous tag and the candidate')
    return items


def grouped(items):
    return [(label, [item for item in items if item['group'] == key]) for key, label in GROUPS
            if any(item['group'] == key for item in items)]


# -- rendering ----------------------------------------------------------------------

_MD_SPECIAL = re.compile(r'([\\`*_{}\[\]<>&|~!])')
_MENTION = re.compile(r'@[\w./-]+')


def md(text):
    """Plain text for Markdown: control characters removed, Markdown and HTML
    punctuation backslash-escaped, @names in code spans so they mention no
    one."""
    text = CONTROL.sub(' ', text)
    parts, last = [], 0
    for match in _MENTION.finditer(text):
        parts.append(_MD_SPECIAL.sub(r'\\\1', text[last:match.start()]))
        parts.append('`%s`' % match.group(0))
        last = match.end()
    parts.append(_MD_SPECIAL.sub(r'\\\1', text[last:]))
    return ''.join(parts)


def h(text):
    return html.escape(CONTROL.sub(' ', str(text)), quote=True)


CLUSTER_NAMES = {'sno': 'single-node OpenShift', 'openshift': 'OpenShift', 'kind': 'kind'}
DEFAULT_LIMITATIONS = (
    'This is a daily pre-release for evaluation on disposable clusters. It is not a production-supported '
    'release, and there is no upgrade promise between pre-releases.',
)
DEFAULT_UPGRADE = (
    'From a checkout of this tag, with no flows in progress: ./install.sh openshift up --config FILE.',
)


def summary(release):
    """The facts both outputs show, as plain text (not yet escaped)."""
    evidence = release['evidence']
    install = evidence['install']
    if install['mode'] == 'upgrade':
        origin = install['from_revision']
        source = release['previous'] if origin == release['previous_commit'] else origin[:12]
        install_text = 'upgrade from %s: %s in %s s' % (source, install['result'], format(install['seconds'], ','))
    else:
        install_text = 'fresh install: %s in %s s' % (install['result'], format(install['seconds'], ','))
    flow = evidence['flow']
    model = evidence['model']
    total = sum(stage['seconds'] for stage in evidence['stages'])
    return [
        ('Revision', '%s (the release commit)' % evidence['revision']),
        ('Validated on', evidence['date']),
        ('Cluster', '%s, %s' % (CLUSTER_NAMES[evidence['cluster']['kind']], evidence['cluster']['platform'])),
        ('Install', install_text),
        ('Flow', '%s lane: %s after %d attempt%s' % (flow['lane'], flow['outcome'], flow['attempts'],
                                                    '' if flow['attempts'] == 1 else 's')),
        ('Stop reason', flow['stop_reason'] or 'none'),
        ('Flow time', '%s s over %d stages' % (format(total, ','), len(evidence['stages']))),
        ('Model', '%s calls, %s input tokens, %s output tokens' % (
            format(model['calls'], ','), format(model['input_tokens'], ','), format(model['output_tokens'], ','))),
        ('CI', 'all %d check runs green, %d container images built and signed' % (
            release['check_count'], len(release['images']))),
    ]


def install_lines(version):
    return [
        ('Beta testing guide', 'docs/beta-testing.md in the source at %s' % version),
        ('One-line bootstrap', 'curl -fsSL https://github.com/%s/releases/download/%s/get.sh | bash -s -- quickstart'
         % (REPOSITORY, version)),
        ('Verify the bootstrap', 'cosign verify-blob with get.sh.sigstore.json (docs/quickstart.md#verifying-the-signatures)'),
        ('Give feedback', 'https://github.com/%s/issues/new?template=beta-feedback.yml' % REPOSITORY),
        ('Report a bug', 'https://github.com/%s/issues/new?template=beta-bug.yml' % REPOSITORY),
    ]


REDACTED_MARK = ' (title redacted)'


def pr_ref(item):
    return '#%d' % item['number'] if item['number'] else item['sha'][:12]


def title_line(item, title):
    """A change line: the title, its reference, and a marker when the title
    came from title_overrides, so the notes never silently rewrite history."""
    return '%s (%s)%s' % (title, pr_ref(item), REDACTED_MARK if item.get('redacted') else '')


def render_notes(release):
    version, previous = release['version'], release['previous']
    context = release['context']
    lines = ['# ai-sdlc %s (pre-release)' % version, '',
             'Daily pre-release of ai-sdlc from `main` at `%s`, validated end to end on %s.'
             % (release['candidate'], release['evidence']['date']), '',
             'This is a **pre-release for evaluation on disposable clusters**. It is not a production-supported '
             'release.', '', '## Highlights', '']
    highlights = context.get('highlights') or ['No highlights were recorded for this release; see what changed below.']
    lines += ['- ' + md(entry) for entry in highlights]
    lines += ['', '## Validation', '', '| Item | Result |', '| --- | --- |']
    lines += ['| %s | %s |' % (md(label), md(value)) for label, value in summary(release)]
    lines += ['', '| Stage | Seconds |', '| --- | ---: |']
    lines += ['| %s | %s |' % (md(stage['name']), format(stage['seconds'], ','))
              for stage in release['evidence']['stages']]
    lines += ['', '## What changed since %s' % previous, '',
              '%d changes on `main` (%s..%s).' % (len(release['changes']), previous, release['candidate'][:12])]
    for label, items in grouped(release['changes']):
        lines += ['', '### %s' % label, '']
        lines += ['- ' + title_line(item, md(item['title'])) for item in items]
    lines += ['', '## Known limitations', '']
    lines += ['- ' + md(entry) for entry in list(DEFAULT_LIMITATIONS) + list(context.get('limitations', []))]
    lines += ['', '## Upgrade', '']
    lines += ['- ' + md(entry) for entry in context.get('upgrade') or DEFAULT_UPGRADE]
    lines += ['', '## Install and give feedback', '']
    lines += ['- %s: `%s`' % (label, value) if label in ('One-line bootstrap',) else '- %s: %s' % (label, value)
              for label, value in install_lines(version)]
    return '\n'.join(lines) + '\n'


# The deck is a fixed six slides; each must fit one 16:9 page in a browser and
# in LibreOffice (which ignores fixed heights and columns), so long content is
# cut deterministically and the release notes carry the rest.
DECK_TITLES_PER_GROUP = 1
DECK_ENTRIES = 5
DECK_ENTRY_CHARS = 220
DECK_TITLE_CHARS = 90
DECK_STYLE = """
@page { size: 13.333in 7.5in; margin: 0.5in 0.7in; }
body, h1, h2, h3 { font-family: "Red Hat Text", "Liberation Sans", Arial, sans-serif; color: #151515; }
body { margin: 0; }
.slide { min-height: 6.4in; }
h1 { font-size: 40pt; margin: 1.6in 0 0.2in 0; color: #a30000; }
h2 { font-size: 26pt; margin: 0 0 0.25in 0; color: #a30000; }
h3 { font-size: 14pt; margin: 0.12in 0 0.04in 0; }
p, li, td, th { font-size: 15pt; line-height: 1.3; }
.small li, .small td, .small th, .small { font-size: 12pt; }
.muted { color: #6a6e73; }
table { border-collapse: collapse; }
td, th { text-align: left; padding: 0.03in 0.2in 0.03in 0; vertical-align: top; }
code { font-family: "Liberation Mono", monospace; font-size: 0.9em; }
@media screen { .slide { width: 12in; min-height: 6.5in; padding: 0.5in 0.7in; margin: 0 auto 0.3in auto;
  border: 1px solid #d2d2d2; } }
"""


def _cut(text, limit):
    return text if len(text) <= limit else text[:limit - 1].rstrip() + '…'


def _list(entries, css=''):
    return '<ul%s>%s</ul>' % (' class="%s"' % css if css else '', ''.join('<li>%s</li>' % h(e) for e in entries))


def _entries(entries):
    shown = [_cut(entry, DECK_ENTRY_CHARS) for entry in entries[:DECK_ENTRIES]]
    if len(entries) > DECK_ENTRIES:
        shown.append('and %d more in the release notes' % (len(entries) - DECK_ENTRIES))
    return shown


def deck_changes(changes):
    """(label, count, shown titles, hidden count) per group in the fixed group
    order: at most DECK_TITLES_PER_GROUP titles each, so the slide holds one
    row per group (seven at most)."""
    rows = []
    for label, items in grouped(changes):
        shown = [title_line(item, _cut(item['title'], DECK_TITLE_CHARS))
                 for item in items[:DECK_TITLES_PER_GROUP]]
        rows.append((label, len(items), shown, len(items) - len(shown)))
    return rows


def render_deck(release):
    version, previous = release['version'], release['previous']
    context = release['context']
    slides = []
    slides.append('<h1>ai-sdlc %s</h1><p>Daily pre-release, validated on %s</p>'
                  '<p class="muted">From main at <code>%s</code>. For evaluation on disposable clusters; not a '
                  'production-supported release.</p>' % (h(version), h(release['evidence']['date']),
                                                         h(release['candidate'])))
    highlights = context.get('highlights') or ['No highlights were recorded for this release.']
    slides.append('<h2>Highlights</h2>' + _list(_entries(highlights)))
    rows = ''.join('<tr><th>%s</th><td>%s</td></tr>' % (h(label), h(value)) for label, value in summary(release))
    stages = ', '.join('%s %s s' % (stage['name'], format(stage['seconds'], ','))
                       for stage in release['evidence']['stages'])
    slides.append('<h2>Validation evidence</h2><table class="small">%s</table><p class="muted small">Stages: %s</p>'
                  % (rows, h(_cut(stages, 600))))
    rows = ''
    for label, count, shown, hidden in deck_changes(release['changes']):
        text = '; '.join(shown + (['and %d more' % hidden] if hidden else []))
        rows += '<tr><th>%s (%d)</th><td>%s</td></tr>' % (h(label), count, h(text))
    slides.append('<h2>What changed since %s</h2><p class="small muted">%d changes on main; every one is listed in '
                  'the release notes.</p><table class="small">%s</table>' % (h(previous), len(release['changes']), rows))
    limitations = list(DEFAULT_LIMITATIONS) + list(context.get('limitations', []))
    slides.append('<h2>Known limitations</h2>' + _list(_entries(limitations), 'small')
                  + '<h3>Upgrade</h3>' + _list(_entries(context.get('upgrade') or list(DEFAULT_UPGRADE)), 'small'))
    items = ''.join('<li>%s:<br><code>%s</code></li>' % (h(label), h(value)) for label, value in install_lines(version))
    slides.append('<h2>How to install and give feedback</h2><ul class="small">%s</ul>' % items)
    parts = []
    for index, slide in enumerate(slides):
        if index:  # LibreOffice honors a page break on a heading, not on a div.
            slide = slide.replace('<h2>', '<h2 style="page-break-before: always">', 1)
        parts.append('<div class="slide">%s</div>' % slide)
    body = '\n'.join(parts)
    return ('<!DOCTYPE html>\n<html lang="en">\n<head>\n<meta charset="utf-8">\n'
            '<meta http-equiv="Content-Security-Policy" content="default-src \'none\'; style-src \'unsafe-inline\'">\n'
            '<title>ai-sdlc %s summary</title>\n<style>%s</style>\n</head>\n<body>\n%s\n</body>\n</html>\n'
            % (h(version), DECK_STYLE, body))


# -- output -------------------------------------------------------------------------

def write_output(output, files):
    output = Path(output)
    if output.exists() or output.is_symlink():
        raise Refusal('output-exists', 'the output directory already exists; choose a new one')
    parent = output.parent
    if not parent.is_dir():
        raise Refusal('output-exists', 'the parent of the output directory does not exist')
    staging = Path(tempfile.mkdtemp(prefix='.%s.tmp-' % output.name, dir=str(parent)))
    try:
        for name, text in files.items():
            with open(staging / name, 'w', encoding='utf-8', newline='\n') as handle:
                handle.write(text)
        os.chmod(staging, 0o755)
        os.rename(staging, output)
    except BaseException:
        shutil.rmtree(staging, ignore_errors=True)
        raise


def build(args):
    """Every refusal, then the rendered files. Writes nothing."""
    check_arguments(args.version, args.previous_tag, args.candidate)
    evidence = read_json(args.evidence, 'evidence')
    check_evidence(evidence, args.candidate, _load_schema(EVIDENCE_SCHEMA))
    listing = read_json(args.checks, 'checks')
    check_count, images = check_runs(listing, args.candidate)
    checks_text = reduced_checks(listing)
    context = {}
    if args.context:
        context = read_json(args.context, 'context')
        check_context(context, _load_schema(CONTEXT_SCHEMA))
    previous_commit, commit_date = check_history(args.repo, args.version, args.previous_tag, args.candidate,
                                                 args.main_ref)
    check_evidence_date(evidence, commit_date)
    check_upgrade_origin(args.repo, evidence, args.candidate)
    release = {'version': args.version, 'previous': args.previous_tag, 'previous_commit': previous_commit,
               'candidate': args.candidate, 'evidence': evidence, 'context': context,
               'check_count': check_count, 'images': images,
               'changes': changes(args.repo, previous_commit, args.candidate, context.get('title_overrides'))}
    return {NOTES_NAME: render_notes(release), DECK_NAME: render_deck(release), CHECKS_NAME: checks_text}


def parse_args(argv):
    parser = argparse.ArgumentParser(description='Write the release notes and summary deck of a daily pre-release '
                                                 '(docs/operations/daily-release.md).')
    parser.add_argument('--version', required=True, help='new tag, vX.Y.Z-beta.N')
    parser.add_argument('--previous-tag', required=True, help='the previous release tag')
    parser.add_argument('--candidate', required=True, help='full commit SHA on main to release')
    parser.add_argument('--evidence', required=True, help='validation evidence JSON (spec/daily-release-evidence.schema.json)')
    parser.add_argument('--checks', required=True, help='check runs of the candidate (gh api .../commits/SHA/check-runs)')
    parser.add_argument('--context', help='optional highlights, limitations and upgrade notes JSON')
    parser.add_argument('--main-ref', default='refs/remotes/origin/main', help='the main ref (default origin/main)')
    parser.add_argument('--repo', default=str(ROOT), help='the ai-sdlc git checkout (default: this one)')
    parser.add_argument('--output', required=True, help='new directory for release-notes.md and summary-deck.html')
    return parser.parse_args(argv)


def main(argv=None):
    args = parse_args(argv)
    try:
        files = build(args)
        write_output(args.output, files)
    except Refusal as refusal:
        print('refused: %s' % refusal, file=sys.stderr)
        return 1
    for name in files:
        print(str(Path(args.output) / name))
    return 0


if __name__ == '__main__':
    sys.exit(main())
