"""Deterministic parsers from provider reports to observations.

An observation (ai-sdlc.vulnerability-observation/v1) is one provider result
in a uniform shape: no interpretation beyond what the format states. Known
formats are parsed here without a model:

- SARIF 2.1.0 (CodeQL, and any scanner that emits SARIF: Trivy, OWASP
  Dependency-Check, Semgrep, SonarQube exports, ...);
- the GitHub code scanning alerts API;
- the GitHub Dependabot alerts API;
- CSAF 2.0 VEX and security advisory documents (the format Red Hat publishes
  advisories and VEX in), for Maven dependencies.

Anything else becomes a bounded `document` observation that only the
generative triage stage can interpret. Every text field from a report is
untrusted: it is cleaned (vuln_schema.clean_text) and bounded here, and it is
fenced again before any prompt.
"""
import bisect
import functools
import hashlib
import json
import re
import urllib.parse

import vuln_schema as schema

MAX_OBSERVATIONS = 5000
MAX_DOCUMENT_CHARS = 48_000
CVSS_BANDS = ((9.0, 'critical'), (7.0, 'high'), (4.0, 'medium'), (0.1, 'low'))
# Without a security-severity, SARIF levels describe rule precision, not risk.
LEVEL_SEVERITY = {'error': 'medium', 'warning': 'low', 'note': 'note', 'none': 'note'}
ADVISORY_SEVERITY = {'critical': 'critical', 'high': 'high', 'moderate': 'medium', 'medium': 'medium',
                     'low': 'low'}
CWE_TAG = re.compile(r'(?i)^external/cwe/cwe-0*([1-9][0-9]{0,5})$')
TRIVY_PACKAGE = re.compile(r'Package: (\S+)\s+Installed Version: (\S+)(?:.*?Fixed Version: ([^\s]*))?', re.S)
LOCKFILE_ECOSYSTEM = {'package-lock.json': 'npm', 'npm-shrinkwrap.json': 'npm', 'yarn.lock': 'npm',
                      'pnpm-lock.yaml': 'npm', 'pom.xml': 'maven', 'build.gradle': 'maven', 'go.sum': 'go',
                      'go.mod': 'go', 'requirements.txt': 'pip', 'poetry.lock': 'pip', 'Cargo.lock': 'rust',
                      'Gemfile.lock': 'rubygems'}


GITHUB_URL = re.compile(r'https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/security/')
ENVELOPE_FORMATS = {'github-code-scanning': {'github-code-scanning-alerts', 'sarif'},
                    'dependabot': {'dependabot-alerts'}, 'file': {'json', 'text'},
                    'lightwell': {'csaf-vex'}}


class ReportError(ValueError):
    """A report is malformed or exceeds a bound."""


def severity_from_score(score):
    try:
        value = float(score)
    except (TypeError, ValueError):
        return None
    if not 0 <= value <= 10:
        return None
    for floor, name in CVSS_BANDS:
        if value >= floor:
            return name
    return 'note'


def normalize_path(uri):
    """A repository-relative path from a SARIF URI or API path, or None."""
    if not isinstance(uri, str) or not uri:
        return None
    path = re.sub(r'^file://', '', uri)
    for prefix in ('/github/workspace/', '/workspace/source/'):
        if path.startswith(prefix):
            path = path[len(prefix):]
    path = path.lstrip('/')
    while path.startswith('./'):
        path = path[2:]
    path = path.replace('%20', ' ')
    if not schema.PATH.fullmatch(path) or len(path) > 512 or any(p in ('.', '..') for p in path.split('/')):
        return None
    return path


def _ids(pattern, values):
    found = set()
    for value in values:
        if isinstance(value, str):
            found.update(pattern.findall(value.upper() if pattern is not schema.GHSA else value))
    return sorted(found)


def _ghsa(values):
    found = set()
    for value in values:
        if isinstance(value, str):
            for match in re.findall(r'(?i)GHSA(?:-[23456789cfghjmpqrvwx]{4}){3}', value):
                found.add('GHSA' + match[4:].lower())
    return sorted(found)


def cwe_from_tags(tags):
    out = set()
    for tag in tags or []:
        match = CWE_TAG.match(tag) if isinstance(tag, str) else None
        if match:
            out.add(f'CWE-{int(match.group(1))}')
    return sorted(out)


def _line_range(start, end):
    if type(start) is not int or start < 1:
        return []
    end = end if type(end) is int and end >= start else start
    return [{'start': start, 'end': end}]


def _package_ecosystem(path):
    name = (path or '').rsplit('/', 1)[-1]
    return LOCKFILE_ECOSYSTEM.get(name)


def observation(**fields):
    """Fill defaults and validate the shape of one observation."""
    base = {'schema': schema.OBSERVATION_SCHEMA, 'kind': 'finding', 'url': None, 'revision': None,
            'ruleId': None, 'title': '', 'message': '', 'severity': 'unknown', 'cwe': [], 'cve': [],
            'ghsa': [], 'path': None, 'lines': [], 'package': None, 'text': None}
    base.update(fields)
    base['id'] = f'{base["provider"]}:{base["providerId"]}'
    if base['provider'] not in schema.PROVIDERS or not schema.PROVIDER_ID.fullmatch(base['providerId']):
        raise ReportError('observation identity is invalid')
    if not schema.RULE.fullmatch(base['tool'] or ''):
        base['tool'] = 'unknown'
    if base['ruleId'] is not None and not schema.RULE.fullmatch(base['ruleId']):
        base['ruleId'] = None
    if base['url'] is not None and not (schema.URL.fullmatch(base['url']) and GITHUB_URL.match(base['url'])):
        base['url'] = None
    if base['revision'] is not None and not schema.REVISION.fullmatch(base['revision']):
        base['revision'] = None
    base['title'] = schema.clean_text(base['title'], schema.MAX_TITLE)
    base['message'] = schema.clean_text(base['message'])
    if base['severity'] not in schema.SEVERITIES:
        base['severity'] = 'unknown'
    base['category'] = 'dependency' if base['package'] else 'code'
    return base


def alert_html_url(api_url):
    """The web URL of a GitHub code scanning alert from its API URL."""
    match = re.fullmatch(r'https://api\.github\.com/repos/([^/]+/[^/]+)/code-scanning/alerts/([0-9]+)',
                         api_url if isinstance(api_url, str) else '')
    return f'https://github.com/{match.group(1)}/security/code-scanning/{match.group(2)}' if match else None


def _rule_lookup(run):
    """Map (component index or None, rule index) and rule id to rule objects."""
    tool = run.get('tool') or {}
    driver = tool.get('driver') or {}
    components = [driver] + list(tool.get('extensions') or [])
    by_id, by_index = {}, {}
    for position, component in enumerate(components):
        for index, rule in enumerate(component.get('rules') or []):
            if isinstance(rule, dict):
                by_index[(position, index)] = rule
                if isinstance(rule.get('id'), str):
                    by_id.setdefault(rule['id'], rule)
    return by_id, by_index


def _sarif_rule(result, by_id, by_index):
    ref = result.get('rule') if isinstance(result.get('rule'), dict) else {}
    index = ref.get('index', result.get('ruleIndex'))
    component = ref.get('toolComponent', {}).get('index') if isinstance(ref.get('toolComponent'), dict) else None
    position = 0 if component is None else component + 1
    if type(index) is int and (position, index) in by_index:
        return by_index[(position, index)]
    rule_id = result.get('ruleId') or ref.get('id')
    return by_id.get(rule_id, {})


def parse_sarif(document, *, provider='sarif'):
    """Observations from one SARIF 2.1.0 log."""
    if not isinstance(document, dict) or document.get('version') != '2.1.0' or not isinstance(document.get('runs'), list):
        raise ReportError('Not a SARIF 2.1.0 log')
    out = []
    for run_index, run in enumerate(document['runs']):
        if not isinstance(run, dict):
            raise ReportError('SARIF run must be an object')
        tool_name = ((run.get('tool') or {}).get('driver') or {}).get('name') or 'unknown'
        revision = None
        for vcp in run.get('versionControlProvenance') or []:
            if isinstance(vcp, dict) and isinstance(vcp.get('revisionId'), str):
                revision = vcp['revisionId']
        by_id, by_index = _rule_lookup(run)
        for result_index, result in enumerate(run.get('results') or []):
            if not isinstance(result, dict):
                raise ReportError('SARIF result must be an object')
            if result.get('suppressions') or result.get('baselineState') == 'absent':
                continue
            rule = _sarif_rule(result, by_id, by_index)
            props = rule.get('properties') if isinstance(rule.get('properties'), dict) else {}
            result_props = result.get('properties') if isinstance(result.get('properties'), dict) else {}
            rule_id = result.get('ruleId') or rule.get('id')
            tags = list(props.get('tags') or []) + list(result_props.get('tags') or [])
            level = result.get('level') or (rule.get('defaultConfiguration') or {}).get('level') or 'warning'
            severity = (severity_from_score(result_props.get('security-severity'))
                        or severity_from_score(props.get('security-severity'))
                        or LEVEL_SEVERITY.get(level, 'unknown'))
            location = ((result.get('locations') or [{}])[0] or {}).get('physicalLocation') or {}
            path = normalize_path((location.get('artifactLocation') or {}).get('uri'))
            region = location.get('region') or {}
            message = (result.get('message') or {}).get('text') or ''
            short = (rule.get('shortDescription') or {}).get('text') or rule.get('name') or rule_id or ''
            texts = [rule_id or '', message, short] + [t for t in tags if isinstance(t, str)]
            alert_number = result_props.get('github/alertNumber')
            if type(alert_number) is int and alert_number > 0:
                obs_provider, provider_id = 'github-code-scanning', str(alert_number)
            else:
                fingerprints = result.get('partialFingerprints') or {}
                stable = fingerprints.get('primaryLocationLineHash') or result.get('guid') or result.get('correlationGuid')
                obs_provider = provider
                provider_id = (f'{tool_name}:{stable}' if isinstance(stable, str) and stable
                               else f'{tool_name}:run{run_index}-result{result_index}')
                provider_id = re.sub(r'[^A-Za-z0-9_.:/#-]', '-', provider_id)[:128]
            package = None
            match = TRIVY_PACKAGE.search(message)
            ecosystem = _package_ecosystem(path)
            if match and ecosystem and schema.PACKAGE.fullmatch(match.group(1)):
                version = match.group(2) if schema.VERSION.fullmatch(match.group(2)) else None
                fixed = (match.group(3) or '').split(',')[0].strip() or None
                package = {'ecosystem': ecosystem, 'name': match.group(1), 'versions': [version] if version else [],
                           'manifest': path, 'fixedVersion': fixed if fixed and schema.VERSION.fullmatch(fixed) else None,
                           'vulnerableRange': None, 'scope': 'unknown', 'relationship': 'unknown'}
            out.append(observation(
                provider=obs_provider, providerId=provider_id, tool=tool_name, ruleId=rule_id,
                url=alert_html_url(result_props.get('github/alertUrl')),
                revision=revision, title=short, message=message, severity=severity,
                cwe=cwe_from_tags(tags), cve=_ids(schema.CVE, texts), ghsa=_ghsa(texts),
                path=None if package else path,
                lines=[] if package else _line_range(region.get('startLine'), region.get('endLine')),
                package=package))
            if len(out) > MAX_OBSERVATIONS:
                raise ReportError('Too many SARIF results')
    return out


def parse_code_scanning_alerts(alerts):
    """Observations from GET /repos/{owner}/{repo}/code-scanning/alerts (open alerts only)."""
    if not isinstance(alerts, list):
        raise ReportError('Code scanning alerts must be a JSON array')
    out = []
    for alert in alerts:
        if not isinstance(alert, dict) or type(alert.get('number')) is not int:
            raise ReportError('Malformed code scanning alert')
        if alert.get('state') != 'open':
            continue
        rule = alert.get('rule') or {}
        instance = alert.get('most_recent_instance') or {}
        location = instance.get('location') or {}
        severity = (rule.get('security_severity_level') or
                    LEVEL_SEVERITY.get(rule.get('severity'), 'unknown'))
        tags = rule.get('tags') or []
        message = (instance.get('message') or {}).get('text') or ''
        texts = [rule.get('id') or '', message] + [t for t in tags if isinstance(t, str)]
        out.append(observation(
            provider='github-code-scanning', providerId=str(alert['number']),
            tool=(alert.get('tool') or {}).get('name') or 'unknown', ruleId=rule.get('id'),
            url=alert.get('html_url'), revision=instance.get('commit_sha'),
            title=rule.get('description') or rule.get('name') or '', message=message, severity=severity,
            cwe=cwe_from_tags(tags), cve=_ids(schema.CVE, texts), ghsa=_ghsa(texts),
            path=normalize_path(location.get('path')),
            lines=_line_range(location.get('start_line'), location.get('end_line'))))
        if len(out) > MAX_OBSERVATIONS:
            raise ReportError('Too many alerts')
    return out


def parse_dependabot_alerts(alerts):
    """Observations from GET /repos/{owner}/{repo}/dependabot/alerts (open alerts only)."""
    if not isinstance(alerts, list):
        raise ReportError('Dependabot alerts must be a JSON array')
    out = []
    for alert in alerts:
        if not isinstance(alert, dict) or type(alert.get('number')) is not int:
            raise ReportError('Malformed Dependabot alert')
        if alert.get('state') != 'open':
            continue
        dependency = alert.get('dependency') or {}
        package = dependency.get('package') or {}
        advisory = alert.get('security_advisory') or {}
        vulnerability = alert.get('security_vulnerability') or {}
        name = package.get('name')
        ecosystem = (package.get('ecosystem') or '').lower()
        if not isinstance(name, str) or not schema.PACKAGE.fullmatch(name) or not schema.ECOSYSTEM.fullmatch(ecosystem):
            raise ReportError('Dependabot alert has an invalid package')
        version = dependency.get('version_requirement')
        version = version.lstrip('= ') if isinstance(version, str) else None
        fixed = (vulnerability.get('first_patched_version') or {}).get('identifier')
        vrange = vulnerability.get('vulnerable_version_range')
        identifiers = [i.get('value') for i in advisory.get('identifiers') or [] if isinstance(i, dict)]
        texts = [advisory.get('cve_id') or '', advisory.get('ghsa_id') or ''] + [i for i in identifiers if isinstance(i, str)]
        cwes = sorted({f'CWE-{int(c["cwe_id"][4:])}' for c in advisory.get('cwes') or []
                       if isinstance(c, dict) and isinstance(c.get('cwe_id'), str)
                       and re.fullmatch(r'CWE-[0-9]{1,6}', c['cwe_id']) and int(c['cwe_id'][4:]) > 0})
        out.append(observation(
            provider='dependabot', providerId=str(alert['number']), tool='dependabot', url=alert.get('html_url'),
            ruleId=advisory.get('ghsa_id'), title=advisory.get('summary') or '', message=advisory.get('summary') or '',
            severity=ADVISORY_SEVERITY.get(vulnerability.get('severity') or advisory.get('severity'), 'unknown'),
            cwe=cwes, cve=_ids(schema.CVE, texts), ghsa=_ghsa(texts),
            package={'ecosystem': ecosystem, 'name': name,
                     'versions': [version] if version and schema.VERSION.fullmatch(version) else [],
                     'manifest': normalize_path(dependency.get('manifest_path')),
                     'fixedVersion': fixed if isinstance(fixed, str) and schema.VERSION.fullmatch(fixed) else None,
                     'vulnerableRange': vrange if isinstance(vrange, str) and schema.VERSION_RANGE.fullmatch(vrange) else None,
                     'scope': dependency.get('scope') if dependency.get('scope') in schema.SCOPES else 'unknown',
                     'relationship': (dependency.get('relationship')
                                      if dependency.get('relationship') in schema.RELATIONSHIPS else 'unknown')}))
        if len(out) > MAX_OBSERVATIONS:
            raise ReportError('Too many alerts')
    return out


# ---------------------------------------------------------------- CSAF 2.0

CSAF_CATEGORIES = ('csaf_vex', 'csaf_security_advisory')
CSAF_AFFECTED = ('known_affected', 'first_affected', 'last_affected')
CSAF_FIXED = ('first_fixed', 'fixed', 'recommended')
CSAF_STATUSES = CSAF_AFFECTED + CSAF_FIXED + ('known_not_affected', 'under_investigation')
CSAF_SEVERITY = {'CRITICAL': 'critical', 'HIGH': 'high', 'MEDIUM': 'medium', 'LOW': 'low', 'NONE': 'note'}
# Red Hat states its own impact rating as a threat of category "impact".
CSAF_IMPACT = {'critical': 'critical', 'important': 'high', 'moderate': 'medium', 'low': 'low'}
MAX_CSAF_PRODUCTS = 20_000
MAX_CSAF_DEPTH = 30
MAX_CSAF_LIST = 20_000
MAVEN_PURL = re.compile(r'(?i:pkg:maven)/([^/@?#]{1,200})/([^/@?#]{1,200})@([^/?#]{1,128})(?:\?[^#]{0,512})?(?:#.{0,256})?')
MAVEN_COORDINATE = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}')
# The only free-text fix statement accepted, and only when it names exactly one version.
FIX_STATEMENT = re.compile(r'(?i)\b(?:fixed in|upgrade to|update to)\s+(?:version\s+)?v?([0-9][0-9A-Za-z.+_~-]{0,63})')


def maven_purl(purl):
    """(group:artifact, version) from pkg:maven/group/artifact@version, or None."""
    match = MAVEN_PURL.fullmatch(purl) if isinstance(purl, str) and len(purl) <= 1024 else None
    if not match:
        return None
    group, artifact, version = (urllib.parse.unquote(g) for g in match.groups())
    if not (MAVEN_COORDINATE.fullmatch(group) and MAVEN_COORDINATE.fullmatch(artifact)
            and schema.VERSION.fullmatch(version)):
        return None
    return f'{group}:{artifact}', version


def _csaf_id(value):
    return value if isinstance(value, str) and 0 < len(value) <= 256 else None


def _csaf_list(value, where):
    if value is None:
        return []
    if not isinstance(value, list) or len(value) > MAX_CSAF_LIST:
        raise ReportError(f'CSAF {where} must be a bounded list')
    return value


def _csaf_product_tree(tree):
    """Products by id (name and purl), relationships (component, parent) by combined id, groups."""
    if not isinstance(tree, dict):
        raise ReportError('CSAF document has no product_tree')
    products, relations, groups = {}, {}, {}

    def add(product):
        if not isinstance(product, dict) or not _csaf_id(product.get('product_id')):
            return None
        if len(products) >= MAX_CSAF_PRODUCTS:
            raise ReportError('CSAF product tree exceeds the product bound')
        helper = product.get('product_identification_helper')
        purl = helper.get('purl') if isinstance(helper, dict) else None
        products.setdefault(product['product_id'], {'purl': purl if isinstance(purl, str) else None})
        return product['product_id']

    stack = [(branch, 1) for branch in _csaf_list(tree.get('branches'), 'branches')]
    seen = 0
    while stack:
        branch, depth = stack.pop()
        seen += 1
        if not isinstance(branch, dict) or depth > MAX_CSAF_DEPTH or seen > MAX_CSAF_PRODUCTS:
            raise ReportError('CSAF branches are malformed or exceed a bound')
        add(branch.get('product'))
        stack.extend((child, depth + 1) for child in _csaf_list(branch.get('branches'), 'branches'))
    for product in _csaf_list(tree.get('full_product_names'), 'full_product_names'):
        add(product)
    for relation in _csaf_list(tree.get('relationships'), 'relationships'):
        if not isinstance(relation, dict):
            raise ReportError('CSAF relationship must be an object')
        combined = add(relation.get('full_product_name'))
        component, parent = _csaf_id(relation.get('product_reference')), _csaf_id(relation.get('relates_to_product_reference'))
        if combined and component:
            relations[combined] = (component, parent)
    for group in _csaf_list(tree.get('product_groups'), 'product_groups'):
        if isinstance(group, dict) and _csaf_id(group.get('group_id')):
            groups[group['group_id']] = {p for p in _csaf_list(group.get('product_ids'), 'product_ids') if _csaf_id(p)}
    return products, relations, groups


def _csaf_package(product_id, products, relations):
    """(group:artifact, version, parent product id) of a product, or None when it is no Maven package.

    A relationship product ("component X of product Y") resolves to the
    component's purl and its parent; a plain product to its own purl."""
    component, parent = relations.get(product_id, (product_id, None))
    for candidate in (component, product_id):
        coordinates = maven_purl((products.get(candidate) or {}).get('purl'))
        if coordinates:
            return coordinates[0], coordinates[1], parent
    return None


def _csaf_manifest(parent, products, index):
    """The pom.xml of the repository module the parent product is: its Maven artifactId must name
    exactly one indexed module directory that holds a pom.xml. Without an index, None.

    ROOT_CANDIDATE when the product names no module directory (no parent product, or a parent
    whose artifactId matches none): the document-level rule (_csaf_root_manifests) decides
    whether that is the root pom.xml."""
    if not index:
        return None
    coordinates = maven_purl((products.get(parent) or {}).get('purl')) if parent else None
    matches = index['_pomModules'].get(coordinates[0].split(':', 1)[1], []) if coordinates else []
    if len(matches) == 1:
        return f'{matches[0]}/pom.xml'
    return ROOT_CANDIDATE if not matches else None


ROOT_CANDIDATE = object()  # marker: the product names no module directory
PROJECT_SCHEMA = 'ai-sdlc.project/v1'
# Build files that can resolve a Maven package: with any of them besides the root pom.xml, the
# root pom.xml is one candidate among several.
MAVEN_BUILD_FILES = ('pom.xml', 'build.gradle', 'build.gradle.kts')


def _declares_single_root_module(project, repository):
    """Whether the project contract (ai-sdlc.project/v1) for this repository declares exactly one
    Maven module, the repository root: tekton.modules has the single key ".". The contract must name
    the repository explicitly and exactly as the index does; a missing name proves nothing."""
    if not isinstance(project, dict) or project.get('version') != PROJECT_SCHEMA:
        return False
    named = project.get('repository')
    if not (isinstance(named, str) and isinstance(repository, str) and schema.REPOSITORY.fullmatch(named)
            and named == repository):
        return False
    tekton = project.get('tekton')
    modules = tekton.get('modules') if isinstance(tekton, dict) else None
    return isinstance(modules, dict) and list(modules) == ['.']


def _module_dirs(paths):
    """vuln_fetch._modules: vendor directories are excluded by whole path component."""
    return {p.rsplit('/', 1)[0] for p in paths
            if '/' in p and p.rsplit('/', 1)[1] in MODULE_MARKERS
            and not any(part in VENDOR_DIRECTORIES for part in p.split('/')[:-1])}


# vuln_fetch.MODULE_MARKERS and VENDOR_DIRECTORIES (not imported: the parsers depend on vuln_schema only).
VENDOR_DIRECTORIES = ('node_modules',)
MODULE_MARKERS = ('pom.xml', 'package.json', 'build.gradle', 'build.gradle.kts', 'go.mod', 'pyproject.toml',
                  'setup.py', 'Cargo.toml', 'Gemfile')


def _root_pom_refusal(index, project):
    """None when the root pom.xml is provably the repository's only Maven manifest candidate, else
    why not (counts only: no repository path reaches the log).

    Inference from absence needs complete evidence: the index must record an untruncated tree with
    no unindexed entries (vuln_fetch.build_index), and every path must be in the path grammar. Every
    derived fact is recomputed here from the paths; no cache or module list of the index is used.
    Then the root pom.xml must be the only Maven build file, and either no other module of any kind
    exists, or the project contract for this repository declares the root as its single Maven module."""
    paths = index.get('paths')
    if index.get('truncated') is not False:
        return 'the repository index does not prove it is complete (truncated or unrecorded tree)'
    unindexed = index.get('unindexed')
    if type(unindexed) is not int or unindexed != 0:
        return ('the repository index does not prove it lists every file '
                + (f'({unindexed} tree entries could not be indexed)' if type(unindexed) is int and unindexed > 0
                   else '(no count of unindexed entries)'))
    if not isinstance(paths, list) or not all(isinstance(p, str) and schema.PATH.fullmatch(p) for p in paths):
        return 'the repository index holds paths outside the path grammar'
    paths = set(paths)
    if 'pom.xml' not in paths:
        return 'the repository has no pom.xml at its root'
    others = sum(1 for p in paths if p != 'pom.xml' and p.rsplit('/', 1)[-1] in MAVEN_BUILD_FILES)
    if others:
        return f'the repository has {others} other Maven build file(s) besides the root pom.xml'
    modules = _module_dirs(paths)
    if modules and not _declares_single_root_module(project, index.get('repository')):
        return (f'the repository has {len(modules)} other module(s) and no project contract naming this repository '
                'declares the root as its single Maven module (tekton.modules ".")')
    return None


def _csaf_parent_key(parent, products):
    """The identity of a parent product: its Maven group:artifact (any version), else its id."""
    if parent is None:
        return None
    coordinates = maven_purl((products.get(parent) or {}).get('purl'))
    return coordinates[0] if coordinates else ('product', parent)


def _csaf_root_manifests(candidates, products, index, warnings):
    """Resolve ROOT_CANDIDATE manifests: the root pom.xml when it is the repository's only Maven
    manifest candidate (_root_pom_refusal) and the document names at most one parent product that
    matches no module directory; otherwise the manifest stays unknown, with one warning.
    candidates: [(package, parent)]."""
    if not candidates:
        return
    refusal = index['_rootRefusal']
    parents = {_csaf_parent_key(parent, products) for _, parent in candidates} - {None}
    if refusal is None and len(parents) > 1:
        refusal = (f'the report names {len(parents)} parent products that match no module directory, '
                   'so they cannot all be the root pom.xml')
    for package, _ in candidates:
        package['manifest'] = 'pom.xml' if refusal is None else None
    if refusal is not None and warnings is not None:
        warnings.append(f'CSAF: {len(candidates)} affected product(s) name no module directory and {refusal}; '
                        'their manifest is unknown and their findings stay unarmed')


def _prepare_pom_index(index, project=None):
    """Module directories that hold a pom.xml, by directory name, and whether the root pom.xml is
    the only manifest candidate: computed once per document."""
    if not index:
        return None
    paths = set(index['paths'])  # never a cache carried by the index
    modules = {}
    for module in sorted(_module_dirs(paths)):
        if f'{module}/pom.xml' in paths:
            modules.setdefault(module.rsplit('/', 1)[-1], []).append(module)
    return {'_pomModules': modules, '_rootRefusal': _root_pom_refusal(index, project)}


MAX_CSAF_REFERENCES = 200_000


def _csaf_vulnerability_index(vulnerability, status, products, relations, groups, budget):
    """Everything per product that one vulnerability states, built once: product-id sets are
    expanded a single time per entry, so the per-product lookups that follow are dictionary reads,
    never a scan of every score or remediation. `budget` is one list shared by the whole document:
    every product reference and every group member is charged before it is visited."""

    def charge(count):
        budget[0] -= count
        if budget[0] < 0:
            raise ReportError('CSAF vulnerability references exceed the bound')

    def ids(entry, key):
        listed = _csaf_list(entry.get(key), key)
        charge(len(listed))
        found = {p for p in listed if _csaf_id(p)}
        if key == 'product_ids':
            listed_groups = _csaf_list(entry.get('group_ids'), 'group_ids')
            charge(len(listed_groups))
            names = {g for g in listed_groups if _csaf_id(g)}
            for group in names:
                members = groups.get(group, set())
                charge(len(members))
                found |= members
        return found

    scores, impacts, impacts_all, fixes = {}, {}, [], {}
    for score in _csaf_list(vulnerability.get('scores'), 'scores'):
        if not isinstance(score, dict):
            continue
        v3 = score.get('cvss_v3') if isinstance(score.get('cvss_v3'), dict) else {}
        v2 = score.get('cvss_v2') if isinstance(score.get('cvss_v2'), dict) else {}
        base = v3.get('baseSeverity') if isinstance(v3.get('baseSeverity'), str) else None
        level = (CSAF_SEVERITY.get(base) or severity_from_score(v3.get('baseScore'))
                 or severity_from_score(v2.get('baseScore')))
        for product in ids(score, 'products'):
            if level:
                scores.setdefault(product, []).append(level)
    for threat in _csaf_list(vulnerability.get('threats'), 'threats'):
        if not (isinstance(threat, dict) and threat.get('category') == 'impact' and isinstance(threat.get('details'), str)):
            continue
        impact = CSAF_IMPACT.get(threat['details'].strip().lower())
        if not threat.get('product_ids') and not threat.get('group_ids'):
            if impact:
                impacts_all.append(impact)
            continue
        for product in ids(threat, 'product_ids'):
            if impact:
                impacts.setdefault(product, []).append(impact)
    for remediation in _csaf_list(vulnerability.get('remediations'), 'remediations'):
        if (isinstance(remediation, dict) and remediation.get('category') == 'vendor_fix'
                and isinstance(remediation.get('details'), str)):
            for product in ids(remediation, 'product_ids'):
                fixes.setdefault(product, []).append(remediation['details'][:2000])
    # Released fixed versions per package: sorted Maven keys, by parent and for products without one.
    key = functools.cmp_to_key(schema.maven_compare)
    by_parent, without_parent, by_name = {}, {}, {}
    for status_key in CSAF_FIXED:
        for other in status.get(status_key, ()):
            fixed = _csaf_package(other, products, relations)
            if not fixed or not schema.maven_release(fixed[1]):
                continue
            name, version, parent = fixed
            by_name.setdefault(name, set()).add(version)
            (by_parent.setdefault((name, parent), set()) if parent else without_parent.setdefault(name, set())).add(version)
    ordered = lambda versions: sorted(((key(v), v) for v in versions), key=lambda pair: pair[0])
    return {'scores': scores, 'impacts': impacts, 'impactsAll': impacts_all, 'fixes': fixes,
            'byParent': {k: ordered(v) for k, v in by_parent.items()},
            'withoutParent': {k: ordered(v) for k, v in without_parent.items()},
            'byName': {k: ordered(v) for k, v in by_name.items()}}


def _csaf_severity(facts, product_id, document):
    """The highest CVSS v3 (else v2) severity scored for the product; else its impact threat; else
    the document's aggregate severity."""
    if facts['scores'].get(product_id):
        return schema.severity_max(facts['scores'][product_id])
    impacts = facts['impacts'].get(product_id, []) + facts['impactsAll']
    if impacts:
        return schema.severity_max(impacts)
    aggregate = (document.get('aggregate_severity') or {}).get('text') if isinstance(document.get('aggregate_severity'), dict) else None
    return CSAF_IMPACT.get(aggregate.strip().lower(), 'unknown') if isinstance(aggregate, str) else 'unknown'


def _first_above(ordered, installed):
    """The lowest version above the installed one in a sorted list of (Maven key, version)."""
    position = bisect.bisect_right(_Keys(ordered), functools.cmp_to_key(schema.maven_compare)(installed))
    return ordered[position][1] if position < len(ordered) else None


class _Keys:
    """A read-only key view of a sorted (key, version) list, so bisect needs no copy."""

    def __init__(self, ordered):
        self.ordered = ordered

    def __len__(self):
        return len(self.ordered)

    def __getitem__(self, position):
        return self.ordered[position][0]


def _csaf_fixed_version(facts, product_id, package):
    """The lowest released fixed version above the installed one: from fixed, first_fixed and
    recommended products of the same package (and parent, when both state one), else from a
    vendor_fix remediation for the product that names exactly one such version. Snapshots and
    pre-releases (alpha, beta, milestone, RC, CR) are never chosen."""
    name, installed, parent = package
    if parent:
        options = [_first_above(facts['byParent'].get((name, parent), []), installed),
                   _first_above(facts['withoutParent'].get(name, []), installed)]
    else:
        options = [_first_above(facts['byName'].get(name, []), installed)]
    candidates = {v for v in options if v}
    if not candidates:
        for details in facts['fixes'].get(product_id, []):
            stated = {v.rstrip('.') for v in FIX_STATEMENT.findall(details)}
            stated = {v for v in stated if schema.VERSION.fullmatch(v) and schema.maven_compare(v, installed) > 0}
            released = {v for v in stated if schema.maven_release(v)}
            if len(stated) == 1 and released:
                candidates |= released
    return min(candidates, key=functools.cmp_to_key(schema.maven_compare)) if candidates else None


def parse_csaf_vex(document, *, provider='lightwell', index=None, project=None, warnings=None):
    """Maven dependency observations from one CSAF 2.0 VEX or security advisory document.

    Each product with status known_affected, first_affected or last_affected
    whose package is a Maven purl (directly or as the component of a
    relationship) is one observation. known_not_affected and
    under_investigation products are not findings; fixed, first_fixed and
    recommended products only supply the fixed version. With a repository
    index, the parent product's artifactId locates the module's pom.xml. A
    product that names no module directory maps to the root pom.xml only when
    that is the repository's single Maven manifest (a root-only repository, or
    one whose project contract declares the root as its single Maven module)
    and the report names at most one such parent product. Every other case
    leaves the manifest unknown and appends a reason to warnings (a list)."""
    if not isinstance(document, dict) or not isinstance(document.get('document'), dict):
        raise ReportError('Not a CSAF document')
    meta = document['document']
    if meta.get('csaf_version') != '2.0' or meta.get('category') not in CSAF_CATEGORIES:
        raise ReportError('Only CSAF 2.0 VEX and security advisory documents are supported')
    tracking = meta.get('tracking') if isinstance(meta.get('tracking'), dict) else {}
    tracking_raw = str(tracking.get('id') or '')[:1000]
    tracking_id = re.sub(r'[^A-Za-z0-9_.:-]', '-', tracking_raw)[:48].strip('-.:') or 'csaf'
    if not tracking_id[0].isalnum():
        tracking_id = 'csaf-' + tracking_id
    products, relations, groups = _csaf_product_tree(document.get('product_tree'))
    index = _prepare_pom_index(index, project)
    roots = []  # (package, parent) of products that name no module directory
    budget = [MAX_CSAF_REFERENCES]  # product references across the whole document
    out = []
    for position, vulnerability in enumerate(_csaf_list(document.get('vulnerabilities'), 'vulnerabilities')):
        if not isinstance(vulnerability, dict):
            raise ReportError('CSAF vulnerability must be an object')
        raw_status = vulnerability.get('product_status')
        raw_status = {} if raw_status is None else raw_status
        if not isinstance(raw_status, dict):
            raise ReportError('CSAF product_status must be an object')
        status = {key: {p for p in _csaf_list(raw_status.get(key), key) if _csaf_id(p)} for key in CSAF_STATUSES}
        affected = set().union(*(status[k] for k in CSAF_AFFECTED))
        contradicted = affected & (status['known_not_affected'] | status['fixed'] | status['first_fixed'])
        if contradicted:
            raise ReportError('CSAF product is both affected and not affected or fixed')
        cve = vulnerability.get('cve') if isinstance(vulnerability.get('cve'), str) and schema.CVE.fullmatch(vulnerability['cve']) else None
        cwe_entries = [vulnerability.get('cwe')] + _csaf_list(vulnerability.get('cwes'), 'cwes')
        cwes = sorted({f'CWE-{int(c["id"][4:])}' for c in cwe_entries if isinstance(c, dict) and isinstance(c.get('id'), str)
                       and re.fullmatch(r'CWE-[0-9]{1,6}', c['id']) and int(c['id'][4:]) > 0})
        id_texts = [i.get('text') for i in _csaf_list(vulnerability.get('ids'), 'ids') if isinstance(i, dict)]
        notes = [n for n in _csaf_list(vulnerability.get('notes'), 'notes') if isinstance(n, dict)]
        message = next((n.get('text') for n in notes if n.get('category') in ('description', 'summary')
                        and isinstance(n.get('text'), str)), '')
        title = vulnerability.get('title') if isinstance(vulnerability.get('title'), str) else (cve or '')
        facts = _csaf_vulnerability_index(vulnerability, status, products, relations, groups, budget)
        for product_id in sorted(affected):
            package = _csaf_package(product_id, products, relations)
            if package is None:
                continue  # not a Maven package: other purl types are not mapped yet
            name, version, parent = package
            label = cve or f'vulnerability-{position + 1}'
            raw_id = f'{tracking_raw}:{label}:{product_id}'  # the full original identity
            provider_id = re.sub(r'[^A-Za-z0-9_.:/#-]', '-', f'{tracking_id}:{label}:{product_id}')
            if provider_id != raw_id or len(provider_id) > 128:
                # Keep distinct product ids distinct after normalization (a+b and a?b) and bounded.
                provider_id = provider_id[:110] + ':' + hashlib.sha256(raw_id.encode()).hexdigest()[:16]
            manifest = _csaf_manifest(parent, products, index)
            out.append(observation(
                provider=provider, providerId=provider_id, tool='csaf-vex', ruleId=cve, title=title, message=message,
                severity=_csaf_severity(facts, product_id, meta),
                cwe=cwes, cve=[cve] if cve else [], ghsa=_ghsa(id_texts),
                package={'ecosystem': 'maven', 'name': name, 'versions': [version],
                         'manifest': None if manifest is ROOT_CANDIDATE else manifest,
                         'fixedVersion': _csaf_fixed_version(facts, product_id, package),
                         'vulnerableRange': None, 'scope': 'unknown', 'relationship': 'unknown'}))
            if manifest is ROOT_CANDIDATE:
                roots.append((out[-1]['package'], parent))
            if len(out) > MAX_OBSERVATIONS:
                raise ReportError('Too many CSAF product statuses')
    _csaf_root_manifests(roots, products, index, warnings)
    return out


def document_observation(name, text):
    """An unparsed report: bounded text for the generative triage stage only."""
    safe_name = re.sub(r'[^A-Za-z0-9_.-]', '-', name)[:96] or 'report'
    if not isinstance(text, str):
        raise ReportError('Report text must be a string')
    truncated = len(text) > MAX_DOCUMENT_CHARS
    return observation(provider='file', providerId=safe_name, tool='unknown', kind='document',
                       title=f'Unparsed report {safe_name}', message='truncated' if truncated else '',
                       text=text[:MAX_DOCUMENT_CHARS])


# Each parser receives the content, the envelope's provider, the optional repository index and the
# context: the optional project contract and a list that collects warnings.
# SARIF results without an alert number are provider "sarif" whoever fetched them.
PARSERS = {
    'sarif': lambda data, provider, index, context: parse_sarif(data, provider='sarif'),
    'github-code-scanning-alerts': lambda data, provider, index, context: parse_code_scanning_alerts(data),
    'dependabot-alerts': lambda data, provider, index, context: parse_dependabot_alerts(data),
    # From a plain report file, CSAF observations are parsed as another provider so that _as_file
    # re-namespaces them under the report name; they end up provider "file" all the same.
    'csaf-vex': lambda data, provider, index, context: parse_csaf_vex(
        data, provider='lightwell' if provider == 'file' else provider, index=index,
        project=context.get('project'), warnings=context.get('warnings')),
}


def detect_format(data):
    """Recognize a known format from content alone."""
    if isinstance(data, dict) and data.get('version') == '2.1.0' and isinstance(data.get('runs'), list):
        return 'sarif'
    if (isinstance(data, dict) and isinstance(data.get('document'), dict)
            and data['document'].get('csaf_version') == '2.0' and data['document'].get('category') in CSAF_CATEGORIES):
        return 'csaf-vex'
    if isinstance(data, list) and data and all(isinstance(a, dict) for a in data[:5]):
        first = data[0]
        if 'security_advisory' in first and 'dependency' in first:
            return 'dependabot-alerts'
        if 'rule' in first and 'most_recent_instance' in first:
            return 'github-code-scanning-alerts'
    return None


def _parse_content(fmt, data, name, provider, index, context):
    if fmt == 'text':
        if isinstance(data, str):
            try:
                parsed = json.loads(data)
            except ValueError:
                parsed = None
            detected = detect_format(parsed)
            if detected:
                return PARSERS[detected](parsed, provider, index, context)
        return [document_observation(name, data if isinstance(data, str) else json.dumps(data))]
    if fmt == 'json':
        detected = detect_format(data)
        if detected:
            return PARSERS[detected](data, provider, index, context)
        return [document_observation(name, json.dumps(data, sort_keys=True)[:MAX_DOCUMENT_CHARS + 1])]
    return PARSERS[fmt](data, provider, index, context)


def _as_file(obs, name):
    """A report file can carry any content, including a copy of GitHub's alert formats. Its
    observations stay provider "file": they cannot claim a real alert number or link."""
    if obs['provider'] == 'file':
        return obs
    obs = dict(obs, provider='file', url=None)
    combined = re.sub(r'[^A-Za-z0-9_.:/#-]', '-', f'{name}#{obs["providerId"]}')
    if len(combined) > 128:
        # Keep a digest of the full identity so long ids that differ only at the end stay distinct.
        combined = combined[:110] + ':' + hashlib.sha256(combined.encode()).hexdigest()[:16]
    obs['providerId'] = combined
    obs['id'] = f'file:{obs["providerId"]}'
    return obs


def parse_envelope(envelope, index=None, project=None, warnings=None):
    """Observations from one fetch artifact (see vuln_fetch.envelope).

    The repository index is optional; formats that do not state a manifest
    path (CSAF) use it to locate the module's manifest, and the optional
    project contract to recognize a single root module. Reasons a manifest
    stays unknown are appended to warnings (a list) when given."""
    if not isinstance(envelope, dict) or envelope.get('schema') != 'ai-sdlc.vulnerability-report/v1':
        raise ReportError('Not a vulnerability report envelope')
    provider, fmt, data = envelope.get('provider'), envelope.get('format'), envelope.get('data')
    name = re.sub(r'[^A-Za-z0-9_.-]', '-', str(envelope.get('name') or 'report'))[:96]
    if fmt not in ENVELOPE_FORMATS.get(provider, ()):
        raise ReportError(f'Format {fmt!r} is not accepted from provider {provider!r}')
    observations = _parse_content(fmt, data, name, provider, index, {'project': project, 'warnings': warnings})
    if provider == 'file':
        return [_as_file(o, name) for o in observations]
    foreign = [o for o in observations if o['provider'] != provider]
    if foreign:
        raise ReportError(f'Report from {provider} holds results of another provider')
    return observations


def merge_observations(groups):
    """Concatenate observation lists, keeping the first of identical ids.

    The code scanning alerts API and the same analysis's SARIF describe the
    same alert; both carry provider github-code-scanning and the alert
    number, so the alert is kept once."""
    seen, out = set(), []
    for group in groups:
        for item in group:
            if item['id'] not in seen:
                seen.add(item['id'])
                out.append(item)
    return out
