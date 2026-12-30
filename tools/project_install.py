"""Installer support for a reviewed per-repository project manifest.

The manifest is installation configuration (ai-sdlc.project/v1), never read
from the target repository. The pinned migrator compiles it, the authority
policy binds its digest, and the chart mounts it read-only.
"""
import copy
import hashlib
import json
from pathlib import Path
import re
import subprocess
import unicodedata

import dependency_cache_install
import install_container_run

REFERENCES = ('os-santiago/homedir', 'os-santiago/saferus')
MAX_BYTES = 16384
MERGE_NAME = 'AI-SDLC low-risk merge protection'


def _unique(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError('Duplicate project manifest field')
        result[key] = value
    return result


def load(path, repository):
    """Read a bounded manifest for exactly the installation repository."""
    with Path(path).open('rb') as source:
        raw = source.read(MAX_BYTES + 1)
    if len(raw) > MAX_BYTES:
        raise ValueError('Project manifest exceeds 16 KiB')
    try:
        manifest = json.loads(raw, object_pairs_hook=_unique)
    except (UnicodeError, json.JSONDecodeError) as exc:
        raise ValueError('Invalid project manifest JSON') from exc
    if (not isinstance(manifest, dict) or manifest.get('version') != 'ai-sdlc.project/v1'
            or manifest.get('repository') != repository):
        raise ValueError('Project manifest must declare ai-sdlc.project/v1 for the installation repository')
    # GitHub names are case-insensitive; the runtime accepts only lowercase.
    if not REPOSITORY.fullmatch(repository) or repository.lower() in REFERENCES:
        raise ValueError('A project manifest needs a lowercase repository that is not a built-in reference')
    if not isinstance(manifest.get('verification'), dict) or not isinstance(manifest.get('merge'), dict):
        raise ValueError('Project manifest requires verification and merge sections')
    # The runtime merge gate supports only main; refuse anything else before
    # any remote effect.
    if manifest.get('baseBranch') != 'main':
        raise ValueError('Project manifest baseBranch must be main')
    merge = manifest['merge']
    required = merge.get('required')
    if (type(merge.get('rulesetID')) is not int or not 0 < merge['rulesetID'] < 2 ** 31
            or merge.get('strictChecks') is not True or merge.get('resolveThreads') is not True
            or type(merge.get('humanApprovals')) is not int or merge['humanApprovals'] != 0
            or not isinstance(required, list) or not 0 < len(required) <= 16
            or any(not isinstance(c, dict) or set(c) != {'context', 'appID'} or not isinstance(c['context'], str)
                   or not 0 < len(c['context']) <= 128 or type(c['appID']) is not int or c['appID'] <= 0 for c in required)):
        raise ValueError('Project manifest merge section must name a ruleset and exact required checks with app IDs')
    return manifest


REPOSITORY = re.compile(r'[a-z0-9][a-z0-9._-]{0,99}/[a-z0-9][a-z0-9._-]{0,99}')


# Verification repair reads the failing test names from the JUnit report;
# without verification.result.junitPath it stops at once (#1867).
REPAIR_DISABLED = ('verification repair is disabled: verification.result.junitPath is not set, so a candidate whose '
                   'test fails ends the flow as no-test-report instead of being repaired. Have the test command write '
                   'one JUnit report (for pytest, --junitxml=ai-sdlc-junit.xml) and set verification.result.junitPath '
                   'to it')


def repair_disabled(manifest):
    """REPAIR_DISABLED when the manifest's verification names no JUnit report,
    else None."""
    verification = (manifest or {}).get('verification')
    result = verification.get('result') if isinstance(verification, dict) else None
    path = result.get('junitPath') if isinstance(result, dict) else None
    return None if isinstance(path, str) and path else REPAIR_DISABLED


def reviewed(repository, manifest):
    """A repository may be published to when it is a reference or installed."""
    return repository in REFERENCES or (manifest is not None and manifest.get('repository') == repository)


# The migrator's refusals of a project manifest (issue #1839): a field error
# ("invalid project manifest: verification.timeoutSeconds 1200 is outside
# 30..600") or one of its fixed messages, after the Go log timestamp. They
# name fields, reviewed bounds and integers, never a manifest string value.
_REFUSAL = re.compile(r'(?:\d{4}/\d\d/\d\d \d\d:\d\d:\d\d )?'
                      r'(invalid project manifest: \S.*|project manifest does not match the installation repository'
                      r'|a reference repository uses its built-in manifest)')
REFUSAL_LIMIT = 1024


def refusal_reason(stderr):
    """The migrator's refusal from a failed compile's standard error, or None.

    Only the last line that is wholly a migrator refusal is kept, with
    control and format characters replaced and its length bounded; any other
    output (a panic, the container runtime's own lines) is never echoed: the
    input holds the manifest, which may carry secrets.
    """
    if isinstance(stderr, bytes):
        stderr = stderr.decode('utf-8', 'replace')
    for line in reversed((stderr if isinstance(stderr, str) else '').splitlines()):
        line = ''.join(' ' if unicodedata.category(c) in ('Cc', 'Cf', 'Zl', 'Zp') else c for c in line).strip()
        match = _REFUSAL.fullmatch(line)
        if match:
            reason = match.group(1)
            return reason if len(reason) <= REFUSAL_LIMIT else reason[:REFUSAL_LIMIT - 3] + '...'
    return None


def compile_installation(run, provider, image, policy, manifest):
    """Compile with the pinned migrator; it refuses references and mismatches.

    A refusal is raised with the migrator's bounded reason (refusal_reason),
    so the operator sees which field to correct.
    """
    try:
        result = install_container_run.run(run, [provider, 'run', '--rm', '-i', '--network=none', '--log-driver=none',
                                                 image, 'compile-project-installation'],
                                           input=json.dumps({'policy': policy, 'manifest': manifest}), capture_output=True)
    except subprocess.CalledProcessError as error:
        reason = refusal_reason(error.stderr)
        if reason is None:
            raise
        raise ValueError('The pinned migrator refused the project manifest: ' + reason) from None
    if len(result.stdout) > 4 * MAX_BYTES:
        raise ValueError('Project installation output exceeded its bound')
    compiled = json.loads(result.stdout)
    if (not isinstance(compiled, dict) or compiled.get('version') != 'ai-sdlc.project-installation/v1'
            or not isinstance(compiled.get('manifestJSON'), str) or not isinstance(compiled.get('manifestSHA256'), str)):
        raise ValueError('Unexpected project installation output')
    if hashlib.sha256(compiled['manifestJSON'].encode()).hexdigest() != compiled['manifestSHA256']:
        raise ValueError('Project installation digest does not match its manifest')
    return compiled


def bind(policy, compiled):
    """Bind the digest; an existing installation keeps its reviewed manifest."""
    current = policy.get('projectSHA256')
    if current not in (None, '', compiled['manifestSHA256']):
        raise ValueError('Installed authority binds a different project manifest; rotate it through reviewed configuration')
    policy['projectSHA256'] = compiled['manifestSHA256']
    values = {'manifestJSON': compiled['manifestJSON']}
    if compiled.get('verifierQuota'):
        values['verifierQuota'] = compiled['verifierQuota']
    return values


def has_delivery(manifest):
    """Whether a project manifest has the delivery section --delivery needs."""
    return isinstance(manifest, dict) and isinstance(manifest.get('delivery'), dict)


def delivery_scope(manifest, environment, registry=None):
    """The delivery section an installation enables with --delivery.

    The pinned migrator validates the section strictly when it compiles the
    manifest; here the installer refuses, before any effect, a manifest
    without one and a namespace other than the authority environment: the
    runtime delivers only to the environment its policy is bound to.
    """
    if not has_delivery(manifest):
        raise ValueError('--delivery requires --project-manifest with a delivery section')
    delivery = manifest['delivery']
    if delivery.get('namespace') != environment:
        raise ValueError('The project manifest delivery.namespace must equal the authority environment ('
                         + environment + ')')
    # The delivery controller builds for, and reads from, only the pinned
    # registry (the chart's delivery.registry: the zot registry, or the
    # --delivery-registry selection of tools/delivery_registry.py); a
    # manifest naming another is refused here, by the chart and by the
    # controller.
    registry = DELIVERY_REGISTRY if registry is None else registry
    if delivery.get('registry') != registry:
        raise ValueError('The project manifest delivery.registry must be the pinned delivery registry (' + registry + ')')
    if registry != DELIVERY_REGISTRY and not str(delivery.get('baseImage') or '').startswith(registry + '/'):
        # As the chart checks for a selected registry: the base the image
        # pipeline builds on lies in the same registry.
        raise ValueError('The project manifest delivery.baseImage must be an image of the delivery registry (' + registry + '/...)')
    return {'namespace': delivery['namespace']}


# project pomProbes: the paths a glob must match to cover pom.xml at every depth.
POM_PROBES = ('pom.xml', 'mod/pom.xml', 'a/pom.xml', '_/pom.xml')

# project mvnProbes: the paths a glob must match to cover .mvn/<anything> at
# the repository root (see mvnProbes in
# runtime/k8s/internal/project/dependency_refresh.go for why these probes
# suffice; .mvn/* or rest-villains/.mvn/** match some probes but never all).
MVN_PROBES = ('.mvn/a', '.mvn/_', '.mvn/mod', '.mvn/a/x', '.mvn/_/x', '.mvn/mod/x')

# project validGlob's character set. fnmatch also understands [classes],
# which the manifest dialect refuses and which could match every probe
# without covering every directory ([amp_]*/** misses src/pom.xml).
_MANIFEST_GLOB = re.compile(r'[A-Za-z0-9._@+/*?-]+')


def poms_protected(manifest):
    """project.Manifest.ProtectsPOMs: the manifest's verification guards every
    pom.xml a merge can carry and every file the repository root's .mvn
    directory can hold — Maven reads extensions.xml, maven.config and
    jvm.config there, and the refresh exports MAVEN_BASEDIR as the checkout root in
    task-maven-dependencies.yaml, so a module's .mvn is never read. One glob
    of verification.harnessGlobs or verification.dependencies.keyGlobs must
    match every one of POM_PROBES (see pomProbes in
    runtime/k8s/internal/project/dependency_refresh.go for why these probes
    suffice; *o*/** matches pom.xml and mod/pom.xml, not src/pom.xml), and
    one — the same or another — every one of MVN_PROBES. The delivery
    dependency refresh compiles and packages the merged build outside the
    sandbox (egress to the repository manager only), so it is safe only then
    (docs/operations/delivery-controller.md#dependency-refresh)."""
    verification = manifest.get('verification') if isinstance(manifest, dict) else None
    if not isinstance(verification, dict):
        return False
    globs = [g for g in (verification.get('harnessGlobs') or []) if isinstance(g, str)]
    dependencies = verification.get('dependencies')
    if isinstance(dependencies, dict):
        globs += [g for g in (dependencies.get('keyGlobs') or []) if isinstance(g, str)]
    covers = lambda probes: any(_MANIFEST_GLOB.fullmatch(g)
                                and all(dependency_cache_install.match_glob(g, probe) for probe in probes)
                                for g in globs)
    return covers(POM_PROBES) and covers(MVN_PROBES)


# The Kubernetes default service node port range (project.MinDeliveryNodePort
# and project.MaxDeliveryNodePort).
NODE_PORTS = range(30000, 32768)


def delivery_node_port(manifest):
    """The first delivery module, in declaration order, that declares the
    NodePort its production Service listens on: {'module', 'nodePort'}, or
    None when no module declares one. Every module's nodePort is checked as
    the pinned migrator checks it (absent or 0, else an integer node port,
    distinct across modules), so plan refuses a malformed one before any
    effect."""
    first, seen = None, set()
    for module in (manifest.get('delivery') or {}).get('modules') or []:
        port = module.get('nodePort') if isinstance(module, dict) else None
        if port is None or (type(port) is int and port == 0):
            continue
        if type(port) is not int or port not in NODE_PORTS:
            raise ValueError('The project manifest delivery.modules[].nodePort must be a node port from 30000 to 32767')
        if port in seen:
            raise ValueError('The project manifest delivery.modules[].nodePort values must be distinct')
        seen.add(port)
        if first is None:
            first = {'module': module.get('name'), 'nodePort': port}
    return first


# The pinned in-cluster delivery registry (deploy/ansible production role,
# runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime values delivery.registry).
DELIVERY_REGISTRY = 'registry.ai-sdlc-delivery.svc.cluster.local:5000'


def merge_value(manifest):
    """The merge floor in the shape of the reviewed reference policies."""
    merge = manifest['merge']
    return {'repository': manifest['repository'], 'rulesetID': merge.get('rulesetID'),
            'required': [{'Context': c.get('context'), 'AppID': c.get('appID')} for c in merge.get('required', [])],
            'strictChecks': merge.get('strictChecks'), 'resolveThreads': merge.get('resolveThreads'),
            'humanApprovals': merge.get('humanApprovals'), 'bypassActors': []}


def ruleset_body(manifest):
    """The additive native protection rule the installer creates."""
    merge = manifest['merge']
    return copy.deepcopy({
        'name': MERGE_NAME, 'target': 'branch', 'enforcement': 'active', 'bypass_actors': [],
        'conditions': {'ref_name': {'include': ['refs/heads/' + manifest.get('baseBranch', 'main')], 'exclude': []}},
        'rules': [
            {'type': 'pull_request', 'parameters': {
                'required_approving_review_count': 0, 'dismiss_stale_reviews_on_push': False,
                'require_code_owner_review': False, 'require_last_push_approval': False,
                'required_review_thread_resolution': True, 'allowed_merge_methods': ['merge', 'squash', 'rebase']}},
            {'type': 'required_status_checks', 'parameters': {
                'strict_required_status_checks_policy': True, 'do_not_enforce_on_create': False,
                'required_status_checks': [{'context': c.get('context'), 'integration_id': c.get('appID')}
                                           for c in merge.get('required', [])]}}]})


class RulesetIDRequired(ValueError):
    """The manifest names another ruleset than the one the installer created
    or adopted. ruleset_id carries that ID, so a caller such as
    `./install.sh quickstart` can record it and rerun without parsing text."""

    def __init__(self, ruleset_id):
        super().__init__('Set merge.rulesetID to %d in the project manifest, then rerun the installation'
                         % ruleset_id)
        self.ruleset_id = ruleset_id


def require_ruleset(manifest, native):
    """The manifest must name the ruleset the installer created or adopted."""
    if manifest['merge'].get('rulesetID') != native['RulesetID']:
        raise RulesetIDRequired(native['RulesetID'])
