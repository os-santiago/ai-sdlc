#!/usr/bin/env python3
"""Inventory-driven remediation trigger: advisory feed x deployment inventory -> vulnerability intake.

Deterministic join of three structured sources; no model is involved:

  1. Advisories: a ROLIE feed of CSAF 2.0 VEX documents (the SIMULATED
     Lightwell service in examples/integrations/lightwell-sim/), fetched and
     parsed with the intake's own code (vuln_fetch.download_report,
     vuln_parsers.parse_csaf_vex), so the trigger and the intake read each
     document identically.
  2. Exposure: Ortelius (deployment and SBOM inventory). Releases are
     enumerated from syncedEndpoints and affectedReleases (once per severity:
     it returns nothing without one), then each is read with release(name,
     version) for the vulnerabilities Ortelius matched on its SBOM (OSV data)
     and the endpoints and environments it is synced to. A release is
     exposed when one of its
     vulnerabilities carries the advisory's CVE/GHSA id, or when its SBOM
     holds the advisory's package at a known_affected version.
  3. Ownership: a reviewed mapping file (ai-sdlc.remediation-trigger-mapping/v1)
     from an Ortelius release name to a GitHub repository, module and project
     manifest. Unknown releases are refused, never guessed from their names;
     a project manifest must name the same repository; an inventory release
     whose recorded git URL names another repository is refused.

The trigger runs the existing intake (tools/vulnerability_intake.py run
--provider lightwell --report <snapshot>: the advisory document exactly as
the trigger read and evaluated it) only for exposed releases
deployed in the configured environments (default production and staging),
only at or above the trigger's severity floor (mapping minSeverity or
--min-severity, default medium), only when the advisory states a fixed version, and skips repositories where
the intake account already filed every finding of the advisory (the intake's
de-duplication markers; the intake checks them again itself).

Modes: plan (decide and print the intake command; nothing runs), dry-run (run
the intake with --dry-run) and create (run the intake with --create). Every
run writes one JSON decision log (ai-sdlc.remediation-decision-log/v1):
advisory -> exposed releases -> endpoints/environments -> decision and reason.

Credentials are files: the Lightwell bearer token (sent only to the feed
host), the Ortelius password (sent only in the login body to the Ortelius
origin) and the GitHub credentials (passed to the intake by path). A GitHub
credential file holds a plain token or the installer-managed credential.json
document (ai-sdlc-github-client, ai-sdlc-publication-client), so the CronJob
can mount those Secrets by reference. None is logged or written to the
decision log.
"""
import argparse
import datetime
import json
import os
from pathlib import Path, PurePosixPath
import re
import subprocess
import sys
import tempfile
import urllib.parse

import ortelius_client
import vuln_exploitation as exploitation
import vuln_fetch as fetch
import vuln_issues as issues
import vuln_parsers as parsers
import vuln_schema as schema
import vuln_triage as triage

TOOLS = Path(__file__).resolve().parent
MAPPING_SCHEMA = 'ai-sdlc.remediation-trigger-mapping/v1'
LOG_SCHEMA = 'ai-sdlc.remediation-decision-log/v1'
PROJECT_SCHEMA = 'ai-sdlc.project/v1'
MODES = ('plan', 'dry-run', 'create')
DEFAULT_ENVIRONMENTS = ('production', 'staging')
# The trigger's own severity floor (mapping minSeverity, --min-severity). Separate from the intake
# policy: the intake still applies its minSeverity and dependencyTrigger.minSeverity (default high).
TRIGGER_SEVERITIES = ('low', 'medium', 'high', 'critical')
DEFAULT_MIN_SEVERITY = 'medium'
RELEASE_NAME = re.compile(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}')
ENVIRONMENT = re.compile(r'[a-z0-9][a-z0-9_.-]{0,31}')
MODULE = re.compile(r'\.|[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}(?:/[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}){0,7}')
ADVISORY_FILTER = re.compile(r'[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}')
# purl-spec (github.com/package-url/purl-spec): pkg:type/namespace/name@version?qualifiers#subpath.
PURL_TYPE = re.compile(r'[A-Za-z.+-][A-Za-z0-9.+-]{0,31}')
PURL_COMPONENT = re.compile(r'(?:[A-Za-z0-9._~:+!$*\'(),;=-]|%[0-9A-Fa-f]{2})+')
PURL_QUALIFIER_KEY = re.compile(r'[a-z.\-_][a-z0-9.\-_]{0,63}')
PURL_NAMESPACE_REQUIRED = frozenset({'maven'})
MAX_PURL = 600
MAX_FEED_ENTRIES = 200
MAX_RELEASES = 500
MAX_FEED_BYTES = 4 * 1024 * 1024
INTAKE_SECONDS = 900
REPOSITORY_PATH = re.compile(r'([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?')
COMMIT = re.compile(r'[0-9a-f]{40}')
DIGEST = re.compile(r'sha256:[0-9a-f]{64}')
SNAPSHOT_NAME = 'advisory.json'
# Exploitation signal snapshots handed to the intake by file, as read once by the trigger (issue #1569).
SIGNAL_NAMES = {'epss': 'epss-snapshot', 'kev': 'kev-snapshot.json'}


class TriggerError(RuntimeError):
    """The trigger cannot decide safely: a source failed or a reviewed input is invalid."""


def clean(text, limit=300):
    """Bounded single-line text for the decision log (provider and server text is untrusted)."""
    return re.sub(r'[^A-Za-z0-9 _.,:;()#@/+=-]', ' ', str(text))[:limit].strip()


# ---------------------------------------------------------------- mapping

def load_mapping(path):
    """The reviewed release -> repository mapping. Relative paths resolve from the mapping's directory."""
    path = Path(path)
    try:
        document = json.loads(path.read_text(encoding='utf-8'))
    except (OSError, ValueError, RecursionError):
        raise TriggerError('The mapping file is not readable JSON') from None
    if not isinstance(document, dict) or document.get('schema') != MAPPING_SCHEMA:
        raise TriggerError(f'The mapping must declare schema {MAPPING_SCHEMA}')
    environments = document.get('environments', list(DEFAULT_ENVIRONMENTS))
    if (not isinstance(environments, list) or not environments
            or not all(isinstance(e, str) and ENVIRONMENT.fullmatch(e) for e in environments)):
        raise TriggerError('mapping environments must be a non-empty list of lower-case names')
    org = document.get('org', '')
    if not isinstance(org, str) or (org and not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]{0,99}', org)):
        raise TriggerError('mapping org is invalid')
    min_severity = document.get('minSeverity', DEFAULT_MIN_SEVERITY)
    if min_severity not in TRIGGER_SEVERITIES:
        raise TriggerError(f'mapping minSeverity must be one of {", ".join(TRIGGER_SEVERITIES)}')
    base = path.resolve().parent
    default_policy = document.get('policy')
    components = document.get('components')
    if not isinstance(components, list) or not components or len(components) > 500:
        raise TriggerError('mapping components must be a non-empty bounded list')
    mapped = {}
    for entry in components:
        if not isinstance(entry, dict):
            raise TriggerError('Each mapping component must be an object')
        release = entry.get('release')
        if not isinstance(release, str) or not RELEASE_NAME.fullmatch(release):
            raise TriggerError('mapping release must be an Ortelius release name <org>/<component>')
        if release in mapped:
            raise TriggerError(f'mapping lists release {release} twice')
        repository = entry.get('repository')
        try:
            fetch.validate_repository(repository)
        except fetch.FetchError:
            raise TriggerError(f'mapping repository for {release} is invalid') from None
        module = entry.get('module', '.')
        if not isinstance(module, str) or not MODULE.fullmatch(module) or '..' in PurePosixPath(module).parts:
            raise TriggerError(f'mapping module for {release} must be "." or a relative path')
        project_path = _mapped_file(base, entry.get('projectManifest'), f'projectManifest for {release}')
        try:
            project = json.loads(project_path.read_text(encoding='utf-8'))
        except (OSError, ValueError, RecursionError):
            raise TriggerError(f'projectManifest for {release} is not readable JSON') from None
        if not isinstance(project, dict) or project.get('version') != PROJECT_SCHEMA:
            raise TriggerError(f'projectManifest for {release} is not an {PROJECT_SCHEMA} contract')
        if project.get('repository') != repository:
            raise TriggerError(f'projectManifest for {release} names repository {clean(project.get("repository"), 100)}, '
                               f'the mapping says {repository}')
        policy = entry.get('policy', default_policy)
        policy_path = _mapped_file(base, policy, f'policy for {release}') if policy is not None else None
        if policy_path is not None:
            try:
                issues.load_policy(json.loads(policy_path.read_text(encoding='utf-8')))
            except (OSError, ValueError, RecursionError, issues.PolicyError):
                raise TriggerError(f'policy for {release} is not a valid intake policy') from None
        mapped[release] = {'release': release, 'repository': repository, 'module': module,
                           'projectManifest': str(project_path), 'policy': str(policy_path) if policy_path else None}
    return {'environments': sorted(set(environments)), 'org': org, 'minSeverity': min_severity, 'components': mapped}


def _mapped_file(base, value, what):
    if not isinstance(value, str) or not value or len(value) > 500:
        raise TriggerError(f'{what} must be a file path')
    candidate = (base / value).resolve()
    if not candidate.is_file():
        raise TriggerError(f'{what} does not exist')
    return candidate


# ---------------------------------------------------------------- advisories

def feed_entries(feed_url, token, opener=None):
    """CSAF document URLs of a ROLIE feed. Every URL must be https:// on the feed's own host, so the
    bearer token is never sent anywhere else."""
    raw = fetch.download_report(feed_url, token, opener, what='Advisory feed', max_bytes=MAX_FEED_BYTES)
    try:
        document = json.loads(raw.decode('utf-8'))
    except (ValueError, RecursionError):
        raise TriggerError('The advisory feed is not JSON') from None
    feed = document.get('feed') if isinstance(document, dict) else None
    entries = feed.get('entry') if isinstance(feed, dict) else None
    if not isinstance(entries, list):
        raise TriggerError('The advisory feed is not a ROLIE feed (feed.entry)')
    if len(entries) > MAX_FEED_ENTRIES:
        raise TriggerError('The advisory feed exceeds the entry bound')
    host = urllib.parse.urlsplit(feed_url).netloc.lower()
    out = []
    for entry in entries:
        if not isinstance(entry, dict):
            raise TriggerError('A feed entry is not an object')
        content = entry.get('content') if isinstance(entry.get('content'), dict) else {}
        url = content.get('src')
        if not isinstance(url, str):
            url = next((link.get('href') for link in entry.get('link') or []
                        if isinstance(link, dict) and link.get('rel') == 'self'), None)
        if not isinstance(url, str) or not fetch.REPORT_URL.fullmatch(url):
            raise TriggerError('A feed entry has no https:// CSAF document URL')
        if urllib.parse.urlsplit(url).netloc.lower() != host:
            raise TriggerError(f'A feed entry points to another host ({clean(urllib.parse.urlsplit(url).hostname, 100)}); '
                               'the bearer token is only sent to the feed host')
        out.append({'id': clean(entry.get('id'), 64) or None, 'url': url})
    return out


def read_advisory(url, token, opener=None):
    """(raw bytes, document, advisory summary) of one CSAF 2.0 VEX document, parsed by the intake's parser.
    The raw bytes are the snapshot handed to the intake: each document is read once per run."""
    raw = fetch.download_report(url, token, opener, what='Advisory')
    try:
        document = json.loads(raw.decode('utf-8'))
    except (ValueError, RecursionError):
        raise TriggerError('An advisory is not JSON') from None
    if parsers.detect_format(document) != 'csaf-vex':
        raise TriggerError('An advisory is not a CSAF 2.0 VEX or security advisory document')
    try:
        observations = parsers.parse_csaf_vex(document)
    except parsers.ReportError as error:
        raise TriggerError(f'An advisory was refused by the CSAF parser: {error}') from None
    tracking = document['document'].get('tracking') if isinstance(document['document'].get('tracking'), dict) else {}
    packages, ids = {}, set()
    for obs in observations:
        ids.update(obs['cve'])
        ids.update(obs['ghsa'])
        package = obs['package']
        group, artifact = package['name'].split(':', 1)
        entry = packages.setdefault(package['name'], {'purl': f'pkg:maven/{group}/{artifact}', 'affected': set(),
                                                      'fixed': set()})
        entry['affected'].update(package['versions'])
        if package['fixedVersion']:
            entry['fixed'].add(package['fixedVersion'])
    advisory = {
        'id': clean(tracking.get('id'), 64) or 'unknown',
        'version': clean(tracking.get('version'), 16) or None,
        'title': clean(document['document'].get('title'), 200),
        'url': url,
        'ids': sorted(ids),
        'severity': schema.severity_max([obs['severity'] for obs in observations]) if observations else 'unknown',
        'packages': [{'name': name, 'purl': p['purl'], 'affected': sorted(p['affected']), 'fixed': sorted(p['fixed'])}
                     for name, p in sorted(packages.items())],
    }
    return raw, document, advisory


# ---------------------------------------------------------------- inventory

def _purl_part(text):
    """A percent-encoded purl component, decoded, or None when it is empty or not validly encoded."""
    if not PURL_COMPONENT.fullmatch(text):
        return None
    try:
        decoded = urllib.parse.unquote(text, errors='strict')
    except UnicodeDecodeError:
        return None
    return decoded if decoded and not any(ord(c) < 32 for c in decoded) else None


def _purl_segment(text):
    """One namespace, name or subpath segment, percent-decoded exactly once, or None. The decoded value
    is checked, not the raw spelling: a decoded ".", ".." (also spelled %2e, %2E, .%2e, ...) or an
    embedded "/" (%2F) is refused, like an empty segment."""
    decoded = _purl_part(text)
    if decoded is None or decoded in ('.', '..') or '/' in decoded:
        return None
    return decoded


def split_purl(value):
    """(base purl pkg:type/namespace/name, decoded version or None), or (None, None) unless the whole
    string is a valid package URL: a type, non-empty percent-encoded namespace and name segments (Maven
    needs a namespace), an optional non-empty version, key=value qualifiers with valid unique keys and
    non-empty values, and an optional subpath. Namespace, name and subpath segments are validated after
    one percent-decoding: none may be empty, ".", ".." or contain "/"."""
    if not isinstance(value, str) or len(value) > MAX_PURL or not value.startswith('pkg:'):
        return None, None
    rest = value[4:]
    rest, has_subpath, subpath = rest.partition('#')
    if has_subpath:
        segments = subpath.strip('/').split('/')
        if not subpath.strip('/') or any(_purl_segment(seg) is None for seg in segments):
            return None, None
    rest, has_qualifiers, qualifiers = rest.partition('?')
    if has_qualifiers:
        keys = set()
        for pair in qualifiers.split('&'):
            key, equals, val = pair.partition('=')
            if not equals or not PURL_QUALIFIER_KEY.fullmatch(key) or key in keys or _purl_part(val) is None:
                return None, None
            keys.add(key)
    rest, has_version, version = rest.rpartition('@') if '@' in rest else (rest, '', '')
    if has_version:
        version = _purl_part(version)
        if version is None:
            return None, None
    else:
        version = None
    kind, slash, path = rest.partition('/')
    if not slash or not PURL_TYPE.fullmatch(kind):
        return None, None
    kind = kind.lower()
    segments = path.split('/')
    if len(segments) > 8 or (kind in PURL_NAMESPACE_REQUIRED and len(segments) < 2):
        return None, None
    decoded = [_purl_segment(seg) for seg in segments]
    if any(seg is None for seg in decoded):
        return None, None
    return f'pkg:{kind}/' + '/'.join(decoded), version


def inventory(client, org=''):
    """Every release Ortelius knows as deployed or affected, each with the vulnerabilities it matched on
    the release's SBOM and the endpoints (with environments) it is synced to.

    Releases are enumerated from syncedEndpoints and from affectedReleases at every severity
    (affectedReleases returns nothing without a severity). Each one is then read with
    release(name, version) { vulnerabilities, synced_endpoints }, the query verified on v12.

    Any answer the trigger cannot read completely (a missing field, a wrongly shaped row, an enumerated
    release that release() does not resolve) raises TriggerError "incomplete inventory": deciding on part
    of the inventory could report "no exposure" for a deployed release. Empty lists, and explicit nulls
    (a Go nil slice), are complete answers meaning "none"."""
    try:
        return _inventory(client, org)
    except ortelius_client.OrteliusError as error:
        raise TriggerError(f'incomplete inventory: {error}') from None


def _release_key(row, what):
    name, version = row.get('release_name'), row.get('release_version')
    if not (isinstance(name, str) and 0 < len(name) <= 256 and isinstance(version, str) and 0 < len(version) <= 128):
        raise TriggerError(f'incomplete inventory: a {what} row has no release name and version')
    return name, version


def _collection(record, field, what):
    if field not in record:
        raise TriggerError(f'incomplete inventory: {what} has no {field} field')
    rows = record[field]
    if rows is None:
        return []
    if not isinstance(rows, list) or not all(isinstance(r, dict) for r in rows):
        raise TriggerError(f'incomplete inventory: {what} has {field} in an unexpected shape')
    return rows


def _nullable(row, field, kind):
    """row[field] is present and is None or of the given type."""
    return field in row and (row[field] is None or isinstance(row[field], kind))


def _check_vulnerability(row, label):
    """Every field the exposure match reads, present and typed (GraphQL returns each requested field, so a
    missing one is a broken answer). cve_id identifies the row and is required; the others may be null."""
    problem = None
    if not isinstance(row.get('cve_id'), str) or not row['cve_id']:
        problem = 'a vulnerability without a cve_id string'
    elif not _nullable(row, 'aliases', list) or not all(isinstance(a, str) for a in row['aliases'] or []):
        problem = 'vulnerability aliases that are not a list of strings'
    elif not _nullable(row, 'fixed_in', list) or not all(isinstance(v, str) for v in row['fixed_in'] or []):
        problem = 'vulnerability fixed_in that is not a list of strings'
    elif not all(_nullable(row, f, str) for f in ('package', 'affected_version', 'full_purl', 'severity_rating')):
        problem = 'a vulnerability package, affected_version, full_purl or severity_rating that is missing or not a string'
    elif row['full_purl'] is not None and split_purl(row['full_purl']) == (None, None):
        problem = 'a vulnerability full_purl that is not a valid package URL'
    elif row['full_purl'] is None and row['package'] is not None and split_purl(row['package']) == (None, None):
        problem = 'a null full_purl and a package that is not a valid package URL'
    if problem:
        raise TriggerError(f'incomplete inventory: release {label} has {problem}')


def _inventory(client, org):
    pairs = set()
    for row in client.synced_endpoints(org):
        for release in _collection(row, 'releases', 'a syncedEndpoints row'):
            pairs.add(_release_key(release, 'syncedEndpoints release'))
    for severity in ortelius_client.SEVERITIES:
        for row in client.affected_releases(severity, org):
            pairs.add(_release_key(row, 'affectedReleases'))
    if len(pairs) > MAX_RELEASES:
        raise TriggerError('Ortelius returned more releases than the trigger bound')
    out = []
    for name, version in sorted(pairs):
        label = f'{clean(name, 120)}@{clean(version, 60)}'
        record = client.release(name, version)
        if record is None:
            raise TriggerError(f'incomplete inventory: Ortelius lists release {label} but release() does not resolve it')
        if record.get('name') != name or record.get('version') != version:
            raise TriggerError(f'incomplete inventory: release() for {label} answered another release')
        endpoints = set()
        for e in _collection(record, 'synced_endpoints', f'release {label}'):
            if not isinstance(e.get('endpoint_name'), str) or not e['endpoint_name']:
                raise TriggerError(f'incomplete inventory: release {label} has a synced endpoint without a name')
            if not _nullable(e, 'environment', str):
                raise TriggerError(f'incomplete inventory: release {label} has an endpoint environment that is missing '
                                   'or not a string')
            endpoints.add((e['endpoint_name'], (e['environment'] or '').strip().lower()))
        vulnerabilities = _collection(record, 'vulnerabilities', f'release {label}')
        for vulnerability in vulnerabilities:
            _check_vulnerability(vulnerability, label)
        out.append({'name': name, 'version': version, 'record': record, 'endpoints': sorted(endpoints),
                    'vulnerabilities': vulnerabilities})
    return out


def exposures(advisory, releases):
    """(release, version, endpoint, environment, purl, matchedBy) rows where the advisory applies. A matching
    release synced to no endpoint yields one row with endpoint None: it is not deployed."""
    ids = set(advisory['ids'])
    found = {}
    for release in releases:
        for vulnerability in release['vulnerabilities']:
            # Rows are validated in _inventory. With full_purl null, the package PURL stands in for it:
            # both its base and its version (when it carries one) take part in the match.
            source = vulnerability.get('full_purl') if vulnerability.get('full_purl') is not None \
                else vulnerability.get('package')
            base, version = split_purl(source)
            aliases = vulnerability.get('aliases') if isinstance(vulnerability.get('aliases'), list) else []
            known = {vulnerability.get('cve_id')} | {a for a in aliases if isinstance(a, str)}
            for package in advisory['packages']:
                if base is not None and base != package['purl']:
                    continue
                by_id = sorted(ids & known)
                if by_id:
                    matched = f'advisory id {by_id[0]}'
                elif base == package['purl'] and version in package['affected']:
                    matched = f'package {package["purl"]}@{version} (known_affected)'
                else:
                    continue
                for endpoint, environment in release['endpoints'] or [(None, '')]:
                    key = (release['name'], release['version'], endpoint or '')
                    found.setdefault(key, {
                        'release': release['name'], 'version': release['version'], 'endpoint': endpoint,
                        'environment': environment,
                        'purl': f'{base}@{version}' if base and version else (base or package['purl']),
                        'matchedBy': matched})
    return [found[key] for key in sorted(found)]


# ---------------------------------------------------------------- de-duplication

def already_filed(github, repository, document, policy_path, intake_login, project_path):
    """(issue references, None) when the intake account already filed every finding this advisory yields for
    the repository (computed with the intake's own index, parser, triage and markers), else (None, the
    de-duplication note for the decision log).
    The mapped project contract is the one handed to the intake (--project-manifest), validated as the
    intake validates it: it decides whether a CSAF finding maps to the root pom.xml (#1538), so the
    markers here are the markers the intake files."""
    project = json.loads(Path(project_path).read_text(encoding='utf-8'))
    issues.validate_project(project)
    index = fetch.repository_index(github, repository)
    observations = parsers.parse_csaf_vex(document, index=index, project=project)
    findings = triage.deterministic(repository, index['revision'], observations, index)['findings']
    policy_document = json.loads(Path(policy_path).read_text(encoding='utf-8')) if policy_path else None
    if intake_login:
        policy_document = dict(policy_document or {'schema': issues.POLICY_SCHEMA}, intakeLogin=intake_login)
    policy = issues.load_policy(policy_document)
    listed = issues.list_intake_issues(github, repository, policy)
    known = issues.existing_fingerprints(listed, policy['intakeLogin'])
    # An open issue the intake filed unarmed does not count as filed when an enabled policy path may
    # arm its finding now: the intake then re-plans it in place (vuln_issues.plan, issue #1542) or, when
    # the issue also holds findings this advisory does not, splits the armed ones into a new issue (#1547).
    # Both use the intake's own coverage rule (vuln_issues.replan_scope).
    candidates = issues.replan_candidates(listed, policy)
    fingerprints = {f['fingerprint'] for f in findings}
    new, filed, actionable = [], {}, {}
    for f in findings:
        entry = known.get(f['fingerprint'])
        if entry is None:
            new.append(f)
        elif entry['number'] in candidates and issues.may_arm(f, policy):
            actionable.setdefault(entry['number'], set()).add(f['fingerprint'])
        else:
            filed[entry['number']] = entry['state']
    if findings and not new and not actionable:
        return sorted(f'#{number} ({state})' for number, state in filed.items()), None
    parts = []
    if new or not findings:
        parts.append('no intake issue carries these findings yet' if len(new) == len(findings)
                     else f'{len(new)} of {len(findings)} finding(s) are not filed yet')
    for number, held in sorted(actionable.items()):
        issue = candidates[number]
        total = len(issues.issue_markers(issue))
        if issues.replan_scope(issue, fingerprints) == 'replan':
            parts.append(f'#{number} (open, unarmed) carries {len(held)} of these findings and the policy may arm '
                         'them now; the intake may re-plan it in place')
        else:
            parts.append(f'#{number} (open, unarmed) carries {len(held)} of these findings and also findings this '
                         f'advisory does not hold ({total - len(issues.issue_markers(issue) & fingerprints)} of '
                         f'{total}); the policy may arm them now, so the intake may split them into a new armed '
                         f'issue and keep the others on #{number}')
    parts += [f'#{number} ({state}) already carries the others' for number, state in sorted(filed.items())]
    return None, 'checked: ' + '; '.join(parts)


# ---------------------------------------------------------------- intake handoff

def intake_command(settings, snapshot, target, mode, output_dir, signals=None):
    """The vulnerability_intake.py argv for one advisory and one mapped repository. Paths only, no secrets.
    The intake reads the advisory snapshot the trigger evaluated (--report), never the feed again: a
    revision published between the two reads cannot change what is filed, and the intake never receives
    the feed token. signals ({'epss'|'kev': path}) are the exploitation snapshots the trigger read, copied
    byte for byte, so the intake orders its plan by the same scores."""
    argv = [sys.executable, '-B', str(TOOLS / 'vulnerability_intake.py'), 'run',
            '--repository', target['repository'], '--provider', 'lightwell', '--report', snapshot,
            '--project-manifest', target['projectManifest']]
    if target.get('policy'):
        argv += ['--policy', target['policy']]
    for kind, path in sorted((signals or {}).items()):
        argv += [f'--{kind}-file', path]
    if settings.get('intakeLogin'):
        argv += ['--intake-login', settings['intakeLogin']]
    if settings.get('tokenFile'):
        argv += ['--token-file', settings['tokenFile']]
    elif settings.get('gh'):
        argv += ['--gh']
    if mode == 'create' and settings.get('issuesTokenFile'):
        argv += ['--issues-token-file', settings['issuesTokenFile']]
    argv += ['--create' if mode == 'create' else '--dry-run', '--output-dir', output_dir]
    return argv


def run_intake(argv, seconds=INTAKE_SECONDS):
    """Run the intake. Returns (exit code, last stderr line); its stdout (issue bodies) is not echoed."""
    try:
        completed = subprocess.run(argv, stdin=subprocess.DEVNULL, capture_output=True, text=True,
                                   timeout=seconds, check=False, env={**os.environ, 'PYTHONDONTWRITEBYTECODE': '1'})
    except subprocess.TimeoutExpired:
        return 124, f'the intake exceeded {seconds} seconds'
    except OSError:
        return 127, 'the intake could not be started'
    lines = [line for line in (completed.stderr or '').splitlines() if line.strip()]
    return completed.returncode, lines[-1] if lines else ''


def plan_summary(output_dir, repository):
    try:
        plan = json.loads((Path(output_dir) / 'plan.json').read_text(encoding='utf-8'))
    except (OSError, ValueError):
        return None
    created = plan.get('created') if isinstance(plan.get('created'), list) else []
    updated = plan.get('updated') if isinstance(plan.get('updated'), list) else []
    split = plan.get('split') if isinstance(plan.get('split'), list) else []
    return {
        'issues': [{'title': clean(i.get('title'), 200), 'armed': bool(i.get('armed')), 'kind': clean(i.get('kind'), 40)}
                   for i in plan.get('issues') or [] if isinstance(i, dict)],
        'skipped': [clean(s.get('reason'), 200) for s in plan.get('skipped') or [] if isinstance(s, dict)],
        'warnings': [clean(w, 300) for w in plan.get('warnings') or []],
        # Advised overrides (vuln_issues.plan_overrides): why each was not planned (reason) or filed unarmed
        # because the platform manages an artifact built against the family (refusal).
        'overrides': [{'bom': clean(o.get('bom'), 200), 'version': clean(o.get('version'), 64),
                       'armed': o.get('armed') is True,
                       **({'reason': clean(o['reason'], 300)} if isinstance(o.get('reason'), str) else {}),
                       **({'refusal': clean(o['refusal'], 300)} if isinstance(o.get('refusal'), str) else {})}
                      for o in plan.get('overrides') or [] if isinstance(o, dict)],
        # vuln_issues.create records {number, title, findings} per created issue.
        'created': [{'number': c['number'], 'title': clean(c.get('title'), 200),
                     'url': f'https://github.com/{repository}/issues/{c["number"]}'}
                    for c in created if isinstance(c, dict) and type(c.get('number')) is int],
        # Re-planned unarmed issues (vuln_issues.plan updates); vuln_issues.update records whether each was
        # updated or left alone because it changed since the listing.
        'replanned': [{'number': u['number'], 'title': clean(u.get('title'), 200), 'armed': bool(u.get('armed'))}
                      for u in plan.get('updates') or [] if isinstance(u, dict) and type(u.get('number')) is int],
        'updated': [{'number': u['number'], 'updated': u.get('updated') is True,
                     **({'reason': clean(u['reason'], 200)} if isinstance(u.get('reason'), str) else {}),
                     'url': f'https://github.com/{repository}/issues/{u["number"]}'}
                    for u in updated if isinstance(u, dict) and type(u.get('number')) is int],
        # A split stopped after its PATCH (vuln_issues.SplitWriteError): what was patched and what the response showed.
        **({'error': clean(plan['error'], 400)} if isinstance(plan.get('error'), str) else {}),
        # Exploitation signals (issue #1569): each planned issue's priority and exploitation gate, in plan order.
        **({'priorities': [{'title': clean(i.get('title'), 200), 'armed': bool(i.get('armed')),
                            'reason': clean((i.get('priority') or {}).get('reason'), 300),
                            **({'gate': clean(i['priority']['gate'], 300)}
                               if isinstance((i.get('priority') or {}).get('gate'), str) else {})}
                           for i in plan.get('issues') or [] if isinstance(i, dict) and isinstance(i.get('priority'), dict)]}
           if isinstance(plan.get('signals'), dict) else {}),
        # Planned splits (vuln_issues.plan splits, #1547): the new armed issue's title per old issue.
        'splits': [{'number': d['number'], 'title': clean((d.get('issue') or {}).get('title'), 200), 'armed': True}
                   for d in plan.get('splits') or [] if isinstance(d, dict) and type(d.get('number')) is int
                   and isinstance(d.get('issue'), dict)],
        # Split unarmed issues (vuln_issues.split, #1547): the old issue keeps the findings the report does not
        # hold; the armed subset is filed as a new issue.
        'split': [{'number': d['number'], 'split': d.get('split') is True, **({'patched': True} if d.get('patched') is True else {}),
                   **({'created': 'unknown'} if d.get('created') == 'unknown' else {}),
                   **({'reason': clean(d['reason'], 200)} if isinstance(d.get('reason'), str) else {}),
                   **({'created': d['created']['number'],
                       'createdUrl': f'https://github.com/{repository}/issues/{d["created"]["number"]}'}
                      if isinstance(d.get('created'), dict) and type(d['created'].get('number')) is int else {}),
                   'url': f'https://github.com/{repository}/issues/{d["number"]}'}
                  for d in split if isinstance(d, dict) and type(d.get('number')) is int],
    }


# ---------------------------------------------------------------- the decision

def now_utc():
    return datetime.datetime.now(datetime.timezone.utc).replace(microsecond=0).isoformat().replace('+00:00', 'Z')


def evaluate(settings, mapping, ortelius, github=None, lightwell_opener=None, runner=run_intake, now=now_utc):
    """One trigger run. Returns the decision log; performs the intake handoffs the mode allows."""
    mode = settings['mode']
    environments = settings.get('environments') or mapping['environments']
    token = fetch.read_bearer_token(settings['lightwellTokenFile']) if settings.get('lightwellTokenFile') else None
    log = {'schema': LOG_SCHEMA, 'generatedAt': now(), 'mode': mode, 'simulatedAdvisorySource': True,
           'feed': {'url': settings['feedUrl']},
           'inventory': {'source': 'ortelius', 'url': ortelius.base, 'authenticated': ortelius.authenticated,
                         'environments': environments},
           'advisories': [], 'errors': []}
    entries = feed_entries(settings['feedUrl'], token, lightwell_opener)
    if settings.get('advisory'):
        wanted = settings['advisory'].lower()
        entries = [e for e in entries if (e['id'] or '').lower() == wanted]
    log['feed']['entries'] = len(entries)
    releases = inventory(ortelius, mapping['org'])
    records = {(r['name'], r['version']): r['record'] for r in releases}
    endpoints = {e for r in releases for e in r['endpoints']}
    log['inventory']['releases'] = len(releases)
    log['inventory']['endpoints'] = len(endpoints)
    log['inventory']['endpointsInScope'] = sum(1 for _, environment in endpoints if environment in environments)
    minimum = settings.get('minSeverity') or mapping['minSeverity']
    log['minSeverity'] = minimum
    signals = settings.get('signals') or {}
    if signals:
        log['signals'] = exploitation.describe(*(signals[k][1] if k in signals else None for k in ('epss', 'kev')))
    pending = []
    for entry in entries:
        try:
            raw, document, advisory = read_advisory(entry['url'], token, lightwell_opener)
        except (TriggerError, fetch.FetchError) as error:
            log['advisories'].append({'id': entry['id'], 'url': entry['url'], 'decisions': [
                {'decision': 'error', 'reason': clean(error)}]})
            log['errors'].append(f'{entry["id"]}: {clean(error)}')
            continue
        record = dict(advisory, exposures=[], ignored=[], decisions=[])
        log['advisories'].append(record)
        found = exposures(advisory, releases)
        record['exposures'] = [e for e in found if e['endpoint'] and e['environment'] in environments]
        record['ignored'] = [dict(e, reason='not synced to any endpoint' if not e['endpoint'] else
                                  f'environment {e["environment"] or "unset"} is not in scope')
                             for e in found if not (e['endpoint'] and e['environment'] in environments)]
        if signals:
            record['priority'] = advisory_priority(advisory, signals, len(record['exposures']))
        if not advisory['packages']:
            record['decisions'].append({'decision': 'skip', 'reason': 'the advisory states no known_affected Maven package'})
            continue
        if not record['exposures']:
            record['decisions'].append({'decision': 'no-exposure', 'reason': (
                f'no release synced to {"/".join(environments)} in Ortelius carries {", ".join(advisory["ids"]) or "the advisory"} '
                'or a known_affected package version (OSV data in Ortelius may lag; re-evaluated on the next run)')})
            continue
        if not schema.severity_at_least(advisory['severity'], minimum):
            record['decisions'].append({'decision': 'skip', 'reason': (
                f'severity {advisory["severity"]} is below the trigger minimum {minimum}')})
            continue
        if not any(p['fixed'] for p in advisory['packages']):
            record['decisions'].append({'decision': 'skip', 'reason': 'the advisory states no fixed version'})
            continue
        targets = {}
        for exposure in record['exposures']:
            target = mapping['components'].get(exposure['release'])
            label = f'{exposure["release"]}@{exposure["version"]}'
            if target is None:
                record['decisions'].append({'decision': 'refused', 'reason': (
                    f'release {exposure["release"]} is not in the reviewed mapping; the repository is never '
                    'guessed from a release name'), 'releases': [label]})
                continue
            problem, evidence = check_release(records[(exposure['release'], exposure['version'])],
                                              exposure['release'], exposure['version'], target)
            if problem:
                record['decisions'].append({'decision': 'refused', 'reason': problem, 'releases': [label]})
                continue
            group = targets.setdefault((target['repository'], target['projectManifest'], target['policy']),
                                       {'target': target, 'releases': set(), 'endpoints': set(), 'evidence': {}})
            group['releases'].add(label)
            group['endpoints'].add(f'{exposure["endpoint"]} ({exposure["environment"]})')
            group['evidence'][label] = evidence
        pending.append((record, advisory, raw, document, targets))
    if signals:
        # Priority order (issue #1569): KEV, EPSS percentile, severity, deployed instances; then the advisory id.
        pending.sort(key=lambda item: (issues.priority_key(item[0]['priority']), item[0]['id']))
        log['advisories'].sort(key=lambda a: (0, issues.priority_key(a['priority']), a['id']) if a.get('priority')
                               else (1,))
    for record, advisory, raw, document, targets in pending:
        for (repository, _, _), group in sorted(targets.items()):
            record['decisions'].append(decide(settings, advisory, raw, document, group, github, runner,
                                              record.get('priority')))
    log['summary'] = {
        'advisories': len(log['advisories']),
        'exposedAdvisories': sum(1 for a in log['advisories'] if a.get('exposures')),
        'intakeRuns': sum(1 for a in log['advisories'] for d in a['decisions'] if d['decision'] in ('intake-ran',)),
        'decisions': {k: sum(1 for a in log['advisories'] for d in a['decisions'] if d['decision'] == k)
                      for k in sorted({d['decision'] for a in log['advisories'] for d in a['decisions']})},
    }
    return log


def advisory_priority(advisory, signals, instances):
    """The priority of one advisory (vuln_issues.priority): its CVE identifiers' KEV listing and EPSS score,
    its severity, and the number of in-scope deployed instances that carry it."""
    cves = sorted(i for i in advisory['ids'] if schema.CVE.fullmatch(i))
    block = exploitation.signals_for({'identifiers': {'cve': cves}},
                                     signals['epss'][1] if 'epss' in signals else None,
                                     signals['kev'][1] if 'kev' in signals else None)
    value = issues.priority([{'exploitation': block, 'severity': advisory['severity']}], instances)
    return dict(value, epssReason=block['epssReason'], kevReason=block['kevReason'])


def canonical_repository(value):
    """owner/name of a GitHub repository reference (https URL, with or without userinfo, git@github.com:,
    or owner/name), or None. Userinfo is dropped, never returned: an authenticated remote must not leak."""
    if not isinstance(value, str) or not value.strip() or len(value) > 500:
        return None
    text = value.strip()
    if text.startswith('git@github.com:'):
        path = text[len('git@github.com:'):]
    elif '://' in text:
        try:
            parts = urllib.parse.urlsplit(text)
            host = (parts.hostname or '').lower()
            port = parts.port
        except ValueError:
            return None
        if parts.scheme != 'https' or host != 'github.com' or port or parts.query or parts.fragment:
            return None
        path = parts.path.lstrip('/')
    else:
        path = text
    match = REPOSITORY_PATH.fullmatch(path)
    if not match:
        return None
    try:
        fetch.validate_repository(match[1])
    except fetch.FetchError:
        return None
    return match[1]


def check_release(release, name, version, target):
    """(refusal reason or None, evidence) for an inventory release record against its mapping entry.
    Evidence holds only validated values: the commit, the image digest and the canonical owner/name.
    The recorded git URL itself is never logged (it may carry credentials in its userinfo)."""
    evidence = {}
    if isinstance(release.get('git_commit'), str) and COMMIT.fullmatch(release['git_commit']):
        evidence['git_commit'] = release['git_commit']
    if isinstance(release.get('docker_sha'), str) and DIGEST.fullmatch(release['docker_sha']):
        evidence['docker_sha'] = release['docker_sha']
    recorded = release.get('git_url') or release.get('git_repo')
    if recorded:
        repository = canonical_repository(recorded)
        if repository is None:
            return (f'the inventory records a git URL for {name}@{version} that is not a recognised GitHub repository '
                    f'URL; the reviewed mapping says {target["repository"]}'), evidence
        evidence['repository'] = repository
        if repository.lower() != target['repository'].lower():
            return (f'the inventory records repository {repository} for {name}@{version}, the reviewed mapping '
                    f'says {target["repository"]}'), evidence
    return None, evidence


def decide(settings, advisory, raw, document, group, github, runner, priority=None):
    target = group['target']
    decision = {'decision': None, 'reason': None, 'repository': target['repository'], 'module': target['module'],
                'projectManifest': Path(target['projectManifest']).name,
                'releases': sorted(group['releases']), 'endpoints': sorted(group['endpoints']),
                'inventoryEvidence': group['evidence']}
    if github is not None:
        try:
            filed, note = already_filed(github, target['repository'], document, target['policy'],
                                        settings.get('intakeLogin'), target['projectManifest'])
        except (fetch.FetchError, parsers.ReportError, triage.TriageError, issues.PolicyError, schema.SchemaError,
                OSError, ValueError, RecursionError) as error:
            decision.update(decision='error', reason=f'the de-duplication check failed: {clean(error)}')
            return decision
        if filed:
            decision.update(decision='skip', reason=f'the intake account already filed this advisory: {", ".join(filed)}')
            return decision
        decision['deduplication'] = note
    else:
        decision['deduplication'] = 'not checked here (no GitHub credential); the intake de-duplicates itself'
    fixed = ', '.join(f'{p["name"]} {"/".join(p["affected"])} -> {"/".join(p["fixed"])}' for p in advisory['packages'] if p['fixed'])
    reason = (f'{advisory["id"]} ({", ".join(advisory["ids"])}, {advisory["severity"]}) is deployed in '
              f'{", ".join(sorted(group["endpoints"]))}; fix: {fixed}')
    if priority:
        reason += f'; priority: {priority["reason"]}'
    signals = settings.get('signals') or {}
    with tempfile.TemporaryDirectory(prefix='remediation-trigger-') as tmp:  # private: mode 0700
        snapshot = Path(tmp) / SNAPSHOT_NAME
        output_dir = Path(tmp) / 'out'
        output_dir.mkdir(mode=0o700)
        signal_paths = {kind: str(Path(tmp) / SIGNAL_NAMES[kind]) for kind in signals}
        argv = intake_command(settings, str(snapshot), target, settings['mode'], str(output_dir), signal_paths)
        placeholders = {str(output_dir): '<output-dir>', str(snapshot): '<advisory-snapshot>',
                        **{path: f'<{kind}-snapshot>' for kind, path in signal_paths.items()}}
        shown = [placeholders.get(a, a) for a in argv]
        if settings['mode'] == 'plan':
            decision.update(decision='would-run-intake', reason=reason, command=shown)
            return decision
        for path, data in [(snapshot, raw)] + [(Path(signal_paths[k]), signals[k][0]) for k in sorted(signals)]:
            fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
            with os.fdopen(fd, 'wb') as handle:
                handle.write(data)
        code, last = runner(argv)
        decision.update(command=shown, intakeExitCode=code, intake=plan_summary(output_dir, target['repository']))
        if code != 0:
            decision.update(decision='intake-failed', reason=f'the intake exited {code}: {clean(last)}')
        else:
            decision.update(decision='intake-ran', reason=reason)
    return decision


# ---------------------------------------------------------------- CLI

def parser():
    p = argparse.ArgumentParser(description=__doc__.split('\n\n')[0])
    sub = p.add_subparsers(dest='command', required=True)
    run = sub.add_parser('run', help='poll the feed, query the inventory, decide, hand off to the intake')
    run.add_argument('--feed-url', required=True, help='https:// ROLIE feed of CSAF documents (the simulated Lightwell feed)')
    run.add_argument('--lightwell-token-file', help='bearer token file, sent only to the feed host (never logged)')
    run.add_argument('--ortelius-url', required=True, help='Ortelius origin, https:// or an in-cluster http:// Service')
    run.add_argument('--ortelius-user', help='Ortelius local user (viewer role is enough)')
    run.add_argument('--ortelius-password-file', help='file holding that user\'s password (never logged)')
    run.add_argument('--mapping', required=True, help='reviewed ai-sdlc.remediation-trigger-mapping/v1 file')
    run.add_argument('--mode', choices=MODES, default='plan')
    run.add_argument('--environment', action='append', help='override the mapping environments (repeatable)')
    run.add_argument('--min-severity', choices=TRIGGER_SEVERITIES,
                     help='skip advisories below this severity (overrides the mapping minSeverity; default medium)')
    run.add_argument('--advisory', help='only this feed entry id (for example LW-2026-0001)')
    run.add_argument('--token-file', help='GitHub read credential: a token file or an installer-managed credential.json '
                     '(de-duplication check and intake reads)')
    run.add_argument('--gh', action='store_true', help='local runs only: use the GitHub CLI login for reads')
    run.add_argument('--issues-token-file', help='--mode create: credential with Issues: write (a token file or an '
                     'installer-managed credential.json), passed to the intake')
    run.add_argument('--intake-login', help='account that files intake issues; only its markers are trusted')
    run.add_argument('--decision-log', help='write the decision log here (default: stdout)')
    run.add_argument('--epss-file', help='pinned FIRST EPSS snapshot (daily CSV, plain or gzip, or an EPSS API response): '
                     'orders advisories and is handed to the intake')
    run.add_argument('--kev-file', help='pinned CISA KEV catalog snapshot (JSON): orders advisories and is handed to '
                     'the intake')
    return p


def check_credentials(args, mapping):
    """Each GitHub credential file holds a plain token or the installer-managed credential.json
    document (vuln_fetch.read_github_credential). A document is scoped to one repository, so every
    mapped repository must be that one; the issues credential's account must be --intake-login, the
    only account whose markers de-duplicate. Nothing of either file is logged. Returns the validated
    read credential (or None): the trigger's GitHub client is built from that snapshot, never from a
    second read of the file, so a rotation in between cannot bring in another repository's document."""
    validated = None
    for path, what in ((args.token_file, 'the read credential'), (args.issues_token_file, 'the issues credential')):
        if not path:
            continue
        credential = fetch.read_github_credential(path)
        if path == args.token_file and what == 'the read credential':
            validated = credential
        if credential['repository'] is not None:
            others = sorted({c['repository'] for c in mapping['components'].values()} - {credential['repository']})
            if others:
                raise TriggerError(f'{what} is scoped to {credential["repository"]}, not to the mapped '
                                   f'repositories {", ".join(others)}')
        if (path == args.issues_token_file and credential['actorLogin'] and args.intake_login
                and credential['actorLogin'].lower() != args.intake_login.lower()):
            raise TriggerError('the issues credential belongs to another account than --intake-login')
    return validated


def load_signals(args):
    """{'epss'|'kev': (raw bytes, parsed snapshot)}: each snapshot is read once, validated (fail closed) and
    handed to the intake byte for byte."""
    signals = {}
    if args.epss_file:
        raw = exploitation.read_snapshot(args.epss_file, exploitation.MAX_EPSS_BYTES)
        signals['epss'] = (raw, exploitation.parse_epss(raw))
    if args.kev_file:
        raw = exploitation.read_snapshot(args.kev_file, exploitation.MAX_KEV_BYTES)
        signals['kev'] = (raw, exploitation.parse_kev(raw))
    return signals


def main(argv=None, ortelius_opener=None, lightwell_opener=None, github=None, runner=run_intake):
    args = parser().parse_args(argv)
    if args.mode == 'create' and not args.intake_login:
        print('remediation-trigger: --mode create needs --intake-login (only its markers are trusted)', file=sys.stderr)
        return 2
    if args.mode == 'create' and not (args.issues_token_file or args.gh):
        print('remediation-trigger: --mode create needs --issues-token-file (or --gh for a local run)', file=sys.stderr)
        return 2
    if bool(args.ortelius_user) != bool(args.ortelius_password_file):
        print('remediation-trigger: --ortelius-user and --ortelius-password-file go together', file=sys.stderr)
        return 2
    if args.advisory and not ADVISORY_FILTER.fullmatch(args.advisory):
        print('remediation-trigger: --advisory is invalid', file=sys.stderr)
        return 2
    if args.environment and not all(ENVIRONMENT.fullmatch(e) for e in args.environment):
        print('remediation-trigger: --environment must be a lower-case name', file=sys.stderr)
        return 2
    settings = {'mode': args.mode, 'feedUrl': args.feed_url, 'lightwellTokenFile': args.lightwell_token_file,
                'advisory': args.advisory, 'minSeverity': args.min_severity, 'environments': sorted(set(args.environment)) if args.environment else None,
                'tokenFile': args.token_file, 'gh': args.gh, 'issuesTokenFile': args.issues_token_file,
                'intakeLogin': args.intake_login}
    try:
        settings['signals'] = load_signals(args)
    except exploitation.SignalError as error:
        print(f'remediation-trigger: {error}', file=sys.stderr)
        return 1
    try:
        mapping = load_mapping(args.mapping)
        read_credential = check_credentials(args, mapping) if (args.token_file or args.issues_token_file) else None
        ortelius = ortelius_client.Ortelius(args.ortelius_url, opener=ortelius_opener, user_agent='ai-sdlc-remediation-trigger')
        if args.ortelius_user:
            ortelius.login(args.ortelius_user, ortelius_client.read_password(args.ortelius_password_file))
        if github is None and (args.token_file or args.gh):
            github = fetch.GitHub(read_credential['token'] if args.token_file else fetch.gh_token())
        log = evaluate(settings, mapping, ortelius, github=github, lightwell_opener=lightwell_opener, runner=runner)
    except (TriggerError, ortelius_client.OrteliusError, fetch.FetchError) as error:
        print(f'remediation-trigger: {error}', file=sys.stderr)
        return 1
    text = json.dumps(log, indent=1, sort_keys=False) + '\n'
    if args.decision_log:
        target = Path(args.decision_log)
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text, encoding='utf-8')
    else:
        sys.stdout.write(text)
    failed = any(d['decision'] in ('error', 'intake-failed') for a in log['advisories'] for d in a['decisions'])
    for advisory in log['advisories']:
        for decision in advisory['decisions']:
            print(f'{advisory.get("id")}: {decision["decision"]}'
                  + (f' {decision["repository"]}' if decision.get('repository') else '')
                  + f' - {decision.get("reason", "")}', file=sys.stderr)
    return 1 if failed else 0


if __name__ == '__main__':
    sys.exit(main())
