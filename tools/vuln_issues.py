"""Deterministic issue rendering, policy and de-duplication.

Each canonical finding, or a bounded group of dependency findings of one
manifest, becomes one issue in AI-SDLC's issue format
(spec/definition-of-ready.md): a conventional title, a short description,
context, `## Acceptance criteria` with test-verifiable bullets, and the
provider references. One hidden marker per finding,

    <!-- ai-sdlc-finding: <fingerprint> -->

lets a re-run recognize every finding already filed (open or closed), so it
never files it twice.

Only report-stated facts and fixed templates reach an issue. Model free
text never does: the issue is the next agent's task input.

The trigger label is applied only by policy. Everything else is left for
human triage with a different label. Lockfile dependency updates are handed to
the deterministic lockfile-update Tekton pipeline, not to generation. A
manifest-only upgrade (a Maven pom.xml) of one parsed package with a known
fixed version can be armed for generation when the policy's
dependencyTrigger enables it; it is off by default.
"""
import copy
import fnmatch
import json
import posixpath
import re

import vuln_schema as schema

POLICY_SCHEMA = 'ai-sdlc.vulnerability-intake-policy/v1'
PLAN_SCHEMA = 'ai-sdlc.vulnerability-issue-plan/v1'
MARKER = re.compile(r'<!-- ai-sdlc-finding: ([0-9a-f]{64}) -->')
LABEL = re.compile(r'[^,\n\r]{1,50}')
MAX_BODY = 60_000

DEFAULT_POLICY = {
    'schema': POLICY_SCHEMA,
    # Findings below this severity are recorded in the triage artifact but not filed.
    'minSeverity': 'medium',
    'triggerLabel': 'ai-sdlc:shadow',
    'trigger': {'minSeverity': 'high', 'fixTypes': ['code-change'], 'dispositions': ['actionable'],
                # provider/tool pairs whose rule metadata is trusted enough to arm a finding.
                # Report files never arm unless a pair such as "file/Trivy" is listed here.
                'allowedSources': ['github-code-scanning/CodeQL'],
                'minConfidence': 0.7, 'requirePathExists': True},
    # Arming of manifest-only dependency upgrades (off by default). Only deterministic findings
    # parsed from a report, with one installed version, a fixed version above it, and a manifest
    # that exists in the indexed commit, from allowed provider/tool pairs (e.g. "lightwell/csaf-vex").
    # Disposition and confidence follow trigger.dispositions and trigger.minConfidence.
    'dependencyTrigger': {'enabled': False, 'minSeverity': 'high', 'ecosystems': ['maven'], 'allowedSources': []},
    'labels': {'base': ['security', 'vulnerability-intake'], 'triage': 'needs-triage',
               'dependency': 'dependency-update'},
    # The npm lockfile-update task accepts at most 16 packages per run.
    'dependencyGroupSize': 16,
    'maxIssuesPerRun': 25,
    # The account that files the intake's issues. Only its issues are trusted to carry
    # de-duplication markers; anyone else could suppress a finding by pasting a marker.
    'intakeLogin': None,
}

LOCK_UPDATE = {'npm': {'pipeline': 'ai-sdlc-npm-lock-update', 'lockfiles': ('package-lock.json', 'npm-shrinkwrap.json')}}
# Ecosystems whose upgrade is an edit of the manifest itself (no lockfile), so generation can make it.
MANIFEST_UPGRADE = {'maven': 'pom.xml'}
# Regression tests for well-known advisories: (advisory, package) -> a test-verifiable statement of a
# behaviour that the vulnerable version has and the fixed version does not. Fixed text, never provider text.
REGRESSION_TESTS = {
    ('CVE-2022-42889', 'org.apache.commons:commons-text'):
        'asserts that `org.apache.commons.text.StringSubstitutor.createInterpolator().replace("${script:javascript:1+1}")` '
        'returns `${script:javascript:1+1}` unchanged without throwing (with the vulnerable version the `script` '
        'lookup is enabled by default, so the call evaluates or fails instead of staying literal)',
}


def maven_handoff(manifest, module):
    """How a Maven upgrade is applied: prefer the platform BOM's managed version over a pin."""
    return [
        f'This is a Maven dependency upgrade in {_code(manifest)}. If the module pins an explicit version below the '
        'fixed version and an imported platform BOM (for example the Quarkus BOM) already manages the fixed version '
        'or later, remove the explicit version so the BOM-managed version applies; otherwise change the literal '
        '`<version>` of the existing dependency declaration to the fixed version or later. Verification accepts '
        'only these version-only changes: adding a dependency or `<dependencyManagement>` entry, or changing a '
        'plugin or parent, is refused as a harness change. Make the upgrade with a literal `<version>`: this '
        'issue changes no property. Add a regression test in '
        f'{_code(module + "/src/test/")} that fails with the vulnerable version and passes with the fixed one. '
        'No other behavior change.',
    ]


def regression_criterion(finding, module):
    name, installed, fixed = (finding['component']['name'], finding['component']['versions'][0],
                              finding['component']['fixedVersion'])
    for cve in finding['identifiers']['cve']:
        statement = REGRESSION_TESTS.get((cve, name))
        if statement:
            return (f'A regression test in {_code(module + "/src/test/")} {statement}; it fails with {_code(name)} '
                    f'{installed} and passes with {fixed} or later.')
    return (f'A regression test in {_code(module + "/src/test/")} asserts that the {_code(name)} version on the '
            f'module\'s test classpath (from its JAR manifest or Maven metadata) is {fixed} or later; it fails with '
            f'{installed} and passes with {fixed} or later.')
SOURCE = re.compile(r'(github-code-scanning|dependabot|sarif|file|lightwell)/[A-Za-z0-9][A-Za-z0-9_.:/@+-]{0,63}')


class PolicyError(ValueError):
    pass


def load_policy(value=None):
    """A policy document merged over the defaults, then validated."""
    policy = copy.deepcopy(DEFAULT_POLICY)
    if value:
        if not isinstance(value, dict) or value.get('schema') != POLICY_SCHEMA:
            raise PolicyError(f'Policy must declare schema {POLICY_SCHEMA}')
        unknown = set(value) - set(DEFAULT_POLICY)
        if unknown:
            raise PolicyError(f'Unknown policy keys {sorted(unknown)}')
        for key, item in value.items():
            if isinstance(item, dict):
                extra = set(item) - set(DEFAULT_POLICY[key])
                if extra:
                    raise PolicyError(f'Unknown policy keys {key}.{sorted(extra)}')
                policy[key].update(item)
            else:
                policy[key] = item
    trigger = policy['trigger']
    dependency = policy['dependencyTrigger']
    if (type(dependency['enabled']) is not bool or dependency['minSeverity'] not in schema.SEVERITIES
            or not isinstance(dependency['ecosystems'], list) or not set(dependency['ecosystems']) <= set(MANIFEST_UPGRADE)
            or not isinstance(dependency['allowedSources'], list)
            or not all(isinstance(v, str) and SOURCE.fullmatch(v) for v in dependency['allowedSources'])):
        raise PolicyError('Policy dependencyTrigger values are out of range')
    if (policy['minSeverity'] not in schema.SEVERITIES or trigger['minSeverity'] not in schema.SEVERITIES
            or not set(trigger['fixTypes']) <= set(schema.FIX_TYPES)
            or not set(trigger['dispositions']) <= set(schema.DISPOSITIONS)
            or type(trigger['minConfidence']) not in (int, float) or not 0 <= trigger['minConfidence'] <= 1
            or type(trigger['requirePathExists']) is not bool
            or not isinstance(trigger['allowedSources'], list)
            or not all(isinstance(v, str) and SOURCE.fullmatch(v) for v in trigger['allowedSources'])
            or type(policy['dependencyGroupSize']) is not int or not 1 <= policy['dependencyGroupSize'] <= 16
            or type(policy['maxIssuesPerRun']) is not int or not 0 <= policy['maxIssuesPerRun'] <= 200
            or not (policy['intakeLogin'] is None or (isinstance(policy['intakeLogin'], str)
                                                       and re.fullmatch(r'[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})(?:\[bot\])?',
                                                                        policy['intakeLogin'])))):
        raise PolicyError('Policy values are out of range')
    labels = [policy['triggerLabel'], policy['labels']['triage'], policy['labels']['dependency'],
              *policy['labels']['base']]
    if not all(isinstance(label, str) and LABEL.fullmatch(label) for label in labels):
        raise PolicyError('Policy labels are invalid')
    if policy['triggerLabel'] in (policy['labels']['triage'], policy['labels']['dependency'], *policy['labels']['base']):
        raise PolicyError('The trigger label cannot double as another label')
    return policy


def triggers(finding, policy):
    """Whether policy arms a finding for the autonomous flow."""
    rule = policy['trigger']
    return (schema.severity_at_least(finding['severity'], rule['minSeverity'])
            and finding['fixType'] in rule['fixTypes']
            and finding['disposition'] in rule['dispositions']
            and finding['confidence'] >= rule['minConfidence']
            and (finding['correlation']['pathExists'] is True or not rule['requirePathExists'])
            and all(f'{s["provider"]}/{s["tool"]}' in rule['allowedSources'] for s in finding['sources']))


def dependency_triggers(finding, policy):
    """Whether policy arms a dependency finding for generation as a manifest-only upgrade.

    Only a parsed (deterministic) finding qualifies: one installed version, a
    fixed version above it, an existing manifest of an allowed ecosystem that
    is the root of the finding's module, and only allowed sources."""
    rule, base = policy['dependencyTrigger'], policy['trigger']
    if not rule['enabled'] or finding['category'] != 'dependency' or finding['triage']['method'] != 'deterministic':
        return False
    component = finding['component']
    manifest, fixed, versions = component['manifest'], component['fixedVersion'], component['versions']
    return (schema.severity_at_least(finding['severity'], rule['minSeverity'])
            and finding['disposition'] in base['dispositions']
            and finding['confidence'] >= base['minConfidence']
            and component['ecosystem'] in rule['ecosystems']
            and fixed is not None and len(versions) == 1 and schema.maven_release(fixed)
            and schema.maven_compare(fixed, versions[0]) > 0
            and manifest is not None and finding['correlation']['pathExists'] is True
            and manifest.rsplit('/', 1)[-1] == MANIFEST_UPGRADE[component['ecosystem']]
            and finding['module'] is not None and manifest == f'{finding["module"]}/{MANIFEST_UPGRADE[component["ecosystem"]]}'
            and all(f'{s["provider"]}/{s["tool"]}' in rule['allowedSources'] for s in finding['sources']))


PROJECT_SCHEMA = 'ai-sdlc.project/v1'


# Mirrors runtime/k8s/internal/project: always-denied repository automation and Git metadata.
ALWAYS_DENIED = ('.github/**', '**/.gitmodules', '**/.gitattributes', '**/CODEOWNERS')

# The contract's conservative character sets (project pathChars and globChars): no character
# classes, brace alternation, backslash escapes, lookalikes or shell metacharacters.
PATH_CHARS = re.compile(r'[A-Za-z0-9._@+/-]+')
GLOB_CHARS = re.compile(r'[A-Za-z0-9._@+/*?-]+')


def clean_path(path):
    """The project contract's clean, relative, slash-separated repository path (project.cleanPath):
    bounded, in the path character set, already normalized, with no '.', '..' or '.git' segment."""
    return (isinstance(path, str) and bool(path) and len(path) <= 1024
            and bool(PATH_CHARS.fullmatch(path)) and not path.startswith('/') and not path.endswith('/')
            and posixpath.normpath(path) == path
            and all(part not in ('.', '..') and part.lower() != '.git' for part in path.split('/')))


def valid_glob(glob):
    """The project contract's glob validity (project.validGlob): slash-separated segments of
    literal characters, `*` and `?` within a segment, and `**` as a whole segment matching zero
    or more segments (at most four of them, never consecutive)."""
    if (not isinstance(glob, str) or not glob or len(glob) > 256 or not GLOB_CHARS.fullmatch(glob)
            or glob.startswith('/') or glob.endswith('/')):
        return False
    previous, doubles = '', 0
    for part in glob.split('/'):
        if (part in ('', '.', '..') or part.lower() == '.git'
                or ('**' in part and part != '**') or (part == '**' and previous == '**')):
            return False
        if part == '**':
            doubles += 1
        previous = part
    return doubles <= 4


def match_glob(pattern, path):
    """The project contract's glob match (project.matchGlob): segment by segment, `**` matches zero or
    more segments, any other segment matches one path segment like Go's path.Match."""
    parts = path.split('/')
    reach = [True] + [False] * len(parts)
    for segment in pattern.split('/'):
        if segment == '**':
            seen, following = False, []
            for value in reach:
                seen = seen or value
                following.append(seen)
        else:
            following = [False] + [reach[j - 1] and fnmatch.fnmatchcase(parts[j - 1], segment)
                                   for j in range(1, len(parts) + 1)]
        reach = following
    return reach[len(parts)]


def validate_project(project):
    if (not isinstance(project, dict) or project.get('version') != PROJECT_SCHEMA
            or not isinstance(project.get('verification'), dict) or not isinstance(project.get('publication'), dict)):
        raise PolicyError(f'Project contract must be an {PROJECT_SCHEMA} document')
    verification = project['verification']
    dependencies = verification.get('dependencies')
    if dependencies is not None and not isinstance(dependencies, dict):
        raise PolicyError('Project contract globs are malformed')
    key_globs = (dependencies or {}).get('keyGlobs')
    for globs in (verification.get('harnessGlobs'), verification.get('testGlobs'), key_globs,
                  project['publication'].get('allow'), project['publication'].get('deny')):
        if globs is not None and (not isinstance(globs, list) or not all(valid_glob(g) for g in globs)):
            raise PolicyError('Project contract globs are malformed')
    # project.Dependencies.validate: keyGlobs are unique on top of valid.
    if key_globs is not None and len(set(key_globs)) != len(key_globs):
        raise PolicyError('Project contract globs are malformed')
    return project


REGRESSION_TEST_PATH = '{module}/src/test/java/VulnerabilityRegressionTest.java'


def _path_deliverable(project, path):
    """Go's test for one changed file: cleanPath first; then Verification.MatchesHarness —
    harnessGlobs or dependencies.keyGlobs — except that a pom.xml matched only by keyGlobs may
    carry a version-only change (VersionUpdatable); then Publication.Allows, deny patterns and
    the always-denied paths winning over allow."""
    if not clean_path(path):
        return False
    verification = project['verification']
    dependencies = verification.get('dependencies')
    if dependencies is not None and not isinstance(dependencies, dict):
        return False
    harness_match = any(match_glob(g, path) for g in verification.get('harnessGlobs') or [])
    key_match = any(match_glob(g, path) for g in (dependencies or {}).get('keyGlobs') or [])
    version_updatable = key_match and path.rsplit('/', 1)[-1] == 'pom.xml' and not harness_match
    if (harness_match or key_match) and not version_updatable:
        return False
    publication = project['publication']
    if any(match_glob(g, path) for g in list(ALWAYS_DENIED) + list(publication.get('deny') or [])):
        return False
    return any(match_glob(g, path) for g in publication.get('allow') or [])


def manifest_deliverable(project, manifest):
    """Whether the factory can deliver a version-only change to the manifest under the project contract:
    it is a clean path, not a test harness file (verification.harnessGlobs) and publication allows
    it, with deny patterns and the always-denied paths winning over allow
    (project.Publication.Allows). A pom.xml matched only by dependencies.keyGlobs may carry a
    version-only change; any other file matched by keyGlobs is harness. Without a contract, None.
    The armed issue also requires a regression test under the module's src/test/java, so a
    representative test path must be deliverable too."""
    if project is None:
        return None
    module = manifest.rsplit('/', 1)[0] if '/' in manifest else ''
    test = REGRESSION_TEST_PATH.format(module=module).lstrip('/')
    return _path_deliverable(project, manifest) and _path_deliverable(project, test)


# ---------------------------------------------------------------- templates

CWE_NAMES = {
    'CWE-20': 'improper input validation', 'CWE-22': 'path traversal', 'CWE-78': 'OS command injection',
    'CWE-79': 'cross-site scripting', 'CWE-80': 'cross-site scripting', 'CWE-89': 'SQL injection',
    'CWE-94': 'code injection', 'CWE-116': 'improper output encoding', 'CWE-117': 'log injection',
    'CWE-200': 'information exposure', 'CWE-312': 'cleartext storage of sensitive data',
    'CWE-327': 'broken or risky cryptography', 'CWE-352': 'cross-site request forgery',
    'CWE-400': 'uncontrolled resource consumption', 'CWE-502': 'unsafe deserialization',
    'CWE-601': 'open redirect', 'CWE-611': 'XML external entity reference', 'CWE-798': 'hard-coded credentials',
    'CWE-829': 'inclusion of functionality from an untrusted source',
    'CWE-830': 'inclusion of functionality from an untrusted source', 'CWE-918': 'server-side request forgery',
    'CWE-1333': 'inefficient regular expression'}


def weakness_name(finding):
    """A deterministic name: the first CWE in the built-in table, else the CWE or rule id."""
    cwes = sorted(finding['identifiers']['cwe'], key=lambda c: int(c[4:]))
    for cwe in cwes:
        if cwe in CWE_NAMES:
            return f'{CWE_NAMES[cwe]} ({cwe})'
    if cwes:
        return f'{cwes[0]} weakness'
    rules = finding['identifiers']['rules']
    return f'{rules[0]} finding' if rules else 'unclassified weakness'


def _code(text):
    """Inline code that cannot be closed by its content."""
    return '`' + text.replace('`', "'") + '`'


def _lines(component):
    starts = sorted({r['start'] for r in component['lines']})
    if not starts:
        return 'the reported location'
    return ('line ' if len(starts) == 1 else 'lines ') + ', '.join(str(s) for s in starts[:12])


def acceptance_code(finding):
    path = finding['component']['path']
    where = f'{_code(path)} at {_lines(finding["component"])}'
    cwe = set(finding['identifiers']['cwe'])
    if cwe & {'CWE-79', 'CWE-80', 'CWE-116'}:
        return [
            f'{where} no longer inserts a data-derived value into the page as HTML: the value is inserted as text '
            '(for example with `textContent`) or HTML-escaped before insertion.',
            'A test renders the affected view with a value containing `<img src=x onerror=alert(1)>` and asserts '
            'that the markup appears as escaped text and no element is created from it.',
        ]
    if 'CWE-117' in cwe:
        return [
            f'{where} removes or encodes carriage-return and line-feed characters from user-provided values before '
            'they are written to a log entry.',
            'A test logs a value containing a newline followed by a forged entry and asserts that exactly one log '
            'entry is produced and that it contains no raw line break.',
        ]
    if cwe & {'CWE-829', 'CWE-830'}:
        return [
            f'Every external script or stylesheet element in {_code(path)} carries an `integrity` attribute with a '
            '`sha384-` or `sha512-` digest and `crossorigin="anonymous"`, or the resource is served from the '
            'application itself.',
            f'A test reads {_code(path)} and asserts that every `<script src>` and `<link rel="stylesheet">` that '
            'references another origin has a non-empty `integrity` attribute.',
        ]
    rule = (finding['identifiers']['rules'] or ['the reported rule'])[0]
    return [
        f'The weakness reported by {_code(rule)} ({", ".join(finding["identifiers"]["cwe"]) or "no CWE"}) is removed '
        f'from {where}.',
        'A test exercises the reported input path with a malicious value and asserts the safe behavior.',
    ]


def acceptance_dependencies(manifest, findings, ecosystem='npm'):
    directory = manifest.rsplit('/', 1)[0] if '/' in manifest else '.'
    targets = ', '.join(f'{_code(f["component"]["name"])} {", ".join(f["component"]["versions"]) or "any"} → ≥ '
                        f'{f["component"]["fixedVersion"]}' for f in findings)
    first = (f'{_code(manifest)} no longer resolves any listed package to a vulnerable version; each listed installed '
             f'version is replaced by its fixed version or later: {targets}.')
    if ecosystem != 'npm':
        return [first, 'The project build, including its existing tests, succeeds with the updated versions.']
    return [
        first,
        f'Dependency ranges in {_code(directory + "/package.json" if directory != "." else "package.json")} change '
        'only where a fixed version is outside the current range.',
    ]


# ---------------------------------------------------------------- rendering

PROVIDER_NAMES = {'github-code-scanning': 'GitHub code scanning alert', 'dependabot': 'Dependabot alert',
                  'sarif': 'SARIF result', 'file': 'Report finding', 'lightwell': 'Lightwell finding (simulated)'}


def _references(findings):
    out = []
    for finding in findings:
        for source in finding['sources']:
            label = f'{PROVIDER_NAMES[source["provider"]]} {source["tool"]} {source["providerId"]}'
            out.append(f'- [{schema.clean_text(label, 160)}]({source["url"]})' if source.get('url') else f'- {schema.clean_text(label, 160)}')
        for ghsa in finding['identifiers']['ghsa']:
            out.append(f'- [{ghsa}](https://github.com/advisories/{ghsa})')
    unique = list(dict.fromkeys(out))
    if len(unique) > 60:
        unique = unique[:60] + [f'- … and {len(unique) - 60} more references in the triage artifact']
    return unique


def _markers(findings):
    return [f'<!-- ai-sdlc-finding: {f["fingerprint"]} -->' for f in findings]


def _title(text):
    return schema.clean_text(text, 90)


def render_code(finding, policy):
    component = finding['component']
    module = finding['module']
    # Titles and descriptions use deterministic tokens only (CWE name from a built-in table, rule
    # id, path, lines): rule descriptions are tool-supplied text and can carry instructions.
    short = weakness_name(finding)
    title = _title(f'fix(security): {short} in {module or component["path"].rsplit("/", 1)[-1]}')
    short = short[:1].upper() + short[1:]
    sources = sorted({s['tool'] for s in finding['sources']})
    armed = triggers(finding, policy)
    if armed:
        # An armed issue is the next agent's task input: no untrusted scanner prose in it,
        # only the rule identity and location.
        rules = ', '.join(_code(r) for r in finding['identifiers']['rules']) or 'no rule id'
        evidence = ['Reported by ' + ', '.join(sources) + f' ({rules}) at {_code(component["path"])}, '
                    f'{_lines(component)}. Scanner messages are kept in the triage artifact.']
    else:
        evidence = ['Reported evidence (scanner text, quoted as data):', '',
                    *[f'> {item}' for item in finding['evidence']]]
    lines = [
        f'{short} reported by {", ".join(sources)} in {_code(component["path"])} ({_lines(component)}). '
        f'Severity {finding["severity"]}. Fix it in the code so the weakness no longer exists.',
        '',
        '## Context',
        '',
        f'- Module: {_code(module) if module else "not determined"}',
        f'- File: {_code(component["path"])}, {_lines(component)}',
        f'- Weakness: {", ".join(finding["identifiers"]["cwe"]) or "not classified"}'
        + (f' (rules {", ".join(_code(r) for r in finding["identifiers"]["rules"])})' if finding['identifiers']['rules'] else ''),
        f'- Severity: {finding["severity"]}; triage: {finding["disposition"]}, confidence {finding["confidence"]:.2f} '
        f'({finding["triage"]["method"]})',
        '',
        *evidence,
        '',
        '## Acceptance criteria',
        '',
        *[f'- {item}' for item in acceptance_code(finding)],
        '',
        '## References',
        '',
        *_references([finding]),
        '',
        *_markers([finding]),
    ]
    labels = list(policy['labels']['base']) + [policy['triggerLabel'] if armed else policy['labels']['triage']]
    return {'title': title, 'body': '\n'.join(lines) + '\n', 'labels': labels, 'armed': armed,
            'findings': [finding['fingerprint']], 'severity': finding['severity'], 'kind': 'code-change'}


def render_dependencies(manifest, ecosystem, findings, policy, part=None):
    severity = schema.severity_max(f['severity'] for f in findings)
    directory = manifest.rsplit('/', 1)[0] if '/' in manifest else '.'
    title = _title(f'fix(deps): update {len(findings)} vulnerable {ecosystem} packages in {directory} ({severity})')
    lock = LOCK_UPDATE.get(ecosystem)
    fixable = lock and manifest.rsplit('/', 1)[-1] in lock['lockfiles']
    table = ['| Package | Severity | Current | Fixed in | Scope | Advisories |', '| --- | --- | --- | --- | --- | --- |']
    for f in findings:
        c = f['component']
        ids = ', '.join(f['identifiers']['ghsa'][:3] + f['identifiers']['cve'][:3]) or '-'
        table.append(f'| {_code(c["name"])} | {f["severity"]} | {", ".join(c["versions"]) or "?"} | '
                     f'{c["fixedVersion"]} | {c["scope"]}, {c["relationship"]} | {ids} |')
    if fixable:
        packages = [f'{f["component"]["name"]}@{f["component"]["fixedVersion"]}' for f in findings]
        handoff = [
            f'This is a dependency update. It is produced by the deterministic {_code(lock["pipeline"])} Tekton '
            f'pipeline (scripts disabled, lockfile only), not by code generation: run it with '
            f'{_code("directory=" + directory)}, {_code("mode=update")} and the packages '
            f'{", ".join(_code(p) for p in packages)}.',
        ]
        marker = [f'<!-- ai-sdlc-lock-update: {json.dumps({"pipeline": lock["pipeline"], "directory": directory, "mode": "update", "packages": packages}, separators=(",", ":"))} -->']
    elif ecosystem in MANIFEST_UPGRADE and manifest.rsplit('/', 1)[-1] == MANIFEST_UPGRADE[ecosystem]:
        handoff = maven_handoff(manifest, directory)
        marker = []
    else:
        handoff = [f'No deterministic update task exists yet for {ecosystem} manifests such as {_code(manifest)}; '
                   'a maintainer chooses how to apply the update.']
        marker = []
    lines = [
        f'{len(findings)} {ecosystem} package(s) resolved by {_code(manifest)} have published security advisories '
        f'(highest severity {severity}). Update each to at least its fixed version.',
        '',
        *handoff,
        '',
        '## Context',
        '',
        *table,
        '',
        '## Acceptance criteria',
        '',
        *[f'- {item}' for item in acceptance_dependencies(manifest, findings, ecosystem)],
        '',
        '## References',
        '',
        *_references(findings),
        '',
        *marker,
        *_markers(findings),
    ]
    labels = list(policy['labels']['base']) + [policy['labels']['dependency']]
    return {'title': title, 'body': '\n'.join(lines) + '\n', 'labels': labels, 'armed': False,
            'findings': [f['fingerprint'] for f in findings], 'severity': severity, 'kind': 'dependency-update',
            'lockUpdate': json.loads(marker[0][len('<!-- ai-sdlc-lock-update: '):-4]) if marker else None}


def render_dependency_upgrade(finding, policy):
    """One armed manifest-only upgrade of one package in one module (see dependency_triggers).

    Like armed code issues it carries no provider prose: package, versions,
    identifiers and the CWE name from the built-in table are validated tokens."""
    component, module = finding['component'], finding['module']
    name, manifest, fixed = component['name'], component['manifest'], component['fixedVersion']
    installed = component['versions'][0]
    advisories = finding['identifiers']['cve'][:3] + finding['identifiers']['ghsa'][:3]
    title = f'fix(deps): upgrade {name} to {fixed} in {module}'
    if advisories and len(f'{title} ({advisories[0]})') <= 90:
        title = f'{title} ({advisories[0]})'
    sources = sorted({f'{s["provider"]}/{s["tool"]}' for s in finding['sources']})
    weakness = weakness_name(finding) if finding['identifiers']['cwe'] else 'not classified'
    lines = [
        f'Upgrade the {component["ecosystem"]} dependency {_code(name)} from {installed} to {fixed} or later in '
        f'{_code(manifest)}. Version {installed} has a published security advisory '
        f'({", ".join(advisories) or "no identifier"}, severity {finding["severity"]}). The fix is a dependency '
        "version change in the module's manifest plus a regression test, not a functional code change.",
        '',
        *maven_handoff(manifest, module),
        '',
        '## Context',
        '',
        f'- Module: {_code(module)}',
        f'- Manifest: {_code(manifest)}',
        f'- Package: {_code(name)} ({component["ecosystem"]})',
        f'- Installed version: {installed}',
        f'- Fixed version: {fixed}',
        f'- Advisories: {", ".join(advisories) or "none stated"}',
        f'- Weakness: {weakness}',
        f'- Severity: {finding["severity"]}; triage: {finding["disposition"]}, confidence {finding["confidence"]:.2f} '
        f'({finding["triage"]["method"]})',
        f'- Reported by: {", ".join(sources)}. Advisory text is kept in the triage artifact.',
        '',
        '## Acceptance criteria',
        '',
        f'- The {_code(module)} module resolves {_code(name)} to {fixed} or later through {_code(manifest)}: when '
        f'the pom pins an explicit version below {fixed} and an imported platform BOM (for example the Quarkus BOM) '
        f'manages {fixed} or later, the explicit version is removed; otherwise the literal `<version>` of the '
        f'existing {_code(name)} declaration is {fixed} or later, with no dependency or `<dependencyManagement>` '
        'entry added, and no property changed.',
        f'- {regression_criterion(finding, module)}',
        f"- The {_code(module)} module's Maven build, including its existing tests and the new regression test, "
        'succeeds with the upgraded version.',
        f'- The change is limited to {_code(manifest)}, the regression test under {_code(module + "/src/test/")}, and '
        f'source files under {_code(module + "/")} only where the new version requires them to compile; no other '
        'dependency version changes and there is no other behavior change.',
        '',
        '## References',
        '',
        *_references([finding]),
        '',
        *_markers([finding]),
    ]
    labels = list(policy['labels']['base']) + [policy['triggerLabel']]
    return {'title': _title(title), 'body': '\n'.join(lines) + '\n', 'labels': labels, 'armed': True,
            'findings': [finding['fingerprint']], 'severity': finding['severity'], 'kind': 'dependency-upgrade'}


def render_unfixable(manifest, ecosystem, findings, policy):
    severity = schema.severity_max(f['severity'] for f in findings)
    directory = manifest.rsplit('/', 1)[0] if '/' in manifest else '.'
    title = _title(f'security: assess {len(findings)} {ecosystem} packages without a fixed version in {directory}')
    lines = [
        f'{len(findings)} package(s) resolved by {_code(manifest)} have advisories without a published fixed '
        f'version (highest severity {severity}). A maintainer decides whether to replace, remove or accept them.',
        '',
        '## Context',
        '',
        *[f'- {_code(f["component"]["name"])}: {f["severity"]}; ' + '; '.join(f['evidence'][:2]) for f in findings],
        '',
        '## Acceptance criteria',
        '',
        f'- Each listed package is replaced, removed from {_code(manifest)}, or recorded as an accepted risk with a reason.',
        '',
        '## References',
        '',
        *_references(findings),
        '',
        *_markers(findings),
    ]
    labels = list(policy['labels']['base']) + [policy['labels']['triage']]
    return {'title': title, 'body': '\n'.join(lines) + '\n', 'labels': labels, 'armed': False,
            'findings': [f['fingerprint'] for f in findings], 'severity': severity, 'kind': 'human-triage'}


def existing_fingerprints(issues, login=None):
    """Fingerprint -> issue number from issue bodies (open and closed).

    With a login, only issues authored by that account count."""
    found = {}
    for issue in issues:
        if not isinstance(issue, dict) or 'pull_request' in issue or type(issue.get('number')) is not int:
            continue
        if login is not None and ((issue.get('user') or {}).get('login') or '').lower() != login.lower():
            continue
        for fp in MARKER.findall(issue.get('body') or ''):
            found.setdefault(fp, {'number': issue['number'], 'state': issue.get('state')})
    return found


def plan(document, existing_issues, policy, project=None):
    """The issues to create, in priority order, and what was skipped and why.

    With the repository's AI-SDLC project contract, a dependency upgrade is
    armed only when the contract lets the factory change and publish the
    manifest; otherwise it is filed unarmed with a warning."""
    schema.validate_document(document)
    if project is not None:
        validate_project(project)
    known = existing_fingerprints(existing_issues, policy['intakeLogin'])
    warnings = [] if policy['intakeLogin'] else [
        'intakeLogin is not set: de-duplication markers are trusted from any issue author']
    skipped, code, upgrades, deps = [], [], [], {}
    for finding in document['findings']:
        if finding['fingerprint'] in known:
            skipped.append({'finding': finding['id'], 'reason': f'already filed as #{known[finding["fingerprint"]]["number"]}'
                                                                f' ({known[finding["fingerprint"]]["state"]})'})
        elif not schema.severity_at_least(finding['severity'], policy['minSeverity']):
            skipped.append({'finding': finding['id'], 'reason': f'severity {finding["severity"]} below policy minimum'})
        elif finding['category'] == 'code':
            code.append(finding)
        elif dependency_triggers(finding, policy) and not manifest_deliverable(project, finding['component']['manifest']):
            # Fail closed: arm only when the contract was checked and allows changing the manifest.
            warnings.append(f'{finding["component"]["manifest"]}: dependency upgrade not armed, ' + (
                'no project contract was given (--project-manifest)' if project is None else
                'the project contract protects the manifest (harnessGlobs) or does not publish it '
                '(publication allow/deny)'))
            c = finding['component']
            deps.setdefault((c['ecosystem'], c['manifest'], True), []).append(finding)
        elif dependency_triggers(finding, policy):
            upgrades.append(finding)
        else:
            c = finding['component']
            deps.setdefault((c['ecosystem'], c['manifest'] or 'unknown-manifest', c['fixedVersion'] is not None),
                            []).append(finding)
    issues = [render_code(f, policy) for f in code] + [render_dependency_upgrade(f, policy) for f in upgrades]
    for (ecosystem, manifest, fixable), members in sorted(deps.items()):
        members.sort(key=lambda f: (-schema.SEVERITY_RANK[f['severity']], f['component']['name']))
        if not fixable:
            issues.append(render_unfixable(manifest, ecosystem, members, policy))
            continue
        size = policy['dependencyGroupSize']
        for start in range(0, len(members), size):
            issues.append(render_dependencies(manifest, ecosystem, members[start:start + size], policy))
    issues.sort(key=lambda i: (not i['armed'], -schema.SEVERITY_RANK[i['severity']], i['kind'], i['title']))
    deferred = issues[policy['maxIssuesPerRun']:]
    issues = issues[:policy['maxIssuesPerRun']]
    for issue in issues:
        if len(issue['body']) > MAX_BODY:
            raise PolicyError('Rendered issue body exceeds the bound')
    return {'schema': PLAN_SCHEMA, 'repository': document['repository'], 'issues': issues,
            'deferred': [{'title': i['title'], 'findings': i['findings']} for i in deferred], 'skipped': skipped,
            'warnings': warnings}


def list_intake_issues(client, repository, policy):
    """Issues that may carry markers, open or closed: those filed by the intake account
    (even if a label was removed), or without one, those carrying the intake label."""
    label = policy['labels']['base'][-1] if policy['labels']['base'] else None
    query = 'state=all&per_page=100'
    if policy['intakeLogin']:
        query += f'&creator={policy["intakeLogin"]}'
    elif label:
        query += f'&labels={label}'
    return client.get_pages(f'/repos/{repository}/issues?{query}', max_pages=20)


def create(client, repository, issue_plan):
    """File the planned issues. Returns the created issue numbers."""
    created = []
    for issue in issue_plan['issues']:
        status, value = client.post_json(f'/repos/{repository}/issues',
                                         {'title': issue['title'], 'body': issue['body'], 'labels': issue['labels']})
        if status != 201 or not isinstance(value, dict) or type(value.get('number')) is not int:
            raise RuntimeError('Issue creation failed')
        created.append({'number': value['number'], 'title': issue['title'], 'findings': issue['findings']})
    return created
