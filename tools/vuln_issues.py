"""Deterministic issue rendering, policy and de-duplication.

Each canonical finding, or a bounded group of dependency findings of one
manifest, becomes one issue in AI-SDLC's issue format
(spec/definition-of-ready.md): a conventional title, a short description,
context, `## Acceptance criteria` with test-verifiable bullets, and the
provider references. One hidden marker per finding,

    <!-- ai-sdlc-finding: <fingerprint> -->

lets a re-run recognize every finding already filed (open or closed), so it
never files it twice. A platform-upgrade issue also carries one marker for
its manifest and BOM,

    <!-- ai-sdlc-platform: <manifest> <group:artifact> -->

so that while it is open no second platform upgrade is planned for them: a
second one would ask to change the same installed BOM version, and the BOM's
new findings keep the per-package path with a reason instead.

Only report-stated facts and fixed templates reach an issue. Model free
text never does: the issue is the next agent's task input.

The trigger label is applied only by policy. Everything else is left for
human triage with a different label. Lockfile dependency updates are handed to
the deterministic lockfile-update Tekton pipeline, not to generation. A
manifest-only upgrade (a Maven pom.xml) of one parsed package with a known
fixed version can be armed for generation when the policy's
dependencyTrigger enables it; it is off by default. BOM-managed Maven
findings of one module can instead be covered by one platform upgrade of the
imported BOM (platformUpgrade, vuln_platform), armed under the same gates.
"""
import copy
import fnmatch
import hashlib
import json
import posixpath
import re

import vuln_platform as platform_bom
import vuln_schema as schema

POLICY_SCHEMA = 'ai-sdlc.vulnerability-intake-policy/v1'
PLAN_SCHEMA = 'ai-sdlc.vulnerability-issue-plan/v1'
MARKER = re.compile(r'<!-- ai-sdlc-finding: ([0-9a-f]{64}) -->')
# The manifest and BOM an open platform-upgrade issue reserves (render_platform_upgrade): the
# manifest in the path character set (checked with clean_path when read) and the group:artifact
# coordinates in vuln_platform's PACKAGE set.
PLATFORM_MARKER = re.compile(
    r'<!-- ai-sdlc-platform: ([A-Za-z0-9._@+/-]{1,1024}) ([A-Za-z0-9_.-]{1,100}:[A-Za-z0-9_.-]{1,100}) -->')
# The manifest and family BOM an open advised-override issue reserves (render_advised_override). The
# verifier reads the same marker (runtime/k8s/internal/project/pomoverride.go ParseAdvisedOverride) to
# accept exactly that pom.xml change, so parse_advised_override applies its grammar and checks exactly;
# both test suites run the shared cases in runtime/k8s/internal/project/testdata/advised-override-markers.json.
OVERRIDE_PREFIX = '<!-- ai-sdlc-advised-override:'
OVERRIDE_MARKER = re.compile(
    r'<!-- ai-sdlc-advised-override: ([A-Za-z0-9._@+/-]+) ([A-Za-z0-9_][A-Za-z0-9_.-]{0,99}):'
    r'([A-Za-z0-9_][A-Za-z0-9_.-]{0,99}):([0-9][0-9A-Za-z._+-]{0,63}) -->')
# project.overlayCoordinate, project.releaseVersion and project.timestampedSnapshot.
OVERLAY_COORDINATE = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}')
# One groupId or artifactId of the marker: an advisedOverride.boms entry must fit it, or the issue it
# files would carry a marker that neither the reservation nor the verifier accepts.
MARKER_COORDINATE = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}')
RELEASE_VERSION = re.compile(r'[0-9][0-9A-Za-z._+-]{0,63}')
TIMESTAMPED_SNAPSHOT = re.compile(r'-[0-9]{8}\.[0-9]{6}-[0-9]+\Z')  # anchored at the end, as in Go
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
    # Platform (BOM) upgrades of BOM-managed Maven findings (off by default; vuln_platform). One issue per
    # module and BOM moves the BOM to the lowest release of its major line that fixes the most findings.
    # It reads the module's pom.xml and the BOM from this Maven repository, and is armed only under the
    # dependencyTrigger gates.
    'platformUpgrade': {'enabled': False, 'repository': platform_bom.DEFAULT_REPOSITORY,
                        'maxCandidates': platform_bom.DEFAULT_MAX_CANDIDATES},
    # Advised dependency overrides (off by default; issue #1531). A BOM-managed Maven finding that no
    # platform upgrade fixes gets one issue that imports the package family's official BOM (boms:
    # {groupId: 'group:artifact'}) at the advised fixed version ahead of the platform BOM. It needs
    # platformUpgrade (the same module and BOM analysis), and is armed only when every source is in
    # allowedSources here too, under the other dependencyTrigger gates and the project contract. Its own
    # minSeverity (default high, as dependencyTrigger) replaces dependencyTrigger.minSeverity for overrides
    # only, so an operator can arm a medium advisory from an allowed source without lowering the global gate.
    # dependents ({groupId: ['group:artifact' pattern, ...]}, default vuln_platform.DEFAULT_OVERRIDE_DEPENDENTS)
    # names the artifacts built against a family's internals, such as io.quarkus:quarkus-opentelemetry*
    # for io.opentelemetry. When a BOM import of the module manages one, the override is filed unarmed
    # unless compatible holds a reviewed entry for that platform release and family version:
    # {platform: 'group:artifact', platformVersion, bom: 'group:artifact', version, evidence}.
    'advisedOverride': {'enabled': False, 'allowedSources': [], 'minSeverity': 'high',
                        'boms': dict(platform_bom.DEFAULT_OVERRIDE_BOMS),
                        'dependents': copy.deepcopy(platform_bom.DEFAULT_OVERRIDE_DEPENDENTS), 'compatible': []},
    # Exploitation gate (off by default; issue #1569). Enabled, a finding of these categories arms only when
    # it is in the CISA KEV catalog (kev) or its FIRST EPSS score or percentile reaches minEpss or
    # minEpssPercentile (vuln_exploitation). It only ever tightens arming: an issue it holds is filed
    # unarmed with the reason. missing decides a finding whose signals are absent: hold (unarmed) or allow.
    'exploitationGate': {'enabled': False, 'kev': True, 'minEpss': None, 'minEpssPercentile': None,
                         'categories': ['dependency'], 'missing': 'hold'},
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
            if isinstance(DEFAULT_POLICY[key], dict) and not isinstance(item, dict):
                raise PolicyError(f'Policy {key} must be an object')
            if isinstance(item, dict) and not isinstance(DEFAULT_POLICY[key], dict):
                raise PolicyError(f'Policy {key} must not be an object')
            if isinstance(item, dict):
                extra = set(item) - set(DEFAULT_POLICY[key])
                if extra:
                    raise PolicyError(f'Unknown policy keys {key}.{sorted(extra)}')
                policy[key].update(item)
            else:
                policy[key] = item
    try:
        return _validate_policy(policy)
    except (TypeError, ValueError, AttributeError):
        # A value of the wrong type (an object or list where a scalar belongs, and so on) is a policy
        # error, never an uncaught exception.
        raise PolicyError('Policy values have the wrong type') from None


def _validate_policy(policy):
    trigger = policy['trigger']
    dependency = policy['dependencyTrigger']
    if (type(dependency['enabled']) is not bool or dependency['minSeverity'] not in schema.SEVERITIES
            or not isinstance(dependency['ecosystems'], list) or not set(dependency['ecosystems']) <= set(MANIFEST_UPGRADE)
            or not isinstance(dependency['allowedSources'], list)
            or not all(isinstance(v, str) and SOURCE.fullmatch(v) for v in dependency['allowedSources'])):
        raise PolicyError('Policy dependencyTrigger values are out of range')
    upgrade = policy['platformUpgrade']
    if (type(upgrade['enabled']) is not bool or not isinstance(upgrade['repository'], str)
            or not platform_bom.REPOSITORY_URL.fullmatch(upgrade['repository'])
            or type(upgrade['maxCandidates']) is not int or not 1 <= upgrade['maxCandidates'] <= 200):
        raise PolicyError('Policy platformUpgrade values are out of range')
    override = policy['advisedOverride']
    if (type(override['enabled']) is not bool or override['minSeverity'] not in schema.SEVERITIES
            or not isinstance(override['allowedSources'], list)
            or not all(isinstance(v, str) and SOURCE.fullmatch(v) for v in override['allowedSources'])
            or not isinstance(override['boms'], dict) or len(override['boms']) > 64
            or not all(isinstance(g, str) and isinstance(c, str) and platform_bom.COORDINATE.fullmatch(g)
                       and platform_bom.PACKAGE.fullmatch(c) and c.split(':', 1)[0] == g
                       and all(MARKER_COORDINATE.fullmatch(part) for part in c.split(':', 1))
                       for g, c in override['boms'].items())):
        raise PolicyError('Policy advisedOverride values are out of range')
    if (not isinstance(override['dependents'], dict) or len(override['dependents']) > 64
            or not all(isinstance(g, str) and platform_bom.COORDINATE.fullmatch(g) and isinstance(p, list)
                       and len(p) <= 32 and all(platform_bom.dependent_pattern(v) for v in p)
                       for g, p in override['dependents'].items())):
        raise PolicyError('Policy advisedOverride.dependents values are out of range')
    if (not isinstance(override['compatible'], list) or len(override['compatible']) > 64
            or not all(compatibility_entry(e) for e in override['compatible'])):
        raise PolicyError('Policy advisedOverride.compatible entries must be {platform, platformVersion, bom, '
                          'version, evidence} with literal coordinates and release versions')
    gate = policy['exploitationGate']
    thresholds = [gate['minEpss'], gate['minEpssPercentile']]
    if (type(gate['enabled']) is not bool or type(gate['kev']) is not bool
            or not all(v is None or (type(v) in (int, float) and 0 <= v <= 1) for v in thresholds)
            or not isinstance(gate['categories'], list) or not gate['categories']
            or len(set(gate['categories'])) != len(gate['categories'])
            or not set(gate['categories']) <= set(schema.CATEGORIES) or gate['missing'] not in ('hold', 'allow')):
        raise PolicyError('Policy exploitationGate values are out of range')
    if gate['enabled'] and not gate['kev'] and all(v is None for v in thresholds):
        raise PolicyError('Policy exploitationGate needs kev, minEpss or minEpssPercentile when enabled')
    if override['enabled'] and not upgrade['enabled']:
        raise PolicyError('Policy advisedOverride needs platformUpgrade (the same module and BOM analysis)')
    if (policy['minSeverity'] not in schema.SEVERITIES or trigger['minSeverity'] not in schema.SEVERITIES
            or not isinstance(trigger['fixTypes'], list) or not set(trigger['fixTypes']) <= set(schema.FIX_TYPES)
            or not isinstance(trigger['dispositions'], list)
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
    if not isinstance(policy['labels']['base'], list):
        raise PolicyError('Policy labels are invalid')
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
            and all(f'{s["provider"]}/{s["tool"]}' in rule['allowedSources'] for s in finding['sources'])
            and exploitation_gate([finding], policy) is None)


def _gate_verdict(finding, rule):
    """True when one finding meets the exploitation gate, False when its signals show it does not, None when
    a criterion cannot be decided because its signal is missing."""
    block = finding.get('exploitation') or {}
    epss, kev = block.get('epss'), block.get('kev')
    unknown = False
    if rule['kev']:
        if kev is None:
            unknown = True
        elif kev['inCatalog']:
            return True
    for key, field in (('minEpss', 'score'), ('minEpssPercentile', 'percentile')):
        if rule[key] is None:
            continue
        if epss is None:
            unknown = True
        elif epss[field] >= rule[key]:
            return True
    return None if unknown else False


def gate_criteria(rule):
    parts = (['in the CISA KEV catalog'] if rule['kev'] else []) + (
        [f'an EPSS score of at least {rule["minEpss"]:g}'] if rule['minEpss'] is not None else []) + (
        [f'an EPSS percentile of at least {rule["minEpssPercentile"]:g}'] if rule['minEpssPercentile'] is not None else [])
    return ' or '.join(parts)


def exploitation_gate(findings, policy):
    """None when the exploitation gate lets these findings arm (disabled, out of its categories, or one
    finding meets it), else the reason it holds them unarmed. It only ever tightens arming (strategic
    principle P2: a predictive signal never relaxes a gate)."""
    rule = policy['exploitationGate']
    if not rule['enabled']:
        return None
    scoped = [f for f in findings if f['category'] in rule['categories']]
    if not scoped:
        return None
    verdicts = [_gate_verdict(f, rule) for f in scoped]
    if any(v is True for v in verdicts):
        return None
    missing = sum(1 for v in verdicts if v is None)
    if missing and rule['missing'] == 'allow':
        return None
    reason = f'exploitation gate not met: no finding is {gate_criteria(rule)}'
    if missing:
        reason += (f' (signals missing for {missing} of {len(scoped)} finding(s); exploitationGate.missing is hold)')
    return reason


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
            and all(f'{s["provider"]}/{s["tool"]}' in rule['allowedSources'] for s in finding['sources'])
            and exploitation_gate([finding], policy) is None)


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


# Alert pages that a link may point to, built only from the finding's validated repository and an
# integer alert number; advisory links only from validated GHSA ids. No URL from any input (a
# provider's html_url, a findings document's url) ever reaches an issue.
ALERT_PAGES = {'dependabot': 'dependabot', 'github-code-scanning': 'code-scanning'}
REFERENCE_TOKEN = re.compile(r'[A-Za-z0-9_.-]{1,64}')
REFERENCE_TOOL = re.compile(r'[A-Za-z0-9_. -]{1,64}')


def _references(findings):
    out = []
    for finding in findings:
        repository = finding['repository'] if schema.REPOSITORY.fullmatch(finding['repository']) else None
        for source in finding['sources']:
            provider, tool, pid = source['provider'], source['tool'], source['providerId']
            label = PROVIDER_NAMES[provider] + (f' {tool}' if REFERENCE_TOOL.fullmatch(tool) else '')
            page = ALERT_PAGES.get(provider)
            if page and repository and re.fullmatch(r'[1-9][0-9]{0,11}', pid):
                out.append(f'- [{label} {pid}](https://github.com/{repository}/security/{page}/{pid})')
            else:
                out.append(f'- {label}' + (f' {pid}' if REFERENCE_TOKEN.fullmatch(pid) else ''))
        for ghsa in finding['identifiers']['ghsa']:
            if schema.GHSA.fullmatch(ghsa):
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


def platform_gates(findings, policy, min_severity=None):
    """The dependencyTrigger gates for a platform upgrade covering findings: enabled for Maven,
    every covered finding from an allowed source and triaged actionable with enough confidence,
    and the highest covered severity at the gate's minimum (or min_severity, which an advised
    override passes from its own policy). The project contract is checked by plan."""
    rule, base = policy['dependencyTrigger'], policy['trigger']
    return (rule['enabled'] and 'maven' in rule['ecosystems']
            and schema.severity_at_least(schema.severity_max(f['severity'] for f in findings),
                                         min_severity or rule['minSeverity'])
            and all(f['disposition'] in base['dispositions'] and f['confidence'] >= base['minConfidence']
                    and all(f'{s["provider"]}/{s["tool"]}' in rule['allowedSources'] for s in f['sources'])
                    for f in findings)
            and exploitation_gate(findings, policy) is None)


def _advisories(findings):
    ids = []
    for f in findings:
        ids += f['identifiers']['ghsa'] or f['identifiers']['cve'] or [s['providerId'] for s in f['sources']]
    return list(dict.fromkeys(ids))


def platform_handoff(manifest, bom, target):
    coordinates = f'{bom["groupId"]}:{bom["artifactId"]}'
    if bom['property']:
        readers = f'the `<version>` of the {_code(coordinates)} import'
        if bom['plugins']:
            readers += (' and of the build plugin ' + ', '.join(_code(p) for p in bom['plugins'])
                        + ', which moves with the platform')
        change = (f'set the value of the property {_code(bom["property"])} in `<properties>` from {bom["installed"]} '
                  f'to {target} (it is read only as {readers})')
    else:
        change = (f'set the literal `<version>` of the {_code(coordinates)} import in `<dependencyManagement>` from '
                  f'{bom["installed"]} to {target}')
    return (f'This is a Maven platform upgrade in {_code(manifest)}: {change}. Change nothing else in '
            f'{_code(manifest)}: add, remove or pin no dependency, add no `<dependencyManagement>` entry, and change no '
            'other property, plugin or the parent. Verification accepts only version-only changes; anything else is '
            'refused as a harness change. No other behavior change.')


def render_platform_upgrade(manifest, bom, target, covered, not_fixed, policy, armed):
    """One upgrade of one imported platform BOM in one module (vuln_platform.select).

    Like the other armed issues it carries no provider prose: coordinates, versions, identifiers and
    fixed templates only."""
    module = platform_bom.module_dir(manifest)
    severity = schema.severity_max(f['severity'] for f in covered)
    advisories = _advisories(covered)
    name = bom['artifactId']
    count = f'fixes {len(advisories)} advisor{"y" if len(advisories) == 1 else "ies"}'
    title = f'chore(deps): upgrade {name} from {bom["installed"]} to {target} in {module} ({count})'
    if module == '.' or len(title) > 90:
        title = f'chore(deps): upgrade {name} from {bom["installed"]} to {target} ({count})'
    coordinates = f'{bom["groupId"]}:{bom["artifactId"]}'
    where = (f'the property {_code(bom["property"])} in {_code(manifest)}' if bom['property']
             else f'the literal import `<version>` in {_code(manifest)}')
    table = [f'| Package | Severity | Installed | Fixed in | Managed by {bom["installed"]} | Managed by {target} | Advisories |',
             '| --- | --- | --- | --- | --- | --- | --- |']
    for f in covered:
        c = f['component']
        ids = f['identifiers']['ghsa'][:3] or f['identifiers']['cve'][:3]
        more = len(f['identifiers']['ghsa'] or f['identifiers']['cve']) - len(ids)
        table.append(f'| {_code(c["name"])} | {f["severity"]} | {c["versions"][0]} | {c["fixedVersion"]} | '
                     f'{platform_bom.managed_at(bom, bom["installed"], c["name"])} | '
                     f'{platform_bom.managed_at(bom, target, c["name"])} | '
                     f'{", ".join(ids) or "-"}{f" and {more} more" if more > 0 else ""} |')
    remaining = []
    if not_fixed:
        remaining = ['', f'Not fixed by this upgrade (they stay in separate issues):', '',
                     *[f'- {_code(f["component"]["name"])} {f["component"]["versions"][0]} → ≥ '
                       f'{f["component"]["fixedVersion"]}: {reason}.' for f, reason in not_fixed]]
    sources = sorted({f'{s["provider"]}/{s["tool"]}' for f in covered for s in f['sources']})
    tests = ('' if module == '.' else module + '/') + 'src/test/java/'
    examples = ('for example `io.netty.util.Version.identify()` for Netty or the Jackson `PackageVersion.VERSION` '
                'constants')
    lines = [
        f'Upgrade the platform BOM {_code(coordinates)} imported by {_code(manifest)} from {bom["installed"]} to '
        f'{target}. It manages {len(covered)} vulnerable package(s) that the module does not declare with its own '
        f'version (highest severity {severity}); {target} is the lowest {platform_bom.major(target)}.x release '
        'whose managed versions fix the most of them. The fix is a version-only change of the manifest, not a '
        'functional code change.',
        '',
        platform_handoff(manifest, bom, target),
        '',
        '## Context',
        '',
        f'- Module: {_code(module)}',
        f'- Manifest: {_code(manifest)}',
        f'- BOM: {_code(coordinates)}, version from {where}',
        f'- Installed BOM version: {bom["installed"]}',
        f'- Target BOM version: {target}',
        f'- Severity: {severity}; reported by: {", ".join(sources)}. Advisory text is kept in the triage artifact.',
        '',
        *table,
        *remaining,
        '',
        '## Acceptance criteria',
        '',
        f'- In {_code(manifest)}, {where.replace(f" in {_code(manifest)}", "")} is {target} '
        + (f'(the {_code(coordinates)} import reads it)' if bom['property'] else f'for the {_code(coordinates)} import')
        + f', and nothing else in {_code(manifest)} changes.',
        f"- The {_code(module)} module's Maven build, including its existing tests, succeeds with the upgraded BOM.",
        f'- If a regression test is added, it lives under {_code(tests)}, needs no network, and '
        f'asserts that the version of a listed package on the test classpath is at least its fixed version ({examples}).',
        f'- The change is limited to {_code(manifest)} and that optional regression test.',
        '',
        '## References',
        '',
        *_references(covered),
        '',
        f'<!-- ai-sdlc-platform: {manifest} {coordinates} -->',
        *_markers(covered),
    ]
    labels = list(policy['labels']['base']) + [policy['triggerLabel'] if armed else policy['labels']['dependency']]
    return {'title': _title(title), 'body': '\n'.join(lines) + '\n', 'labels': labels, 'armed': armed,
            'findings': [f['fingerprint'] for f in covered], 'severity': severity, 'kind': 'platform-upgrade'}


def _platform_targets(platform, groups):
    """The target of each (manifest, BOM index) group, {key: (version, fixed fingerprints)}, and the
    findings an earlier import shadows, {fingerprint: reason}.

    Maven applies the first import that manages a package. assign() gives a finding to the first
    import that manages it at the installed versions, but an earlier import planned for an upgrade
    in the same run may manage it at its target: then that import, not the finding's own BOM,
    selects the version, so the finding is not covered by its BOM. Removing a finding can change a
    group's target, so this repeats until no new finding is shadowed (the set only grows)."""
    shadowed = {}
    while True:
        targets = {key: platform_bom.select(platform['manifests'][key[0]]['boms'][key[1]],
                                            [f for f in members if f['fingerprint'] not in shadowed])
                   for key, members in groups.items()}
        found = {}
        for (manifest, index), members in groups.items():
            fixed = targets[(manifest, index)][1]
            for finding in members:
                if finding['fingerprint'] not in fixed:
                    continue
                name = finding['component']['name']
                for earlier in range(index):
                    target = targets.get((manifest, earlier), (None,))[0]
                    if target is None:
                        continue  # not upgraded: at its installed version it does not manage the package
                    bom = platform['manifests'][manifest]['boms'][earlier]
                    managed = next((m for v, m in bom['candidates'] if v == target), {})
                    if name in managed:
                        found[finding['fingerprint']] = (
                            f'{bom["artifactId"]} {target}, imported earlier in {manifest} and upgraded in the same '
                            f'plan, manages {name} {platform_bom.managed_at(bom, target, name) or "at an unknown version"}'
                            ', and Maven applies the first import that manages a package')
                        break
        if not found:
            return targets, shadowed
        shadowed.update(found)


def plan_platform(candidates, platform, policy, project, open_upgrades=None, open_overrides=None):
    """Platform upgrades for the findings that reach dependency issue planning.

    Returns (issues, covered fingerprints, summary, warnings, override summary). Advised overrides
    (plan_overrides) are planned for the findings no candidate release fixes; open_overrides is
    existing_advised_overrides(). Findings not covered keep the
    per-package path; a reason is recorded for each one in the summary and, when the upgrade
    does not fix it, in the warnings and the issue body. open_upgrades is
    existing_platform_upgrades(): while an open platform-upgrade issue exists for a manifest
    and BOM, that BOM is excluded from planning — a second open issue would ask to change the
    same installed BOM version — and its findings keep the per-package path with a reason. A
    manifest that is not a clean path is never planned either: the marker reader rejects it, so
    its issue could not reserve the BOM."""
    issues, covered, summary, warnings = [], set(), [], []
    if not platform:
        return issues, covered, summary, warnings, []
    open_upgrades = open_upgrades or {}
    groups, skipped, blocked = {}, {}, {}
    for finding in candidates:
        manifest = finding['component']['manifest']
        context = platform['manifests'].get(manifest) if platform_bom.eligible(finding) else None
        if context is None:
            continue
        if not clean_path(manifest):
            # The platform marker of such an issue is rejected by existing_platform_upgrades (it
            # stays strict), so an open issue could never reserve the BOM and every run would file
            # another one: the finding keeps the per-package path instead.
            skipped.setdefault(manifest, []).append({'finding': finding['id'], 'reason': (
                'the manifest is not a clean repository path (project cleanPath), so an open '
                'platform-upgrade issue for it could not reserve its BOM')})
            continue
        index, reason = platform_bom.assign(finding, context)
        if index is None:
            skipped.setdefault(manifest, []).append({'finding': finding['id'], 'reason': reason})
            continue
        bom = context['boms'][index]
        number = open_upgrades.get((manifest, f'{bom["groupId"]}:{bom["artifactId"]}'))
        if number is None:
            groups.setdefault((manifest, index), []).append(finding)
        else:
            blocked.setdefault((manifest, index), []).append(finding)
    targets, shadowed = _platform_targets(platform, groups)
    platform_covered = {}  # manifest -> findings a platform-upgrade issue of this plan covers
    # Findings no candidate release fixes (and not shadowed by an earlier import): an advised
    # override may cover them (plan_overrides). The not-fixed warnings wait for that decision.
    unreachable, not_fixed_notes = {}, []
    for (manifest, index), members in sorted(groups.items()):
        bom = platform['manifests'][manifest]['boms'][index]
        target, fixed = targets[(manifest, index)]
        newest = bom['candidates'][-1][0] if bom['candidates'] else None
        not_fixed = []
        for f in members:
            if f['fingerprint'] in fixed:
                continue
            name, line = f['component']['name'], platform_bom.major(bom['installed'])
            reach = [v for v, managed in bom['candidates'] if platform_bom.fixes(managed.get(name), f)]
            if f['fingerprint'] in shadowed:
                reason = shadowed[f['fingerprint']]
            elif not reach:
                unreachable.setdefault(manifest, []).append(f)
                reason = (f'no {line}.x release of {bom["artifactId"]} after {bom["installed"]} manages {name} at '
                          f'{f["component"]["fixedVersion"]} or later'
                          + (f' (the newest, {newest}, manages {platform_bom.managed_at(bom, newest, name)})'
                             if newest else ''))
            else:
                reason = (f'{bom["artifactId"]} {target} manages {name} {platform_bom.managed_at(bom, target, name)}; '
                          f'the releases that fix it ({reach[0]} first) fix fewer findings')
            not_fixed.append((f, reason))
        entry = {'manifest': manifest, 'bom': f'{bom["groupId"]}:{bom["artifactId"]}', 'from': bom['installed'],
                 'to': target, 'property': bom['property'], 'armed': False, 'covers': [],
                 'notFixed': [{'finding': f['id'], 'package': f['component']['name'], 'reason': r} for f, r in not_fixed]}
        not_fixed_notes += [(manifest, f, reason) for f, reason in not_fixed]
        if target is None:
            summary.append(entry)
            continue
        chosen = [f for f in members if f['fingerprint'] in fixed]
        armed = platform_gates(chosen, policy)
        if armed and not manifest_deliverable(project, manifest):
            armed = False
            warnings.append(f'{manifest}: platform upgrade not armed, ' + (
                'no project contract was given (--project-manifest)' if project is None else
                'the project contract protects the manifest (harnessGlobs) or does not publish it '
                '(publication allow/deny)'))
        issue = render_platform_upgrade(manifest, bom, target, chosen, not_fixed, policy, armed)
        if len(issue['body']) > MAX_BODY:
            # One issue cannot carry every covered marker: the findings keep the per-package path
            # (markers are never truncated, so an issue never silently drops a finding).
            warnings.append(f'{manifest}: platform upgrade to {target} not planned, its body would exceed '
                            f'{MAX_BODY} characters; its findings keep the per-package path')
            entry.update(to=None, notPlanned='body-size')
            summary.append(entry)
            continue
        issues.append(issue)
        covered |= fixed
        platform_covered.setdefault(manifest, []).extend(chosen)
        entry.update(armed=armed, covers=[f['id'] for f in chosen])
        summary.append(entry)
    override_issues, override_covered, override_summary, override_warnings = plan_overrides(
        unreachable, platform, policy, project, open_overrides or {}, platform_covered)
    issues += override_issues
    covered |= override_covered
    warnings += override_warnings
    for manifest, f, reason in not_fixed_notes:
        path = ('an advised override issue covers it' if f['fingerprint'] in override_covered
                else 'it keeps the per-package path')
        warnings.append(f'{manifest}: {f["component"]["name"]} is not fixed by a platform upgrade, {reason}; {path}')
    for (manifest, index), members in sorted(blocked.items()):
        bom = platform['manifests'][manifest]['boms'][index]
        coordinates = f'{bom["groupId"]}:{bom["artifactId"]}'
        number = open_upgrades[(manifest, coordinates)]
        reason = f'{coordinates} already has an open platform-upgrade issue #{number}'
        summary.append({'manifest': manifest, 'bom': coordinates, 'from': bom['installed'], 'to': None,
                        'property': bom['property'], 'armed': False, 'covers': [], 'notFixed': [],
                        'notPlanned': 'open-issue', 'openIssue': number,
                        'notCovered': [{'finding': f['id'], 'reason': reason} for f in members]})
        warnings += [f'{manifest}: not covered by a platform upgrade, {reason}; it keeps the per-package path'
                     for f in members]
    for manifest, items in sorted(skipped.items()):
        summary.append({'manifest': manifest, 'bom': None, 'notCovered': items})
        warnings += [f'{manifest}: not covered by a platform upgrade, {item["reason"]}; it keeps the per-package path'
                     for item in items]
    return issues, covered, summary, warnings, override_summary


def override_handoff(manifest, override, platform):
    """The exact instructions for an advised override: the one entry to add, and where."""
    group, artifact = override['bom'].split(':', 1)
    platform_coordinates = f'{platform["groupId"]}:{platform["artifactId"]}'
    return [
        f'This is a Maven advised dependency override in {_code(manifest)}. Add exactly this `<dependency>` as the '
        f'first entry of `<dependencyManagement><dependencies>`, before the {_code(platform_coordinates)} import:',
        '',
        '```xml',
        '<dependency>',
        f'  <groupId>{group}</groupId>',
        f'  <artifactId>{artifact}</artifactId>',
        f'  <version>{override["version"]}</version>',
        '  <type>pom</type>',
        '  <scope>import</scope>',
        '</dependency>',
        '```',
        '',
        f'Maven applies the first BOM import that manages a package, so this import must come before '
        f'{_code(platform_coordinates)}; importing the family BOM keeps every {_code(group)} artifact it manages on '
        f'{override["version"]} together. Change nothing else in {_code(manifest)}: no property, plugin, parent, '
        'dependency or other `<dependencyManagement>` entry, and no `<version>` for the vulnerable package itself. '
        'Verification accepts exactly this entry because this issue names it; any other change of the manifest is '
        'refused as a harness change. No other behavior change.',
    ]


def render_advised_override(manifest, override, platform, members, policy, armed, refusal=None):
    """One advised dependency override in one module (vuln_platform.advised_overrides, issue #1531).

    Like the other armed issues it carries no provider prose: coordinates, versions, identifiers and
    fixed templates only. Its marker names the manifest and the family BOM at the advised version;
    the verifier accepts exactly that pom.xml change for this issue."""
    module = platform_bom.module_dir(manifest)
    severity = schema.severity_max(f['severity'] for f in members)
    advisories = _advisories(members)
    group, artifact = override['bom'].split(':', 1)
    version = override['version']
    count = f'fixes {len(advisories)} advisor{"y" if len(advisories) == 1 else "ies"}'
    title = f'fix(deps): import {artifact} {version} ahead of {platform["artifactId"]} ({count})'
    if len(title) > 90:
        title = f'fix(deps): import {artifact} {version} ({count})'
    platform_coordinates = f'{platform["groupId"]}:{platform["artifactId"]}'
    table = [f'| Package | Severity | Installed | Fixed in | Managed by {platform["artifactId"]} {platform["installed"]} | '
             f'Managed by {artifact} {version} | Advisories |', '| --- | --- | --- | --- | --- | --- | --- |']
    for f in members:
        c = f['component']
        ids = f['identifiers']['ghsa'][:3] or f['identifiers']['cve'][:3]
        more = len(f['identifiers']['ghsa'] or f['identifiers']['cve']) - len(ids)
        table.append(f'| {_code(c["name"])} | {f["severity"]} | {c["versions"][0]} | {c["fixedVersion"]} | '
                     f'{platform_bom.managed_at(platform, platform["installed"], c["name"])} | '
                     f'{override["managed"].get(c["name"])} | '
                     f'{", ".join(ids) or "-"}{f" and {more} more" if more > 0 else ""} |')
    sources = sorted({f'{s["provider"]}/{s["tool"]}' for f in members for s in f['sources']})
    tests = ('' if module == '.' else module + '/') + 'src/test/java/'
    first = members[0]['component']
    lines = [
        f'Import the official BOM {_code(override["bom"])} at {version} in {_code(manifest)}, ahead of the platform BOM '
        f'{_code(platform_coordinates)}. The platform BOM manages {len(members)} vulnerable {_code(group)} package(s) '
        f'that the module does not declare (highest severity {severity}), and no '
        f'{platform_bom.major(platform["installed"])}.x release of it after {platform["installed"]} manages a fixed '
        f'version. The advisories state the fixed version, and {_code(override["bom"])} {version} manages it. The fix '
        'is an advised dependency override of the manifest plus a regression test, not a functional code change.',
        '',
        *override_handoff(manifest, override, platform),
        '',
        *(['## Compatibility', '',
           f'The intake filed this issue unarmed: {refusal.removeprefix("override not armed: ")}. Record a '
           'reviewed compatibility entry for these releases, or move the platform BOM to a release that manages '
           'the fixed version, before arming it.', ''] if refusal else []),
        '## Context',
        '',
        f'- Module: {_code(module)}',
        f'- Manifest: {_code(manifest)}',
        f'- Platform BOM: {_code(platform_coordinates)} {platform["installed"]}',
        f'- Override BOM: {_code(override["bom"])} {version}; it manages {override["packages"]} package(s), all in '
        f'the {_code(group)} group',
        f'- Severity: {severity}; reported by: {", ".join(sources)}. Advisory text is kept in the triage artifact.',
        '',
        *table,
        '',
        '## Acceptance criteria',
        '',
        f'- In {_code(manifest)}, `<dependencyManagement><dependencies>` gains exactly one entry, the '
        f'{_code(override["bom"])} import at {version} with `<type>pom</type>` and `<scope>import</scope>`, placed '
        f'before the {_code(platform_coordinates)} import, and nothing else in {_code(manifest)} changes.',
        f'- A regression test under {_code(tests)} needs no network and asserts that the {_code(first["name"])} '
        f'version on the test classpath (from its JAR manifest or Maven metadata) is {first["fixedVersion"]} or '
        f'later; it fails with {first["versions"][0]} and passes with {first["fixedVersion"]} or later.',
        f"- The {_code(module)} module's Maven build, including its existing tests and the new regression test, "
        'succeeds with the override.',
        f'- The change is limited to {_code(manifest)} and that regression test.',
        '',
        '## References',
        '',
        *_references(members),
        '',
        f'<!-- ai-sdlc-advised-override: {manifest} {override["bom"]}:{version} -->',
        *_markers(members),
    ]
    labels = list(policy['labels']['base']) + [policy['triggerLabel'] if armed else policy['labels']['dependency']]
    return {'title': _title(title), 'body': '\n'.join(lines) + '\n', 'labels': labels, 'armed': armed,
            'findings': [f['fingerprint'] for f in members], 'severity': severity, 'kind': 'advised-override'}


COMPATIBILITY_KEYS = frozenset(('platform', 'platformVersion', 'bom', 'version', 'evidence'))
EVIDENCE = re.compile(r'[^\x00-\x1f\x7f]{1,300}')


def compatibility_entry(entry):
    """Whether entry is a valid advisedOverride.compatible record: exactly COMPATIBILITY_KEYS, literal
    group:artifact coordinates, release versions, and a one-line evidence reference."""
    return (isinstance(entry, dict) and set(entry) == COMPATIBILITY_KEYS
            and all(isinstance(entry[k], str) for k in COMPATIBILITY_KEYS)
            and all(platform_bom.PACKAGE.fullmatch(entry[k]) for k in ('platform', 'bom'))
            and all(release_version(entry[k]) for k in ('platformVersion', 'version'))
            and bool(EVIDENCE.fullmatch(entry['evidence'])) and bool(entry['evidence'].strip()))


def override_compatibility(override, policy):
    """None when the override may be armed as far as the platform's dependents go, else why not.

    override['dependents'] (vuln_platform.override_dependents_of) lists each BOM import of the module
    whose installed release manages an artifact built against the family (advisedOverride.dependents).
    Each needs an advisedOverride.compatible entry naming exactly that platform release, the family
    BOM and the version to import; nothing else (Maven precedence, the family BOM's own checks) is
    evidence that the platform's extensions still work against the moved family."""
    group = override['bom'].split(':', 1)[0]
    known = {(e['platform'], e['platformVersion'], e['bom'], e['version'])
             for e in policy['advisedOverride']['compatible']}
    for dependent in override.get('dependents') or []:
        if dependent['platform'] is None:
            return (f'override not armed: {dependent["reason"]}, so whether a platform BOM manages an artifact '
                    f'built against {group} cannot be checked')
        if (dependent['platform'], dependent['platformVersion'], override['bom'], override['version']) in known:
            continue
        artifacts = dependent['artifacts']
        more = f' (and {len(artifacts) - 1} more)' if len(artifacts) > 1 else ''
        return (f'override not armed: {dependent["platform"].split(":", 1)[1]} {dependent["platformVersion"]} '
                f'manages {artifacts[0]}{more}, which depends on {group} internals; no compatibility evidence '
                f'for {override["bom"].split(":", 1)[1]} {override["version"]} (advisedOverride.compatible)')
    return None


def override_gates(members, policy):
    """The advisedOverride gates on top of the dependencyTrigger ones (platform_gates): enabled, the
    highest covered severity at advisedOverride.minSeverity (instead of dependencyTrigger's), and every
    source of every covered finding in advisedOverride.allowedSources too."""
    rule = policy['advisedOverride']
    return (rule['enabled'] and platform_gates(members, policy, rule['minSeverity'])
            and all(f'{s["provider"]}/{s["tool"]}' in rule['allowedSources'] for f in members for s in f['sources']))


def plan_overrides(unreachable, platform, policy, project, open_overrides, platform_covered=None):
    """Advised overrides for the findings no candidate release of their platform BOM fixes.

    unreachable is {manifest: [finding, ...]} from plan_platform (pending findings only). Returns
    (issues, covered fingerprints, summary, warnings). An override is planned per manifest and family
    BOM that vuln_platform.advised_overrides read, covering its pending findings, at the version
    vuln_platform.select_override derives from exactly those findings (reason None);
    it is armed only under override_compatibility, override_gates and the project contract, otherwise
    filed unarmed with a warning (a compatibility refusal is also the summary entry's refusal and a
    section of the issue body). While an open advised-override issue reserves the manifest and BOM,
    none is planned and the findings keep the per-package path with a reason. platform_covered is {manifest: [finding, ...]}
    covered by this plan's platform-upgrade issues: the override is imported ahead of the platform BOM,
    so it would select the version of every package it manages, and it is not planned when it manages
    a package one of those issues covers (that issue's fix would no longer be the platform BOM's)."""
    issues, covered, summary, warnings = [], set(), [], []
    if not policy['advisedOverride']['enabled']:
        return issues, covered, summary, warnings
    for manifest, findings in sorted(unreachable.items()):
        context = platform['manifests'][manifest]
        pending = {f['fingerprint']: f for f in findings}
        for coordinates, family in sorted((context.get('overrides') or {}).items()):
            members = [pending[fp] for fp in family['findings'] if fp in pending]
            if not members:
                continue
            # The version comes from the covered (pending) findings only, and the issue is armed only
            # when every one of them passes the gates, so a filtered or ungated finding never moves it.
            override = platform_bom.select_override(family, members)
            names = ', '.join(sorted({f['component']['name'] for f in members}))
            entry = {'manifest': manifest, 'bom': coordinates, 'version': override['version'], 'armed': False,
                     'covers': [], 'reason': override['reason'], 'refusal': None}
            summary.append(entry)
            number = open_overrides.get((manifest, coordinates))
            if override['reason'] is None and number is not None:
                entry['reason'] = f'{coordinates} already has an open advised-override issue #{number}'
            # Membership, not value: a package the BOM manages at an unknown version still takes
            # precedence over the platform BOM, so it clashes like a literal one.
            clashes = sorted({f['component']['name'] for f in (platform_covered or {}).get(manifest, [])
                              if f['component']['name'] in override['familyManaged']})
            if entry['reason'] is None and clashes:
                entry['reason'] = (f'a platform upgrade in this plan covers {clashes[0]}, which {coordinates} '
                                   f'{override["version"]} would also select ahead of the platform BOM')
            if entry['reason'] is not None:
                warnings.append(f'{manifest}: no advised override for {names}, {entry["reason"]}; '
                                'it keeps the per-package path')
                continue
            index, _ = platform_bom.assign(members[0], context)
            bom = context['boms'][index]
            # Filed but never armed when a platform BOM manages an artifact built against the family and
            # no reviewed entry says the two releases work together: Maven precedence alone moves the
            # family under the platform's extensions (a NoSuchMethodError at start, not a build error).
            refusal = override_compatibility(override, policy)
            armed = refusal is None and override_gates(members, policy)
            if refusal is not None:
                entry['refusal'] = refusal
                warnings.append(f'{manifest}: advised override for {names} {refusal}')
            elif armed and not manifest_deliverable(project, manifest):
                armed = False
                warnings.append(f'{manifest}: advised override not armed, ' + (
                    'no project contract was given (--project-manifest)' if project is None else
                    'the project contract protects the manifest (harnessGlobs) or does not publish it '
                    '(publication allow/deny)'))
            elif not armed:
                warnings.append(f'{manifest}: advised override for {names} not armed, a source is not in '
                                'advisedOverride.allowedSources or the dependencyTrigger gates do not hold')
            issue = render_advised_override(manifest, override, bom, members, policy, armed, refusal)
            if len(issue['body']) > MAX_BODY:
                entry['reason'] = 'body-size'
                warnings.append(f'{manifest}: advised override not planned, its body would exceed {MAX_BODY} '
                                'characters; its findings keep the per-package path')
                continue
            issues.append(issue)
            covered |= {f['fingerprint'] for f in members}
            entry.update(armed=armed, covers=[f['id'] for f in members])
    return issues, covered, summary, warnings


def release_version(version):
    """project.ReleaseVersion: a literal release, never a snapshot, range, property or meta version."""
    upper = version.upper()
    return (bool(RELEASE_VERSION.fullmatch(version)) and not TIMESTAMPED_SNAPSHOT.search(version)
            and 'SNAPSHOT' not in upper and upper not in ('LATEST', 'RELEASE'))


def parse_advised_override(body):
    """The override an issue body names, as project.ParseAdvisedOverride reads it: {'manifest',
    'groupId', 'artifactId', 'version'}, or None unless the body holds the marker prefix exactly
    once, on a line of its own (lines split on LF, one trailing CR dropped) that is exactly the
    marker grammar, naming a clean path to a pom.xml and a literal release."""
    if not isinstance(body, str) or body.count(OVERRIDE_PREFIX) != 1:
        return None
    for line in body.split('\n'):
        line = line[:-1] if line.endswith('\r') else line
        if OVERRIDE_PREFIX not in line:
            continue
        m = OVERRIDE_MARKER.fullmatch(line)
        if m is None:
            return None
        manifest, group, artifact, version = m.groups()
        if not (clean_path(manifest) and posixpath.basename(manifest) == 'pom.xml' and release_version(version)
                and OVERLAY_COORDINATE.fullmatch(group) and OVERLAY_COORDINATE.fullmatch(artifact)):
            return None
        return {'manifest': manifest, 'groupId': group, 'artifactId': artifact, 'version': version}
    return None


def existing_advised_overrides(issues, login=None):
    """(manifest, group:artifact) -> issue number of each open advised-override issue, exactly as
    existing_platform_upgrades: an open one reserves its manifest and family BOM, a closed one
    nothing, and with a login only that account's issues count. Only a marker the verifier accepts
    (parse_advised_override) reserves: an issue the verifier would refuse cannot deliver the override,
    so it must not suppress a valid one."""
    found = {}
    for issue in issues:
        if not isinstance(issue, dict) or 'pull_request' in issue or type(issue.get('number')) is not int:
            continue
        if issue.get('state') != 'open':
            continue
        if login is not None and ((issue.get('user') or {}).get('login') or '').lower() != login.lower():
            continue
        override = parse_advised_override(issue.get('body') or '')
        if override is not None:
            found.setdefault((override['manifest'], f'{override["groupId"]}:{override["artifactId"]}'),
                             issue['number'])
    return found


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


def existing_platform_upgrades(issues, login=None):
    """(manifest, group:artifact) -> issue number of each open platform-upgrade issue.

    An open platform-upgrade issue reserves its manifest and BOM: a second open issue for them
    would ask to change the same installed BOM version, so plan excludes the BOM while the issue
    is open. A closed one reserves nothing — its findings keep their own markers and a new upgrade
    may be planned. With a login, only issues authored by that account count, exactly as with the
    finding markers."""
    found = {}
    for issue in issues:
        if not isinstance(issue, dict) or 'pull_request' in issue or type(issue.get('number')) is not int:
            continue
        if issue.get('state') != 'open':
            continue
        if login is not None and ((issue.get('user') or {}).get('login') or '').lower() != login.lower():
            continue
        for manifest, bom in PLATFORM_MARKER.findall(issue.get('body') or ''):
            if clean_path(manifest) and platform_bom.PACKAGE.fullmatch(bom):
                found.setdefault((manifest, bom), issue['number'])
    return found


def label_names(issue):
    """The label names of a GitHub issue object, or None when its labels cannot all be read.

    Strict, because the re-plan replaces an issue's labels: every element must be a label object
    with a non-empty string name. A missing or non-list labels field, or any other element (null,
    an object without a name, a non-string or empty name, a plain string), makes the whole list
    unreadable instead of being dropped, so no label whose identity was not verified is ever
    discarded by an update."""
    labels = issue.get('labels') if isinstance(issue, dict) else None
    if not isinstance(labels, list):
        return None
    names = []
    for label in labels:
        if not isinstance(label, dict) or not isinstance(label.get('name'), str) or not label['name']:
            return None
        names.append(label['name'])
    return names


def _trusted(issue, login):
    return (isinstance(issue, dict) and 'pull_request' not in issue and type(issue.get('number')) is int
            and isinstance(issue.get('user'), dict) and isinstance(issue['user'].get('login'), str)
            and issue['user']['login'].lower() == login.lower())


def _text(issue, key):
    value = issue.get(key) if isinstance(issue, dict) else None
    return value if isinstance(value, str) else ''


def issue_markers(issue):
    """The finding markers of an issue body, as a set."""
    return set(MARKER.findall(_text(issue, 'body')))


def snapshot(issue):
    """A digest of an issue's title and body as listed: an update applies only while the issue is
    still exactly this text (update), so a maintainer's edit since the listing is never overwritten."""
    # surrogatepass: a lone surrogate (an escaped U+D800 in the JSON) still digests, to bytes no valid text has.
    raw = json.dumps([_text(issue, 'title'), _text(issue, 'body')], ensure_ascii=False).encode('utf-8', 'surrogatepass')
    return hashlib.sha256(raw).hexdigest()


def replannable(issue, policy):
    """A first filter for re-planning (issue #1542): open, authored by the intake account (policy
    intakeLogin; never without one), carrying the unarmed label the intake files with
    (labels.dependency or labels.triage), without the trigger label, and with at least one finding
    marker. Labels alone are not evidence: anyone who can edit labels can set them, so update also
    verifies the issue's label history (label_history_refusal) before any change."""
    login = policy['intakeLogin']
    if not login or not _trusted(issue, login) or issue.get('state') != 'open':
        return False
    names = label_names(issue)
    if names is None:
        return False
    labels = set(names)
    unarmed = {policy['labels']['dependency'], policy['labels']['triage']}
    return policy['triggerLabel'] not in labels and bool(labels & unarmed) and bool(issue_markers(issue))


def marker_owners(existing_issues, policy):
    """Fingerprint -> the numbers of every intake-account issue (open or closed) carrying its marker."""
    login = policy['intakeLogin']
    owners = {}
    if login:
        for issue in existing_issues:
            if _trusted(issue, login):
                for fp in issue_markers(issue):
                    owners.setdefault(fp, set()).add(issue['number'])
    return owners


def replan_candidates(existing_issues, policy):
    """Issue number -> issue of each replannable issue whose every marker only that issue carries."""
    owners = marker_owners(existing_issues, policy)
    return {issue['number']: issue for issue in existing_issues if replannable(issue, policy)
            and all(owners.get(fp) == {issue['number']} for fp in issue_markers(issue))}


def replan_scope(issue, fingerprints):
    """How a report holding fingerprints covers a re-plan candidate's markers (issues #1542, #1547), the one
    rule shared by plan and the remediation trigger's preflight:
    - 'replan' when the report holds every marker: the issue may be updated in place as one armed issue;
    - 'split' when it holds only some: updating in place would drop the findings it does not hold, so only a
      split may apply (the armed subset moves to a new issue, the rest stays on this one);
    - None when it holds none of them."""
    markers = issue_markers(issue)
    held = markers & set(fingerprints)
    if not held:
        return None
    return 'replan' if held == markers else 'split'


SPLIT_TITLE = re.compile(r'(fix\(deps\): update |security: assess )([0-9]+)( )')


def split_rendering(existing, moved, issue, by_fingerprint):
    """The title and body of an unarmed issue once the findings moved (fingerprints) leave it for the new
    armed issue (the planned issue), or None when its text cannot be rewritten safely.

    The issue keeps findings this report does not hold, so it cannot be rendered again from findings: its
    text is kept as filed, each moved marker line (exactly one full line each) is removed, a note naming
    the moved packages and the new issue is put first, and a counted title (the dependency renderers'
    "update N ..." and "assess N ...") gets the remaining count. Labels are left alone: it stays unarmed."""
    title, body = _text(existing, 'title'), _text(existing, 'body')
    lines = body.split('\n')
    for fp in moved:
        line = f'<!-- ai-sdlc-finding: {fp} -->'
        if lines.count(line) != 1 or body.count(line) != 1:
            return None
        lines.remove(line)
    remaining = len(issue_markers(existing)) - len(moved)
    names = sorted({by_fingerprint[fp]['component'].get('name') or by_fingerprint[fp]['component'].get('path')
                    or 'a finding' for fp in moved})
    note = (f'> Split by the vulnerability intake: a later report arms {len(moved)} finding(s) of this issue '
            f'({", ".join(_code(n) for n in names)}). They moved to a new armed issue, '
            f'"{schema.clean_text(issue["title"], 90)}" (linked in a comment below). This issue keeps the '
            f'{remaining} finding(s) whose markers remain at its end; the text below about the moved package(s) '
            'is kept as filed and no longer applies here.')
    rewritten = note + '\n\n' + '\n'.join(lines)
    match = SPLIT_TITLE.match(title)
    if match and int(match.group(2)) == remaining + len(moved):
        title = match.group(1) + str(remaining) + match.group(3) + title[match.end():]
    if len(rewritten) > MAX_BODY or issue_markers({'body': rewritten}) != issue_markers(existing) - set(moved):
        return None
    return {'title': title, 'body': rewritten}


def may_arm(finding, policy):
    """A cheap, conservative test of whether an enabled policy path could arm one finding: the code
    trigger, the per-package upgrade, or the platform-upgrade and advised-override gates of the finding
    alone. The project contract and the BOM analysis are left to plan, so True means "plan may arm it"
    (the remediation trigger's de-duplication preflight runs the intake then) and False means no
    path can."""
    if finding['category'] == 'code':
        return triggers(finding, policy)
    if dependency_triggers(finding, policy):
        return True
    if not (policy['platformUpgrade']['enabled'] and platform_bom.eligible(finding)):
        return False
    return platform_gates([finding], policy) or override_gates([finding], policy)


def merged_labels(current, rendered, policy):
    """The labels of an updated issue: the rendered ones plus every current label, without the intake's
    unarmed labels (labels.dependency, labels.triage) that the armed rendering replaces. current is the
    issue as read just before the update, never the listing."""
    dropped = {policy['labels']['dependency'], policy['labels']['triage']} - set(rendered)
    return list(dict.fromkeys(list(rendered) + [n for n in current if n not in dropped]))


def priority(findings, instances=None):
    """The remediation priority of an issue or advisory from its findings' exploitation signals (issue #1569).

    The order, documented in docs/architecture/vulnerability-intake.md, is: in the CISA KEV catalog first,
    then the highest FIRST EPSS percentile (a missing score ranks below every known one), then the highest
    severity, then the deployed instance count where it is known (the remediation trigger's exposures).
    Findings without signals rank as not listed and unscored, so without snapshots the order is the
    severity order the intake always used."""
    listed = sorted({f['exploitation']['kev']['cve'] for f in findings
                     if (f.get('exploitation') or {}).get('kev') and f['exploitation']['kev']['inCatalog']})
    scored = [f['exploitation']['epss'] for f in findings if (f.get('exploitation') or {}).get('epss')]
    top = min(scored, key=lambda e: (-e['percentile'], -e['score'], e['cve'])) if scored else None
    severity = schema.severity_max(f['severity'] for f in findings)
    parts = ([f'in the CISA KEV catalog ({", ".join(listed[:3])})'] if listed else ['not in the CISA KEV catalog']) + (
        [f'EPSS percentile {top["percentile"]:.5f} (score {top["score"]:.5f}, {top["cve"]})'] if top else ['no EPSS score'])
    parts.append(f'severity {severity}')
    if instances is not None:
        parts.append(f'{instances} deployed instance(s)')
    return {'kev': bool(listed), 'kevCves': listed[:10], 'epss': top['score'] if top else None,
            'epssPercentile': top['percentile'] if top else None, 'epssCve': top['cve'] if top else None,
            'severity': severity, 'instances': instances, 'reason': '; '.join(parts)}


def priority_key(value):
    """The sort key of a priority (ascending is most urgent first)."""
    return (not value['kev'], -(value['epssPercentile'] if value['epssPercentile'] is not None else -1.0),
            -schema.SEVERITY_RANK[value['severity']], -(value['instances'] or 0))


def _signal_line(finding):
    block = finding['exploitation']
    name = finding['component'].get('name') or finding['component'].get('path')
    kev, epss = block['kev'], block['epss']
    if kev is None:
        kev_text = f'CISA KEV unknown ({block["kevReason"]})'
    elif kev['inCatalog']:
        kev_text = (f'CISA KEV lists {kev["cve"]} since {kev["dateAdded"]}, remediation due {kev["dueDate"]}, '
                    f'known ransomware campaign use {kev["knownRansomwareCampaignUse"]}')
    else:
        kev_text = 'not in the CISA KEV catalog'
    if epss is None:
        epss_text = f'FIRST EPSS unknown ({block["epssReason"]})'
    else:
        epss_text = f'FIRST EPSS {epss["score"]:.5f}, percentile {epss["percentile"]:.5f} ({epss["cve"]})'
    return f'- {_code(name)}: {kev_text}; {epss_text}.'


def exploitation_section(findings, signals, policy):
    """The issue body section on exploitation signals: priority, per-finding scores, the snapshots, and the
    exploitation gate's result when it is enabled. Only validated numbers, dates, identifiers and fixed
    text: no snapshot text reaches an issue."""
    enriched = [f for f in findings if 'exploitation' in f]
    rule = policy['exploitationGate']
    if not enriched and not rule['enabled']:
        return []
    lines = ['## Exploitation signals', '']
    if enriched:
        lines.append(f'- Priority: {priority(enriched)["reason"]}.')
        for finding in enriched[:16]:
            lines.append(_signal_line(finding))
        if len(enriched) > 16:
            lines.append(f'- … and {len(enriched) - 16} more findings in the triage artifact.')
    if signals:
        snapshots = []
        if signals['epss']:
            model = f'model {signals["epss"]["modelVersion"]}, ' if signals['epss']['modelVersion'] else ''
            snapshots.append(f'FIRST EPSS {model}scores of {signals["epss"]["scoreDate"]}')
        if signals['kev']:
            snapshots.append(f'CISA KEV catalog {signals["kev"]["catalogVersion"]}')
        lines.append(f'- Snapshots: {"; ".join(snapshots)}.')
    if rule['enabled']:
        held = exploitation_gate(findings, policy)
        lines.append(f'- Exploitation gate: {held}; an issue that does not meet it is never armed.' if held else
                     f'- Exploitation gate: met (arming requires a finding {gate_criteria(rule)}).')
    return lines + ['']


def _with_section(body, section):
    """The body with the exploitation section placed before its acceptance criteria."""
    if not section:
        return body
    marker = '## Acceptance criteria\n'
    head, found, tail = body.partition(marker)
    if not found:
        return body
    text = head + '\n'.join(section) + '\n' + marker + tail
    if len(text) > MAX_BODY:
        # A body near the bound (a large platform upgrade) keeps the priority, snapshots and gate lines only.
        section = [line for line in section if not line.startswith(('- `', '- …'))]
        section.insert(-1, '- Per-finding scores are in the findings artifact.')
        text = head + '\n'.join(section) + '\n' + marker + tail
    return text


def plan(document, existing_issues, policy, project=None, platform=None):
    """The issues to create, the issues to update, in priority order, and what was skipped and why.

    With the repository's AI-SDLC project contract, a dependency upgrade is
    armed only when the contract lets the factory change and publish the
    manifest; otherwise it is filed unarmed with a warning. With a platform
    context (vuln_platform.prepare), BOM-managed Maven findings of a module
    are covered by one platform upgrade per module and BOM instead.

    Re-planning (issue #1542): an open issue the intake account filed unarmed
    blocks re-filing its findings, as every filed issue does. The plan lists
    it under updates, with the issue number and a snapshot of its listed
    title and body, only when all of these hold:
    - it passes replannable;
    - no other intake issue carries any of its markers;
    - the report holds a finding for every one of its markers;
    - the policy and the contract now arm exactly those findings as one issue.
    Splitting (issue #1547): when the report holds only some of the issue's
    markers and passes every other rule above, updating it in place would
    drop the findings the report does not hold. When the findings it holds
    plan exactly one armed issue, the plan lists a split instead: the moved
    findings (that armed issue's), the armed issue to file for them, and the
    issue's rewritten title and body without their markers (split_rendering).
    split applies it under the same checks as update: it rewrites the issue
    first, then files the armed issue. When the findings it holds plan no
    armed issue, the issue stays filed silently, as above; any other refusal
    is a warning.
    The update is the rendering a new armed issue gets. update applies it
    only after verifying the issue's label history and that the issue did not
    change since the listing. The updates and the new issues are then
    planned together: an update is kept only when the joint plan holds it as
    exactly one armed issue and leaves the new issues as they are, so the
    joint BOM precedence rules hold across them (fail closed, with a
    warning); splits join that check with the issue as rewritten. Updates
    count towards maxIssuesPerRun after the new issues, and splits after
    the updates."""
    result = _plan(document, existing_issues, policy, project, platform)
    result['updates'], result['splits'] = [], []
    candidates = replan_candidates(existing_issues, policy)
    if not candidates:
        return result
    by_fingerprint = {f['fingerprint']: f for f in document['findings']}
    unbounded = dict(policy, maxIssuesPerRun=10 ** 6)  # comparisons only; the run limit applies below
    accepted = {}
    for number, existing in sorted(candidates.items()):
        markers = issue_markers(existing)
        scope = replan_scope(existing, by_fingerprint)
        if scope is None:
            continue
        held = markers & set(by_fingerprint)
        members = [f for f in document['findings'] if f['fingerprint'] in held]
        others = [i for i in existing_issues if not (isinstance(i, dict) and i.get('number') == number)]
        if scope == 'replan':
            # A first, per-issue filter: alone, the re-plan must be exactly one armed issue of its findings.
            sub = _plan(dict(document, findings=members), others, dict(policy, maxIssuesPerRun=2), project, platform)
            if len(sub['issues']) == 1 and sub['issues'][0]['armed'] and set(sub['issues'][0]['findings']) == markers:
                accepted[number] = (existing, markers, None)
            continue
        # A split (issue #1547): the report lacks some of the issue's findings, so an update in place would
        # drop them. Alone, the findings it holds must plan exactly one armed issue; those move to a new issue.
        sub = _plan(dict(document, findings=members), others, unbounded, project, platform)
        armed = [i for i in sub['issues'] if i['armed']]
        if not armed:
            continue  # nothing to arm: the issue stays filed, as an issue the report fully holds does
        coverage = f'it also covers findings this report does not hold ({len(markers - held)} of {len(markers)})'
        if len(armed) != 1 or not set(armed[0]['findings']) <= held:
            result['warnings'].append(f'#{number}: not re-planned, {coverage}, and the findings it holds are '
                                      'not one armed issue')
            continue
        moved = set(armed[0]['findings'])
        rewritten = split_rendering(existing, moved, armed[0], by_fingerprint)
        if rewritten is None:
            result['warnings'].append(f'#{number}: not re-planned, {coverage}, and its text cannot be split '
                                      '(each moved marker must be exactly one line of its body)')
            continue
        accepted[number] = (existing, moved, rewritten)
    updates, splits = [], []
    if accepted:
        # Joint check: the accepted re-plans, the splits and the new issues are planned together, so the joint
        # precedence rules apply across them (an earlier BOM import upgraded by one issue may manage the
        # package another issue's later BOM would fix; vuln_issues._platform_targets). The joint plan lists
        # each re-planned issue as gone and each split issue as rewritten, exactly as the next run would see
        # them. Each re-plan and each split must be exactly one armed issue of the joint plan, and the rest
        # of the joint plan must be the plan without them; one that fails is refused (fail closed) and the
        # check repeats.
        baseline = _canonical(_plan(document, existing_issues, unbounded, project, platform)['issues'])
        while accepted:
            listed = []
            for issue in existing_issues:
                number = issue.get('number') if isinstance(issue, dict) else None
                if number not in accepted:
                    listed.append(issue)
                elif accepted[number][2] is not None:
                    listed.append(dict(issue, **accepted[number][2]))
            joint = _plan(document, listed, unbounded, project, platform)
            matched = {}
            for number, (_, target, _) in accepted.items():
                found = [i for i in joint['issues'] if i['armed'] and set(i['findings']) == target]
                if len(found) == 1:
                    matched[number] = found[0]
            failing = sorted(set(accepted) - set(matched))
            if failing:
                for number in failing:
                    result['warnings'].append(f'#{number}: not re-planned, planned together with the other issues '
                                              'of this run its findings are not one armed issue')
                    del accepted[number]
                continue
            used = {id(i) for i in matched.values()}
            if _canonical([i for i in joint['issues'] if id(i) not in used]) != baseline:
                for number in sorted(accepted):
                    result['warnings'].append(f'#{number}: not re-planned, together with the other re-plans it would '
                                              'change the plan of the new issues')
                accepted = {}
                break
            for number, (existing, target, rewritten) in sorted(accepted.items()):
                if rewritten is None:
                    updates.append(dict(matched[number], number=number, snapshot=snapshot(existing)))
                else:
                    splits.append({'number': number, 'snapshot': snapshot(existing),
                                   'markers': sorted(issue_markers(existing)), 'findings': sorted(target),
                                   'title': rewritten['title'], 'body': rewritten['body'],
                                   'issue': matched[number]})
            break
    budget = max(policy['maxIssuesPerRun'] - len(result['issues']), 0)
    result['deferred'] += [{'title': u['title'], 'findings': u['findings'], 'update': u['number']}
                           for u in updates[budget:]]
    result['updates'] = updates[:budget]
    budget = max(budget - len(result['updates']), 0)
    result['deferred'] += [{'title': s['issue']['title'], 'findings': s['findings'], 'split': s['number']}
                           for s in splits[budget:]]
    result['splits'] = splits[:budget]
    replanned = {fp: u['number'] for u in result['updates'] for fp in u['findings']}
    split = {fp: s['number'] for s in result['splits'] for fp in s['findings']}
    ids = {f['id']: f['fingerprint'] for f in document['findings']}
    for item in result['skipped']:
        fp = ids.get(item['finding'])
        if fp in replanned:
            item['reason'] = (f'already filed as #{replanned[fp]} (open, unarmed); planned as an armed update, '
                              'applied only after its label history is verified')
        elif fp in split:
            item['reason'] = (f'already filed as #{split[fp]} (open, unarmed) with findings this report does not '
                              'hold; planned as a split into a new armed issue, applied only after its label '
                              'history is verified')
    return result


def _canonical(planned):
    """A planned issue list as a comparable value (order-independent)."""
    return sorted((i['title'], i['body'], tuple(i['findings']), i['armed'], tuple(i['labels'])) for i in planned)


def _plan(document, existing_issues, policy, project=None, platform=None):
    schema.validate_document(document)
    if project is not None:
        validate_project(project)
    known = existing_fingerprints(existing_issues, policy['intakeLogin'])
    warnings = [] if policy['intakeLogin'] else [
        'intakeLogin is not set: de-duplication markers are trusted from any issue author']
    warnings += (platform or {}).get('warnings', [])
    pending = [f for f in document['findings'] if f['fingerprint'] not in known
               and schema.severity_at_least(f['severity'], policy['minSeverity'])]
    platform_issues, covered, platform_summary, platform_warnings, override_summary = plan_platform(
        [f for f in pending if f['category'] == 'dependency'], platform, policy, project,
        existing_platform_upgrades(existing_issues, policy['intakeLogin']),
        existing_advised_overrides(existing_issues, policy['intakeLogin']))
    warnings += platform_warnings
    skipped, code, upgrades, deps = [], [], [], {}
    for finding in document['findings']:
        if finding['fingerprint'] in known:
            skipped.append({'finding': finding['id'], 'reason': f'already filed as #{known[finding["fingerprint"]]["number"]}'
                                                                f' ({known[finding["fingerprint"]]["state"]})'})
        elif not schema.severity_at_least(finding['severity'], policy['minSeverity']):
            skipped.append({'finding': finding['id'], 'reason': f'severity {finding["severity"]} below policy minimum'})
        elif finding['fingerprint'] in covered:
            continue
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
    issues = ([render_code(f, policy) for f in code] + [render_dependency_upgrade(f, policy) for f in upgrades]
              + platform_issues)
    for (ecosystem, manifest, fixable), members in sorted(deps.items()):
        members.sort(key=lambda f: (priority_key(priority([f]))[:3], f['component']['name']))
        if not fixable:
            issues.append(render_unfixable(manifest, ecosystem, members, policy))
            continue
        size = policy['dependencyGroupSize']
        for start in range(0, len(members), size):
            issues.append(render_dependencies(manifest, ecosystem, members[start:start + size], policy))
    # Priority order (issue #1569): armed first, then KEV, EPSS percentile and severity (priority_key). Without
    # exploitation signals this is the armed-then-severity order the intake always used.
    by_fingerprint = {f['fingerprint']: f for f in document['findings']}
    signals = document.get('signals')
    for issue in issues:
        members = [by_fingerprint[fp] for fp in issue['findings'] if fp in by_fingerprint]
        issue['body'] = _with_section(issue['body'], exploitation_section(members, signals, policy))
        if signals:
            issue['priority'] = dict(priority(members), severity=issue['severity'])
            held = exploitation_gate(members, policy)
            if held:
                issue['priority']['gate'] = held
    issues.sort(key=lambda i: (not i['armed'], *priority_key(i.get('priority') or priority([], None) | {
        'severity': i['severity']}), i['kind'], i['title']))
    deferred = issues[policy['maxIssuesPerRun']:]
    issues = issues[:policy['maxIssuesPerRun']]
    for issue in issues:
        if len(issue['body']) > MAX_BODY:
            raise PolicyError('Rendered issue body exceeds the bound')
    result = {'schema': PLAN_SCHEMA, 'repository': document['repository'], 'issues': issues,
              'deferred': [{'title': i['title'], 'findings': i['findings']} for i in deferred], 'skipped': skipped,
              'warnings': warnings, 'platform': platform_summary, 'overrides': override_summary}
    if signals:
        result['signals'] = signals
    return result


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


MAX_EVENT_PAGES = 5


def label_history_refusal(events, issue, policy):
    """Why an issue's history is not trusted evidence that the intake filed it unarmed and it was never
    armed, or None. The labeled and unlabeled events are replayed in order:
    - each must be the intake account's, with a non-empty label name;
    - the trigger label must never have been added;
    - a label is added only while absent and removed only while present (an unlabeled event without
      an earlier labeled one is inconsistent);
    - the labels the replay leaves in effect must be exactly the issue's labels, so every current
      label, the qualifying unarmed label included, was applied by the intake account and not removed
      since, and no label is present without its labeled event.
    Every event must have the shape the check reads; anything else refuses."""
    login = policy['intakeLogin'].lower()
    if not _trusted(issue, policy['intakeLogin']):
        return 'not created by the intake account'
    if not isinstance(events, list):
        return 'the issue history is not a list'
    in_effect = set()
    for event in events:
        if not isinstance(event, dict) or not isinstance(event.get('event'), str):
            return 'the issue history holds an unreadable event'
        if event['event'] not in ('labeled', 'unlabeled'):
            continue
        actor, label = event.get('actor'), event.get('label')
        if (not isinstance(actor, dict) or not isinstance(actor.get('login'), str)
                or not isinstance(label, dict) or not isinstance(label.get('name'), str) or not label['name']):
            return 'the issue history holds an unreadable label event'
        name = label['name']
        if actor['login'].lower() != login:
            return 'a label was changed by another account'
        if event['event'] == 'labeled':
            if name == policy['triggerLabel']:
                return 'the trigger label was added before'
            if name in in_effect:
                return 'the label history is inconsistent (a label added twice)'
            in_effect.add(name)
        else:
            if name not in in_effect:
                return 'the label history is inconsistent (a label removed without being added)'
            in_effect.discard(name)
    current = label_names(issue)
    if current is None:
        return 'the issue labels are unreadable (an element without a non-empty string name)'
    if len(set(current)) != len(current) or set(current) != in_effect:
        return 'the label history does not account for the current labels'
    unarmed = {policy['labels']['dependency'], policy['labels']['triage']}
    if not in_effect & unarmed:
        return 'no unarmed label applied by the intake account is in effect'
    return None


def _update_refusal(current, item, policy, number, markers=None):
    """Why the issue as read now no longer qualifies for its planned update (or split), or None. markers:
    the markers the issue must still carry exactly (default: the planned findings)."""
    if isinstance(current, dict) and label_names(current) is None:
        return 'the issue labels are unreadable (an element without a non-empty string name)'
    if not (replannable(current, policy) and current.get('number') == number):
        return 'the issue is no longer open, unarmed and the intake account\'s'
    if snapshot(current) != item.get('snapshot'):
        return 'the title or body changed since the listing'
    if issue_markers(current) != set(item['findings'] if markers is None else markers):
        return 'its markers are not the planned findings'
    return None


def _history_refusal(client, path, current, policy):
    """Read the issue's label history (bounded) and check it against current (label_history_refusal).
    Returns (reason, events); a history that cannot be read refuses."""
    try:
        events = client.get_pages(f'{path}/events?per_page=100', max_pages=MAX_EVENT_PAGES)
    except (RuntimeError, OSError, ValueError) as error:  # vuln_fetch.FetchError is a RuntimeError
        return f'its label history is not readable ({error.__class__.__name__})', None
    return label_history_refusal(events, current, policy), events


def _verified_read(client, path, item, policy, number, markers=None):
    """The read, history and re-read sequence update and split share. Returns (reason, current): reason None
    when the issue, as last read (current), may be written; see update for the sequence and its windows."""
    current = client.get_json(path)
    reason = _update_refusal(current, item, policy, number, markers)
    if reason is None:
        reason, _ = _history_refusal(client, path, current, policy)
    if reason is None:
        current = client.get_json(path)
        reason = _update_refusal(current, item, policy, number, markers)
        if reason is None:
            reason, events = _history_refusal(client, path, current, policy)
        if reason is None:
            # The second pagination takes up to MAX_EVENT_PAGES requests: read the issue once more
            # right before the PATCH and check it, and the history just read, against that read.
            current = client.get_json(path)
            reason = (_update_refusal(current, item, policy, number, markers)
                      or label_history_refusal(events, current, policy))
        if reason is not None:
            reason = 'changed while its history was read: ' + reason
    return reason, current


def update(client, repository, issue_plan, policy):
    """Apply the planned re-plans (plan updates). Each issue is updated only when:
    - read again, it is still replannable and still exactly the listed title and body (plan snapshot),
      so a maintainer's edit since the listing is never overwritten, and its markers are still exactly
      the planned findings;
    - its label history (issue events, bounded) is trusted evidence that the intake filed it unarmed
      and it was never armed (label_history_refusal). A history that cannot be read, exceeds its bound,
      is inconsistent or is ambiguous refuses;
    - read once more after the history, the issue still passes those checks, and its label history,
      read again after that issue read, still verifies against it (an edit or a label added and
      removed while the first history was read refuses);
    - read a last time right before the PATCH, after the second history, the issue still passes the
      checks and the second history still verifies against it (an edit, a closure or a label change
      during the second pagination refuses).
    GitHub has no conditional write, so two windows remain: an edit of the issue between the last
    read and the PATCH (one request) can still be overwritten, and a label added and removed again
    between the last history read and the PATCH (the last issue read and the PATCH) is not seen.
    One PATCH sets title, body and labels together; the labels are the rendered ones merged with the
    issue's labels as last read. Returns [{number, title, findings, updated, reason}]: updated False,
    with the reason, for an issue left alone."""
    done = []
    for item in issue_plan.get('updates') or []:
        number = item['number']
        if type(number) is not int or number <= 0:
            raise RuntimeError('Issue update failed')
        path = f'/repos/{repository}/issues/{number}'
        reason, current = _verified_read(client, path, item, policy, number)
        if reason is None:
            names = label_names(current)
            if names is None:  # unreachable after the checks above; never merge an unverified list
                raise RuntimeError('Issue update failed')
            labels = merged_labels(names, item['labels'], policy)
            status, value = client.patch_json(path, {'title': item['title'], 'body': item['body'], 'labels': labels})
            if status != 200 or not isinstance(value, dict) or value.get('number') != number:
                raise RuntimeError('Issue update failed')
        done.append({'number': number, 'title': item['title'], 'findings': item['findings'],
                     'updated': reason is None, 'reason': reason})
    return done


class SplitWriteError(RuntimeError):
    """A split stopped after a write: the message says what was patched and what the response showed instead of
    the planned state; done lists every split of the run so far, the stopped one last (patched True)."""

    def __init__(self, message, done):
        super().__init__(message)
        self.done = done


def _digest(text):
    """A short sha256 of a text for diagnostics; text that is not UTF-8 encodable (a lone surrogate) is unreadable."""
    try:
        return 'sha256:' + hashlib.sha256(text.encode('utf-8')).hexdigest()[:12]
    except UnicodeEncodeError:
        return 'unreadable (not UTF-8 encodable)'


def _safe_text(error, limit=200):
    """An exception's message for a diagnostic: bounded, single-line, printable ASCII only."""
    return ''.join(c if ' ' <= c <= '~' else ' ' for c in str(error))[:limit].strip()


def _checked_patch(status, value, item, labels, policy, number):
    """split_patch_mismatch, guarded: a response the check cannot even read (any exception while parsing it) is
    a mismatch with a diagnostic, never an exception escaping before the run saves its plan."""
    try:
        return split_patch_mismatch(status, value, item, labels, policy, number)
    except Exception as error:  # every failure to read the response is a mismatch, by design
        return [f'the response could not be checked ({error.__class__.__name__})']


def split_patch_mismatch(status, value, item, labels, policy, number):
    """What the PATCH response of a split shows that differs from the planned issue, as short diagnostics (an
    empty list when it matches). The response must be the issue, open, by the intake account, unarmed, with
    exactly the labels of the last read (labels, compared strictly and as a multiset), exactly the rewritten
    title and body, and exactly the remaining markers. Texts are compared by digest: no issue text is echoed."""
    if status != 200:
        return [f'status {status}, expected 200']
    if not isinstance(value, dict) or value.get('number') != number:
        return ['the response is not this issue']
    found = []
    if value.get('state') != 'open':
        found.append(f'state {value.get("state")!r}, expected open')
    if not _trusted(value, policy['intakeLogin']):
        found.append('author is not the intake account')
    names = label_names(value)
    if names is None:
        found.append('labels unreadable')
    else:
        if policy['triggerLabel'] in names:
            found.append(f'armed: the trigger label {policy["triggerLabel"]} is present')
        if labels is None or sorted(names) != sorted(labels):
            found.append(f'labels {sorted(names)}, expected {sorted(labels or [])}')
    for key in ('title', 'body'):
        observed = value.get(key)
        if not isinstance(observed, str):
            found.append(f'{key} unreadable (not a string)')
        elif observed != item[key]:
            found.append(f'{key} {_digest(observed)}, expected the rewritten {key} {_digest(item[key])}')
    remaining = set(item['markers']) - set(item['findings'])
    markers = issue_markers(value)
    if markers != remaining:
        found.append(f'{len(markers)} finding marker(s) ({len(markers & set(item["findings"]))} of the moved ones), '
                     f'expected the {len(remaining)} remaining')
    return found


def split(client, repository, issue_plan, policy):
    """Apply the planned splits (plan splits, issue #1547). Each split first rewrites the unarmed issue
    without the moved findings' markers, then files the armed issue for them:
    - the issue is verified exactly as update verifies it (_verified_read: replannable, unchanged since
      the listing, every one of its listed markers still present and no other, a trusted label history,
      read twice, and a last issue read right before the PATCH); a refusal leaves it alone and files
      nothing, with the reason;
    - one PATCH sets the rewritten title and body only: the labels are left as they are, so the issue
      stays unarmed and keeps the findings the report does not hold. Its response must show exactly that
      issue (split_patch_mismatch: open, the intake account's, unarmed, the labels of the last read, the
      rewritten title and body, the remaining markers); otherwise nothing is filed and SplitWriteError
      stops the run with what was patched and what the response showed (an issue armed or edited right
      before the PATCH, or a PATCH that did not apply, never yields a second issue for the same findings);
    - then one POST files the armed issue (the same rendering a new issue gets), and a comment on the
      old issue links it.
    The order never loses a finding: the moved markers leave the old issue before the new issue exists,
    so if the POST fails, the next run sees those findings unfiled and files them through the normal path.
    Any failure while an item is processed (a request error, a response the checks cannot read) stops the
    run with SplitWriteError, never another exception: its done list holds the earlier splits and the
    stopped one (patched True once the PATCH was sent, so it may have applied), for the caller to save. Residual windows: the two of update (an edit between the last read and the PATCH; a
    label added and removed between the last history read and the PATCH), and, between the PATCH and the
    POST (one request), a concurrent run that lists the rewritten issue may file the same findings too,
    as two concurrent runs already can for any new finding. A failed comment is recorded, never fatal.
    Returns [{number, findings, split, reason, created, comment}]."""
    done = []
    for item in issue_plan.get('splits') or []:
        number = item['number']
        if type(number) is not int or number <= 0:
            raise RuntimeError('Issue split failed')
        path = f'/repos/{repository}/issues/{number}'
        created, comment, stage = None, None, None
        try:
            reason, current = _verified_read(client, path, item, policy, number, item['markers'])
            if reason is None:
                stage = 'patch'
                status, value = client.patch_json(path, {'title': item['title'], 'body': item['body']})
                mismatch = _checked_patch(status, value, item, label_names(current), policy, number)
                if mismatch:
                    # The PATCH may have applied: the moved markers may be gone from the issue, or the issue may now
                    # be armed or unchanged. Filing the armed issue then could duplicate a marker or arm twice, so
                    # nothing is filed; the next run lists the issue as it really is and plans again (or refuses).
                    raise SplitWriteError(
                        f'#{number}: split stopped after the PATCH of its title and body (HTTP {status}), before the '
                        f'armed issue was filed: the response does not show the planned issue ({"; ".join(mismatch)})',
                        done + [{'number': number, 'findings': item['findings'], 'split': False, 'patched': True,
                                 'reason': 'the PATCH response does not show the planned issue: ' + '; '.join(mismatch),
                                 'created': None, 'comment': None}])
                stage = 'post'
                issue = item['issue']
                try:
                    status, value = client.post_json(f'/repos/{repository}/issues',
                                                     {'title': issue['title'], 'body': issue['body'],
                                                      'labels': issue['labels']})
                except RuntimeError as error:
                    # The GitHub client raises on an HTTP error answer and keeps its status (vuln_fetch.FetchError):
                    # a 4xx answer is a refusal, so nothing was filed; anything else leaves the outcome unknown.
                    if type(getattr(error, 'status', None)) is int and 400 <= error.status < 500:
                        stage = 'refused'
                    raise
                if 400 <= status < 500:  # GitHub refused the request: nothing was filed
                    stage = 'refused'
                    raise RuntimeError(f'GitHub refused the issue creation (HTTP {status})')
                if status != 201 or not isinstance(value, dict) or type(value.get('number')) is not int:
                    raise RuntimeError(f'the issue creation response is not a created issue (HTTP {status})')
                created = {'number': value['number'], 'title': issue['title'], 'findings': issue['findings']}
                stage = None
                try:
                    status, _ = client.post_json(f'{path}/comments', {
                        'body': f'The vulnerability intake split {len(item["findings"])} finding(s) of this issue into '
                                f'#{created["number"]}, armed. The other findings stay here, unarmed.'})
                    comment = status == 201
                except Exception:  # the link comment is best effort: a failure is a warning
                    comment = False
        except SplitWriteError:
            raise
        except Exception as error:  # any failure stops the run with what was written, so the plan is saved
            diagnostic = f'{error.__class__.__name__}: {_safe_text(error)}'
            where, created = {
                None: ('before any write, and nothing was filed', None),
                'patch': ('at the PATCH of its title and body (it may have applied), and the armed issue was not '
                          'filed', None),
                'refused': ('after the PATCH of its title and body: GitHub refused the armed issue, so it was not '
                            'filed; the next intake run files the moved findings', None),
                # The POST was sent: GitHub may have created the issue even though no confirmed response came back.
                'post': ('after the PATCH of its title and body: the armed issue POST was sent but its outcome is '
                         'unknown. Check the repository for an issue carrying the moved finding markers before '
                         'filing one by hand; the next intake run lists the intake account\'s issues by marker, so '
                         'it skips the moved findings if that issue exists and files them if it does not',
                         'unknown'),
            }[stage]
            raise SplitWriteError(
                f'#{number}: split stopped {where} ({diagnostic})',
                done + [{'number': number, 'findings': item['findings'], 'split': False, 'patched': stage is not None,
                         'reason': f'split stopped {where} ({diagnostic})', 'created': created,
                         'comment': None}]) from error
        done.append({'number': number, 'findings': item['findings'], 'split': reason is None, 'reason': reason,
                     'created': created, 'comment': comment})
    return done


def split_warnings(done):
    """The warnings of a split run: each refusal and each failed link comment."""
    return ([f'#{d["number"]}: not split, {d["reason"]}' for d in done if not d['split']]
            + [f'#{d["number"]}: split into #{d["created"]["number"]}, but the comment linking it failed'
               for d in done if d['split'] and d['comment'] is False])
