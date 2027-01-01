"""Installation-mode contract tests (epic #1597, step 1).

Every installation mode shares one base of manifests, configuration and code;
only what is peculiar to a platform is customised
(docs/architecture/installation-modes.md). These tests freeze today's
coherence so the later migration steps are mechanical. Each per-platform or
per-entry-point difference that exists today is an explicit allowlist entry
with a one-line reason; an unexpected difference fails, and so does an entry
that no longer matches anything (a step that closes a gap deletes its entry).

- T1 render equivalence: the runtime chart rendered from the values the
  installer itself assembles (install.py plan, through openshift_up's mapping
  for OpenShift) differs between kind and OpenShift only in RENDER_FIELDS and
  the OPENSHIFT_ONLY_OBJECTS / KIND_ONLY_OBJECTS, and the OpenShift rendering
  pins a pod identity only where OPENSHIFT_PINNED_IDENTITIES says why.
- T2 option reachability: every install.py option is reachable from the
  LocalInstallation document (install_config), the OpenShift beta install
  section (openshift_up.installer_args) and quickstart, or is named in that
  surface's UNREACHABLE allowlist. The fixtures set every (nested) schema
  property and are valid documents of their schemas.
- T3 registry = installer and schemas: the option registry
  (tools/install_options.py) lists exactly install.py's options with their
  kind and default, and its LocalInstallation and openshift-beta fields are
  exactly the schemas' properties, with the same integer bounds and grammars
  (step 2). T2 also checks that the registry declares what each surface
  reaches.
- T3 also holds the defaults (step 5): each registry value is the one the
  installer applies, the schemas declare the same defaults, and the bounds,
  grammars and length caps are the installer's constants.
- T4 defaults parity: the same desired installation yields the same
  effective options from local --config, quickstart and openshift up, except
  the entry defaults the registry names (install_options.ENTRY_DEFAULTS), each
  of which its front door is shown to derive.
- T5 DNS rule from one source: every producer of the OpenShift DNS egress
  rule renders the same rule, and no unregistered file produces it.

T1 and the Helm producer of T5 need helm (AI_SDLC_TEST_HELM, the pinned helm
of ./install.sh tools, else helm on PATH); without it they skip, unless
AI_SDLC_INSTALL_MODES_REQUIRE_RENDER=1 (set by the installer workflow) turns
the skip into a failure.
"""
import argparse
import copy
import functools
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest
from unittest.mock import patch

import yaml

import candidate_install
import delivery_registry
import install
import install_config
import install_options
import install_quickstart
import install_rotation
import openshift_admission
import openshift_manifests
import openshift_up
import tekton_ci_install
import vulnerability_intake_install

ROOT = install.ROOT
HELM = os.environ.get('AI_SDLC_TEST_HELM') or shutil.which('helm')
REQUIRE_RENDER = os.environ.get('AI_SDLC_INSTALL_MODES_REQUIRE_RENDER') == '1'
MANIFEST = ROOT / 'examples/quarkus-super-heroes-rest-villains.project.json'
MANIFEST_REPOSITORY = 'os-santiago/quarkus-super-heroes'


def require_helm(test):
    if HELM:
        return
    if REQUIRE_RENDER:
        test.fail('helm is required: set AI_SDLC_TEST_HELM (./install.sh tools) or put helm on PATH')
    test.skipTest('helm not installed (AI_SDLC_INSTALL_MODES_REQUIRE_RENDER=1 makes this a failure)')


class _Parsed(Exception):
    """Raised from inside install.py once its options are final."""

    def __init__(self, value):
        super().__init__('captured')
        self.value = value


@functools.lru_cache(maxsize=None)
def installer_parser():
    """install.py's own argparse parser, captured as _main builds it."""
    real = argparse.ArgumentParser.parse_args

    def capture(parser, *args, **kwargs):
        if any('--repository-manager-url' in action.option_strings for action in parser._actions):
            raise _Parsed(parser)
        return real(parser, *args, **kwargs)

    with patch.object(argparse.ArgumentParser, 'parse_args', capture):
        try:
            install.main(['plan'])
        except _Parsed as parsed:
            return parsed.value
    raise AssertionError('install.py did not build its option parser')


def installer_options():
    """--flag -> argparse action, for every install.py option."""
    return {action.option_strings[-1]: action for action in installer_parser()._actions
            if action.option_strings and action.dest != 'help'}


def effective_options(argv):
    """The option namespace install.py works with for argv: after --config
    (install_config.resolve) and its own defaults, before any check that
    reads a file other than the project manifest or touches a cluster."""
    def stop(args):
        raise _Parsed(copy.copy(args))

    with patch.object(install.openshift_install, 'validate_options', side_effect=stop):
        try:
            install.main(list(argv))
        except _Parsed as parsed:
            return vars(parsed.value)
    raise AssertionError('install.py returned before its options were final')


# --- T1: render equivalence -------------------------------------------------

def openshift_config(install_section, **top):
    """A minimal valid OpenShift beta configuration around an install section."""
    config = {'apiVersion': openshift_up.API_VERSION, 'kind': openshift_up.KIND, 'cluster': 'ai-sdlc-beta',
              'kubeconfig': '/nonexistent/kubeconfig', 'context': 'admin', 'install': install_section}
    config.update(top)
    openshift_up.validate(config)
    return config


DELIVERY = {'repository': MANIFEST_REPOSITORY, 'profile': 'verification', 'projectManifest': str(MANIFEST),
            'independentReview': True, 'publication': True, 'merge': True, 'reviewRepair': True,
            'tektonCI': True, 'delivery': True, 'flowConsole': True, 'githubAuth': 'gh-cli'}
ROUTE = {'group': 'ai-sdlc-console', 'proxyImage': 'registry.redhat.io/openshift4/ose-oauth-proxy@sha256:' + 'd' * 64,
         'oauthCIDRs': ['203.0.113.10/32']}

# name -> OpenShift beta configuration. The OpenShift side renders what
# installer_args(config, 'plan') derives; the kind side the same options
# without the OpenShift-only ones (KIND_EQUIVALENT). The delivery registry
# modes are a user choice, not a platform peculiarity, and are covered by
# test_delivery_registry_install.
RENDER_SCENARIOS = {
    'maintenance': lambda: openshift_config({'repository': 'os-santiago/ai-sdlc', 'profile': 'maintenance'}),
    'delivery': lambda: openshift_config(dict(DELIVERY), storage={'storageClass': 'standard-csi'}),
    'delivery, console route, shared storage class': lambda: openshift_config(
        dict(DELIVERY), console={'route': dict(ROUTE)}, storage={'sharedStorageClass': 'nfs-rwx'}),
    'dependencies': lambda: openshift_config(dict(
        DELIVERY, repositoryManager={'mode': 'nexus', 'acceptTerms': True}, dependencyProxy='maven',
        dependencyCacheAuto=True)),
}

# OpenShift-only installer options that installer_args can emit, with what
# the kind installation does instead. They are left out of the kind side.
# flag -> (number of values it takes, reason)
KIND_EQUIVALENT = {
    '--kubeconfig': (1, 'kind installs reach the cluster through the kubeconfig kind writes (F11, step 6)'),
    '--context': (1, 'idem: the kind-<cluster> context of that kubeconfig (F11, step 6)'),
    '--runtime-class': (1, 'kind provisions and always uses ai-sdlc-offline (F12, step 9)'),
    '--admin-group': (1, 'OpenShift Group exemption of the CI admission policies; kind has no Groups'),
    '--admin-user': (1, 'the OpenShift installer service account exemption (F13, step 14)'),
    '--tekton-ci-node-selector': (1, 'OpenShift node labels for the CI run template; kind places CI pods itself'),
    '--shared-storage-class': (1, 'kind creates its RWX class with --shared-storage (provisioning, F12)'),
    '--console-route': (0, 'the flow console Route needs OpenShift; kind uses ./install.sh console port-forward'),
    '--console-route-group': (1, 'idem'), '--console-route-proxy-image': (1, 'idem'),
    '--console-route-cookie-secret': (1, 'idem'), '--console-route-host': (1, 'idem'),
    '--console-route-oauth-cidr': (1, 'idem'), '--console-route-api-cidr': (1, 'idem'),
    '--console-route-cookie-expire-hours': (1, 'idem'),
}


def kind_equivalent(argv):
    result, index = [], 0
    while index < len(argv):
        item = argv[index]
        if item in KIND_EQUIVALENT:
            index += 1 + KIND_EQUIVALENT[item][0]
            continue
        result.append('kind' if index and argv[index - 1] == '--platform' else item)
        index += 1
    return result


def render_plan(argv):
    """The documents of the chart preview install.py plan renders for argv,
    with the installer's own value files (platform overlay included) and
    preview values."""
    rendered = []

    def run(command, **kwargs):
        command = [str(part) for part in command]
        if command[1:2] == ['template']:
            result = subprocess.run([HELM] + command[1:], capture_output=True, text=True, timeout=300)
            if result.returncode:
                raise AssertionError('helm template failed for %s:\n%s' % (argv, result.stderr))
            rendered.append(result.stdout)
        return subprocess.CompletedProcess(command, 0, '')

    with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', side_effect=run), \
            patch('builtins.print'):
        install.main(list(argv))
    if len(rendered) != 1:
        raise AssertionError('install.py plan rendered the chart %d times' % len(rendered))
    return [d for d in yaml.safe_load_all(rendered[0]) if d]


def flatten(value, path, out):
    """Leaf paths of a document. Lists of named items are keyed by name, and
    JSON held in a string is expanded, so a difference names its field. An
    empty dict or list is a leaf of its own: `- {}` in an egress list allows
    all traffic, and must differ from an absent rule or an absent field."""
    if isinstance(value, (dict, list)) and not value:
        out[path] = '<empty %s>' % type(value).__name__
    elif isinstance(value, dict):
        for key, item in value.items():
            flatten(item, path + '.' + str(key), out)
    elif isinstance(value, list):
        named = value and all(isinstance(i, dict) and 'name' in i for i in value)
        for index, item in enumerate(value):
            flatten(item, path + '[' + (str(item['name']) if named else str(index)) + ']', out)
    elif isinstance(value, str) and value[:1] in '{[':
        try:
            flatten(json.loads(value), path + '<json>', out)
        except ValueError:
            out[path] = value
    else:
        out[path] = value
    return out


def objects(documents):
    return {(d['kind'], d['metadata'].get('namespace', ''), d['metadata']['name']): flatten(d, '', {})
            for d in documents}


def render_differences(kind_documents, openshift_documents):
    """(kind, name, path) field differences, and objects only one side renders."""
    kind, openshift = objects(kind_documents), objects(openshift_documents)
    fields = []
    for key in sorted(set(kind) & set(openshift)):
        for path in sorted(set(kind[key]) | set(openshift[key])):
            if kind[key].get(path, '<absent>') != openshift[key].get(path, '<absent>'):
                fields.append((key[0], key[2], path))
    return fields, sorted(set(openshift) - set(kind)), sorted(set(kind) - set(openshift))


# The DNS rule is every policy's first egress rule: its two ports and its
# one peer (the kube-system namespace label, plus the OpenShift pod label).
DNS_PATH = (r'\.spec\.egress\[0\]\.(ports\[[01]\]\.port|to\[0\]\.namespaceSelector\.matchLabels\.kubernetes\.io/metadata\.name'
            r'|to\[0\]\.podSelector\.matchLabels\.dns\.operator\.openshift\.io/daemonset-dns)')
# (object kind, object name, field path) regular expressions -> why the
# OpenShift rendering differs there. Each entry must match a difference.
RENDER_FIELDS = (
    ('ConfigMap', 'ai-sdlc-config', r'\.data\.AI_SDLC_PLATFORM',
     'the components read the platform (openshift.enabled) from AI_SDLC_PLATFORM'),
    ('Deployment', r'ai-sdlc-.*', r'\.spec\.template\.metadata\.annotations\.checksum/config',
     'rollout checksum of ai-sdlc-config, which differs by AI_SDLC_PLATFORM'),
    ('NetworkPolicy', r'.*', DNS_PATH,
     'DNS egress: openshift-dns pods on 5353 instead of kube-dns on 53 (F6; T5 keeps the rule single-sourced)'),
    ('Deployment', r'.*', r'\.spec\.template\.spec\.securityContext\.(runAsUser|runAsGroup|fsGroup)',
     'restricted-v2 assigns pod identities from the namespace range; kind pins fixed UIDs (F6)'),
    ('Namespace', r'ai-sdlc-(executors|verifiers|reviewers|dependencies)', r'\.metadata\.annotations\.helm\.sh/resource-policy',
     'openshift down deletes these namespaces after the release, since the installer identity is bound inside (#1262)'),
    ('ResourceQuota', r'.*-bounds', r'\.spec\.hard\.configmaps',
     'OpenShift injects three CA ConfigMaps into every namespace (configMapQuota helper)'),
    ('Deployment', 'ai-sdlc-flow-console', r'\.spec\.template\.spec\.containers\[flow-console\]\.env\[AI_SDLC_FLOW_CONSOLE_PRODUCTION_URL\]\..*',
     'the production link is derived from the kind node port; on OpenShift from the production Route (production_url_source)'),
    # --console-route (OpenShift only; kind reaches the console with ./install.sh console).
    ('Deployment', 'ai-sdlc-flow-console',
     r'\.spec\.template\.spec\.(containers\[oauth-proxy\]\..*|volumes\[proxy-(api-access|cookie|tls)\]\..*|serviceAccountName)',
     'console Route: the oauth-proxy sidecar, its token, cookie and service-ca volumes and its service account'),
    ('Service', 'ai-sdlc-flow-console',
     r'\.(spec\.ports\[https\]\..*|metadata\.annotations\.service\.beta\.openshift\.io/serving-cert-secret-name)',
     'console Route: the proxy HTTPS port with its service-ca serving certificate'),
    ('NetworkPolicy', 'ai-sdlc-flow-console',
     r'\.spec\.(egress\[[23]\]\.(ports\[\d+\]\.(port|protocol)|to\[\d+\]\.ipBlock\.cidr)|ingress\[0\]\.(from\[\d+\]\.namespaceSelector\.matchLabels\..*|ports\[0\]\.(port|protocol)))',
     'console Route: proxy egress to the OAuth server and API CIDRs, ingress from the OpenShift router policy group'),
    ('NetworkPolicy', 'ai-sdlc-flow-console', r'\.spec\.ingress',
     'console Route: kind renders an empty ingress list (deny all; ./install.sh console port-forwards), so the '
     'OpenShift router rule above replaces an empty container'),
)
# (object kind, namespace, name) regular expressions -> why only OpenShift
# (or only kind) renders the object.
OPENSHIFT_ONLY_OBJECTS = (
    ('RoleBinding', r'.*', 'ai-sdlc-scc-nonroot-v2',
     'binds the nonroot-v2 SCC for the images that need a fixed non-root UID (templates/openshift.yaml)'),
    ('Route', 'ai-sdlc-runtime', 'ai-sdlc-flow-console', 'console Route (--console-route)'),
    ('ServiceAccount', 'ai-sdlc-runtime', 'ai-sdlc-flow-console', 'console Route: the oauth-proxy identity'),
    ('Role|RoleBinding', 'ai-sdlc-runtime', 'ai-sdlc-flow-console-viewer',
     'console Route: members of --console-route-group may view the console (oauth-proxy SAR)'),
)
KIND_ONLY_OBJECTS = ()
# (object kind, object name, field path) regular expressions -> why the
# OpenShift rendering pins a pod identity instead of letting restricted-v2
# assign one from the namespace range. Each entry must match a pin.
OPENSHIFT_PINNED_IDENTITIES = (
    ('StatefulSet', 'ai-sdlc-postgres', r'\.spec\.template\.spec\.securityContext\.(runAsUser|runAsGroup)',
     'the PostgreSQL image owns its data directory as uid/gid 70; admitted by the nonroot-v2 SCC binding '
     '(templates/openshift.yaml)'),
    ('Deployment', 'ai-sdlc-(worker|verifier)',
     r'\.spec\.template\.spec\.containers\[model-gateway\]\.securityContext\.(runAsUser|runAsGroup)',
     'the model-gateway sidecar runs as uid 1000 in both modes (deployment.yaml, verification.yaml); admitted by '
     'nonroot-v2; step 11 moves the pin into the platform profile'),
    ('Deployment', 'ai-sdlc-verifier', r'\.spec\.template\.spec\.securityContext\.(runAsUser|runAsGroup)',
     'GAP: verification.yaml pins the verifier pod to uid 1000 in both modes, unlike the other release-namespace '
     'Deployments (runAsNonRoot only); admitted by nonroot-v2; step 11 routes it through the platform profile'),
)


def matches(entry, *values):
    return all(re.fullmatch(pattern, value) for pattern, value in zip(entry, values))


def explain(fields, openshift_only, kind_only):
    """(unexplained differences, allowlist entries used)."""
    unexplained, used = [], set()
    for kind, object_name, path in fields:
        entry = next((e for e in RENDER_FIELDS if matches(e, kind, object_name, path)), None)
        if entry is None:
            unexplained.append('%s/%s %s' % (kind, object_name, path))
        used.add(entry)
    for side, allowlist, keys in (('OpenShift', OPENSHIFT_ONLY_OBJECTS, openshift_only),
                                  ('kind', KIND_ONLY_OBJECTS, kind_only)):
        for key in keys:
            entry = next((e for e in allowlist if matches(e, *key)), None)
            if entry is None:
                unexplained.append('only %s renders %s %s/%s' % (side, key[0], key[1], key[2]))
            used.add(entry)
    return unexplained, used - {None}


@functools.lru_cache(maxsize=None)
def scenario_renders(name):
    """(kind documents, OpenShift documents) of a render scenario."""
    openshift_argv = openshift_up.installer_args(RENDER_SCENARIOS[name](), 'plan')
    return render_plan(kind_equivalent(openshift_argv)), render_plan(openshift_argv)


@functools.lru_cache(maxsize=None)
def scenario_differences(name):
    return render_differences(*scenario_renders(name))


class RenderEquivalenceTests(unittest.TestCase):
    """T1: kind and OpenShift render the same chart, except the allowlist."""

    def test_kind_and_openshift_render_differ_only_in_reviewed_fields_and_objects(self):
        require_helm(self)
        used = set()
        for name in RENDER_SCENARIOS:
            unexplained, matched = explain(*scenario_differences(name))
            used |= matched
            with self.subTest(scenario=name):
                self.assertEqual(unexplained, [], 'Unreviewed kind/OpenShift render differences: route each '
                                 'through the platform profile, or add a RENDER_FIELDS or *_ONLY_OBJECTS entry '
                                 'with its reason (docs/architecture/installation-modes.md#6-contract-tests-that-keep-modes-coherent)')
        stale = [e for e in RENDER_FIELDS + OPENSHIFT_ONLY_OBJECTS + KIND_ONLY_OBJECTS if e not in used]
        self.assertEqual(stale, [], 'Allowlist entries no longer needed: delete them')

    def test_an_unreviewed_difference_fails(self):
        def documents(platform, extra=None):
            config = {'kind': 'ConfigMap', 'metadata': {'name': 'ai-sdlc-config'}, 'data': {'A': '1'}}
            if platform == 'openshift':
                config['data']['AI_SDLC_PLATFORM'] = 'openshift'
            return [config] + ([extra] if extra else [])

        route = {'kind': 'Route', 'metadata': {'namespace': 'ai-sdlc-runtime', 'name': 'ai-sdlc-flow-console'}}
        self.assertEqual(explain(*render_differences(documents('kind'), documents('openshift', route)))[0], [])
        stray = documents('openshift', {'kind': 'Secret', 'metadata': {'namespace': 'x', 'name': 'y'}})
        stray[0]['data']['A'] = '2'
        self.assertEqual(explain(*render_differences(documents('kind'), stray))[0],
                         ['ConfigMap/ai-sdlc-config .data.A', 'only OpenShift renders Secret x/y'])

    def test_an_added_empty_rule_or_field_is_a_difference(self):
        # `- {}` appended to an egress list allows all traffic; an empty
        # container must not be indistinguishable from an absent one.
        def policy(egress, **spec):
            return [{'kind': 'NetworkPolicy', 'metadata': {'namespace': 'ai-sdlc-runtime', 'name': 'p'},
                     'spec': dict(spec, egress=egress)}]

        rule = {'to': [{'ipBlock': {'cidr': '203.0.113.0/24'}}]}
        self.assertEqual(explain(*render_differences(policy([rule]), policy([rule, {}])))[0],
                         ['NetworkPolicy/p .spec.egress[1]'])
        self.assertEqual(explain(*render_differences(policy([rule]), policy([rule], ingress=[])))[0],
                         ['NetworkPolicy/p .spec.ingress'])
        self.assertEqual(explain(*render_differences(policy([rule]), policy([rule], podSelector={})))[0],
                         ['NetworkPolicy/p .spec.podSelector'])
        self.assertEqual(flatten({'a': {}, 'b': [], 'c': [{}]}, '', {}),
                         {'.a': '<empty dict>', '.b': '<empty list>', '.c[0]': '<empty dict>'})

    def test_the_openshift_render_pins_only_reviewed_pod_identities(self):
        # A template that pins runAsUser/runAsGroup identically in both modes,
        # bypassing the platform profile, renders no kind/OpenShift difference;
        # on OpenShift restricted-v2 must assign it, so name every pin here.
        require_helm(self)
        used, unexplained = set(), []
        for name in RENDER_SCENARIOS:
            for document in scenario_renders(name)[1]:
                for path in flatten(document, '', {}):
                    if not re.search(r'\.securityContext\.(runAsUser|runAsGroup)$', path):
                        continue
                    key = (document['kind'], document['metadata']['name'], path)
                    entry = next((e for e in OPENSHIFT_PINNED_IDENTITIES if matches(e, *key)), None)
                    if entry is None:
                        unexplained.append('%s/%s %s' % key)
                    used.add(entry)
        self.assertEqual(sorted(set(unexplained)), [], 'The OpenShift render pins these pod identities: route '
                         'them through the platform profile, or add an OPENSHIFT_PINNED_IDENTITIES entry with its reason')
        self.assertEqual([e for e in OPENSHIFT_PINNED_IDENTITIES if e not in used], [],
                         'Pinned identity entries no longer needed: delete them')

    def test_the_kind_side_drops_only_reviewed_openshift_options(self):
        argv = openshift_up.installer_args(RENDER_SCENARIOS['delivery, console route, shared storage class'](), 'plan')
        dropped = set(argv) - set(kind_equivalent(argv))
        self.assertTrue(dropped)
        self.assertLessEqual({a for a in dropped if a.startswith('--')}, set(KIND_EQUIVALENT))
        self.assertLessEqual(set(KIND_EQUIVALENT), set(installer_options()))


# --- Platform values overlays (step 4) --------------------------------------

def plan_helm_input(argv, render=False):
    """(helm template argv, {value file: its parsed content}, rendered output
    or None) of install.py plan for argv, read while the preview's temporary
    value file still exists."""
    captured = []

    def run(command, **kwargs):
        command = [str(part) for part in command]
        if command[1:2] == ['template']:
            files = [command[i + 1] for i, item in enumerate(command) if item == '-f']
            captured.append((command, {f: yaml.safe_load(Path(f).read_text()) or {} for f in files},
                             helm_template(*command[6:]) if render else None))
        return subprocess.CompletedProcess(command, 0, '')

    with patch.object(install, 'tools', return_value={'helm': 'helm'}), patch.object(install, 'run', side_effect=run), \
            patch('builtins.print'):
        install.main(list(argv))
    if len(captured) != 1:
        raise AssertionError('install.py plan rendered the chart %d times' % len(captured))
    return captured[0]


def supplied_values(argv, files, sets=()):
    """The user-supplied values Helm records for a release (helm get values):
    the -f files coalesced in order, then each --set (dotted path=value)."""
    import prepared_configuration
    layers = [files[argv[i + 1]] for i, item in enumerate(argv) if item == '-f']
    for assignment in sets:
        path, value = assignment.split('=', 1)
        layer = yaml.safe_load(value)
        for key in reversed(path.split('.')):
            layer = {key: layer}
        layers.append(layer)
    return prepared_configuration.merge_values(*layers)


def helm_template(*args):
    result = subprocess.run([HELM, 'template', 'ai-sdlc', str(install.CHART), '--namespace', install.NAMESPACE,
                             *[str(a) for a in args]], capture_output=True, text=True, timeout=300)
    if result.returncode:
        raise AssertionError('helm template failed:\n' + result.stderr)
    return result.stdout


def platform_scenarios():
    """(name, platform, plan argv) for every T1 scenario, kind and OpenShift."""
    for name, config in RENDER_SCENARIOS.items():
        openshift_argv = openshift_up.installer_args(config(), 'plan')
        yield name, 'kind', kind_equivalent(openshift_argv)
        yield name, 'openshift', openshift_argv
    yield 'saferus maintenance', 'konflux', ['plan', '--platform', 'konflux', '--profile', 'maintenance',
                                             '--repository', 'os-santiago/saferus', '--environment', 'ai-sdlc-production']


class PlatformOverlayTests(unittest.TestCase):
    """Step 4: per-platform chart values come from one committed overlay per
    --platform, passed with -f on every path, never from an ad-hoc --set."""

    def overlays(self):
        return {path.stem: yaml.safe_load(path.read_text()) for path in sorted(install.PLATFORMS.glob('*.yaml'))}

    def test_every_installer_platform_has_exactly_one_overlay(self):
        self.assertEqual(set(self.overlays()), set(installer_options()['--platform'].choices))
        self.assertEqual(sorted(p.name for p in install.PLATFORMS.iterdir()),
                         sorted(p + '.yaml' for p in installer_options()['--platform'].choices))
        with self.assertRaisesRegex(ValueError, 'No platform values overlay'):
            install.chart_value_files('kubernetes', 'maintenance', install.LOCAL / 'images.lock.json')

    def test_the_overlays_set_only_reviewed_platform_values(self):
        # kind and Konflux run the chart defaults. They stay empty, so the
        # supplied values `helm get values` records for them are unchanged,
        # and so is the prepared configuration's request digest. A new
        # OpenShift value is reviewed here and in T1's allowlist.
        self.assertEqual(self.overlays(), {'kind': {}, 'konflux': {}, 'openshift': {'openshift': {'enabled': True}}})

    def test_no_profile_or_image_lock_sets_an_overlay_key(self):
        # The overlay precedes the profile and the lock: a key both set would
        # make its effective value depend on the -f order.
        keys = set().union(*(self.overlays().values()))
        for path in sorted((install.LOCAL / 'profiles').glob('*.json')) + [install.LOCAL / 'images.lock.json']:
            with self.subTest(path=path.name):
                self.assertFalse(keys & set(json.loads(path.read_text())), path)
        # The generated values (plan's preview, local's public values) follow
        # the overlay: install.generated_values refuses one that sets an
        # overlay key, by key, on both paths.
        for platform, overlay in self.overlays().items():
            self.assertEqual(install.platform_overlay_keys(platform), list(overlay), platform)
        self.assertEqual(install.generated_values('kind', {'openshift': {'enabled': True}}), {'openshift': {'enabled': True}})
        with self.assertRaisesRegex(ValueError, 'must not set platform overlay keys: openshift'):
            install.generated_values('openshift', {'runtime': {}, 'openshift': {'enabled': False}})
        source = (ROOT / 'tools/install.py').read_text()
        self.assertEqual(re.findall(r'json\.dump\((?:generated_values\(args\.platform, )?(\w+)', source).count('public_values'), 1)
        self.assertIn('json.dump(generated_values(args.platform, public_values), values)', source)
        self.assertIn('json.dump(generated_values(args.platform, preview_values), preview)', source)
        for name, platform, argv in platform_scenarios():
            with self.subTest(scenario=name, platform=platform):
                command, files, _ = plan_helm_input(argv)
                preview = command[len(command) - 1 - command[::-1].index('-f') + 1]
                self.assertFalse(keys & set(files[preview]), preview)

    def test_no_installer_path_sets_a_platform_value_outside_the_overlay(self):
        offenders = []
        for path in sorted((ROOT / 'tools').glob('*.py')) + [ROOT / 'install.sh']:
            if path.name.startswith('test_'):
                continue
            for number, line in enumerate(path.read_text().splitlines(), 1):
                # A --set argument, or a values dict built in code.
                if re.search(r"['\"]openshift\.enabled=|['\"]openshift['\"]\s*:\s*\{\s*['\"]enabled", line):
                    offenders.append('%s:%d' % (path.relative_to(ROOT), number))
        self.assertEqual(offenders, [], 'Set per-platform chart values in runtime/k8s/deploy/local/platforms/<platform>.yaml')

    def test_plan_passes_the_platform_overlay_and_no_set(self):
        for name, platform, argv in platform_scenarios():
            with self.subTest(scenario=name, platform=platform):
                command, _, _ = plan_helm_input(argv)
                self.assertFalse([a for a in command if a.startswith('--set')], command)
                files = [command[i + 1] for i, item in enumerate(command) if item == '-f']
                self.assertEqual(files[:4], [str(a) for a in install.chart_value_files(
                    platform, effective_options(argv)['profile'], effective_options(argv)['images'])[1::2]])

    def test_local_installs_with_the_same_value_files_as_plan(self):
        # local needs a cluster, so its Helm call is checked in the source:
        # the plan preview (rendered above) and the install share one list.
        source = (ROOT / 'tools/install.py').read_text()
        files = '*chart_value_files(args.platform, args.profile, args.images)'
        self.assertEqual(source.count(files), 2)
        start = source.index("[binaries['helm'], 'upgrade', '--install', 'ai-sdlc', CHART")
        self.assertIn(files, source[start:source.index("'--wait=legacy'", start)])
        start = source.index("[binaries['helm'], 'template', 'ai-sdlc', CHART")
        self.assertIn(files, source[start:source.index(']', source.index(files, start))])

    def test_releases_installed_with_the_set_flag_re_render_identically(self):
        # Releases up to this step were installed with `--set
        # openshift.enabled=true` after the value files. The upgrade and
        # preparation tools (bootstrap_prepare, runtime_upgrade_pause,
        # initial_activation, ...) re-render a release from `helm get values`.
        # The recorded values of the old form equal those of the overlay, and
        # rendering them alone equals the installer's own render.
        require_helm(self)
        for name, platform, argv in platform_scenarios():
            with self.subTest(scenario=name, platform=platform):
                command, files, rendered = plan_helm_input(argv, render=True)
                self.assertEqual(command[4:6], ['--namespace', install.NAMESPACE])
                overlay = command.index(str(install.platform_overlay(platform)))
                old_command = command[:overlay - 1] + command[overlay + 1:]
                old = supplied_values(old_command, files, ['openshift.enabled=true'] if platform == 'openshift' else [])
                self.assertEqual(supplied_values(command, files), old)
                with tempfile.NamedTemporaryFile(mode='w', suffix='.json') as recorded:
                    json.dump(old, recorded)
                    recorded.flush()
                    self.assertEqual(helm_template('-f', recorded.name), rendered)


# --- T2: option reachability ------------------------------------------------

def _flags(argv):
    return {item for item in argv if item.startswith('--')}


def local_config_options(document):
    """The install.py options a LocalInstallation document sets (install_config)."""
    flags = {action.dest: flag for flag, action in installer_options().items()}
    with tempfile.TemporaryDirectory() as directory:
        path = Path(directory) / 'install.json'
        path.write_text(json.dumps(document))
        values, _ = install_config.load(path)
    return {flags[key] for key in values}


LOCAL_BASE = {'apiVersion': 'ai-sdlc.io/local-install/v1', 'kind': 'LocalInstallation', 'cluster': 'ai-sdlc',
              'provider': 'docker', 'repository': MANIFEST_REPOSITORY, 'environment': 'ai-sdlc-production',
              'profile': 'verification', 'images': 'images.lock.json'}
# Every LocalInstallation field, over the two documents the schema allows.
LOCAL_DOCUMENTS = (
    dict(LOCAL_BASE, platform='kind', projectManifest=str(MANIFEST), independentReview=True, reviewRepair=True,
         reviewVerdictReask=True, externalReviewRepair=True, externalReviewActors=['coderabbitai'],
         externalReviewResolveNotApplicable=True, ciFailureRepair=True, publication=True, merge=True, delivery=True,
         runtimeClass='ai-sdlc-offline', generationSeconds=900, generationSteps=32, generationAnswerTokens=6000),
    dict(LOCAL_BASE, repository='os-santiago/saferus', platform='konflux', buildBundle='bundle.json',
         independentReview=True, publication=True, merge=True),
)

# Every field of the OpenShift beta install section, console.route and
# storage. The first configuration keeps the administrator kubeconfig
# (configureOpenShiftPipelines is passed through); the second uses the
# installer service account (--admin-user) and up --refresh-model-credential.
OPENSHIFT_INSTALL = {
    'repository': MANIFEST_REPOSITORY, 'environment': 'ai-sdlc-production', 'profile': 'verification',
    'images': 'images.lock.json', 'runtimeClass': 'kata', 'githubAuth': 'gh-cli',
    'independentReview': True, 'publication': True, 'merge': True, 'reviewRepair': True, 'reviewVerdictReask': True,
    'verificationRepair': True, 'repairBudget': 'per-kind', 'admissionFeedback': True, 'ciFailureRepair': True, 'skipModelProbe': True,
    'tektonCI': True, 'delivery': True, 'deliveryApproval': True, 'flowConsole': True, 'dependencyOverlay': True,
    'dependencyCacheAuto': True, 'verificationDependencyMaintenance': True,
    'codexAuthFile': 'codex.json', 'modelUpstream': 'upstream.json', 'modelCredentialFile': 'token.txt', 'modelUpstreamCaFile': 'ca.pem',
    'projectManifest': str(MANIFEST),
    'generationSeconds': 900, 'generationSteps': 32, 'generationAnswerTokens': 6000, 'generationToolCalls': 2,
    'generationToolSeconds': 300, 'tektonCINodeSelector': {'node-role.kubernetes.io/worker': ''},
    'configureOpenShiftPipelines': True,
    'deliveryRegistry': {'mode': 'external', 'host': 'registry.example.com', 'pushSecret': 'push',
                         'egressCIDRs': ['203.0.113.0/24'], 'insecure': True},
    'vulnerabilityIntake': {'login': 'intake-bot', 'policy': 'policy.json'},
    'productionUrl': 'https://production.example.com/', 'timeout': '20m',
    'repositoryManager': {'mode': 'nexus', 'acceptTerms': True, 'egressCIDRs': ['203.0.113.0/24']},
    'dependencyProxy': 'maven', 'externalReviewRepair': {'actors': ['coderabbitai'], 'resolveNotApplicable': True},
    'dependencyCacheWarm': {'enabled': True, 'seconds': 600, 'ciSeconds': 600, 'required': True},
    'deliveryApprovalTimeoutHours': 48, 'deliveryImages': 'delivery-images.json', 'consoleImages': 'console-images.json',
    'tektonCIPipelinesOperatorUser': 'system:serviceaccount:openshift-operators:openshift-pipelines-operator',
    'tektonCIRepositories': [MANIFEST_REPOSITORY, 'os-santiago/ai-sdlc'], 'tektonCICandidatePods': 2,
    'tektonCIFetchPods': 2, 'dependencyOverlaySize': '4Gi', 'dependencyOverlayWait': 1500,
    'dependencyCacheAutoSize': '16Gi', 'dependencyCacheAutoWait': 1800}
# The second configuration uses an existing repository manager (mode
# external); the dependency overlay does not take its credential yet.
OPENSHIFT_INSTALL_EXTERNAL = {
    key: value for key, value in OPENSHIFT_INSTALL.items()
    if key not in ('dependencyOverlay', 'dependencyOverlaySize', 'dependencyOverlayWait')}
OPENSHIFT_INSTALL_EXTERNAL['repositoryManager'] = {
    'mode': 'external', 'url': 'https://nexus.example.com/repository/maven-public/',
    'credentialFile': 'repository-manager.txt', 'egressCIDRs': ['10.20.0.0/24']}
OPENSHIFT_ROUTE = dict(ROUTE, cookieSecret='ai-sdlc-flow-console-proxy', host='console.apps.example.com',
                       apiServerCIDRs=['10.0.0.1/32'], cookieExpireHours=8)
OPENSHIFT_STORAGE = {'storageClass': 'lvms-vg1', 'sharedStorageClass': 'nfs-rwx'}


def openshift_configurations():
    common = dict(console={'route': dict(OPENSHIFT_ROUTE)}, storage=dict(OPENSHIFT_STORAGE),
                  admins={'group': 'ai-sdlc-admins', 'users': []})
    administrator = openshift_config(copy.deepcopy(OPENSHIFT_INSTALL), installerIdentity={'mode': 'kubeconfig'}, **common)
    service_account = openshift_config(copy.deepcopy(OPENSHIFT_INSTALL_EXTERNAL), installerIdentity={'mode': 'serviceaccount'},
                                       **common)
    # Set by up --refresh-model-credential after validation, never in the file.
    service_account['refreshModelCredential'] = True
    return administrator, service_account


def openshift_options():
    return set().union(*(_flags(openshift_up.installer_args(config, 'local')) for config in openshift_configurations()))


QUICKSTART_ANSWERS = {
    'apiVersion': install_quickstart.API_VERSION, 'kind': install_quickstart.KIND, 'cluster': 'ai-sdlc-eval',
    'repository': MANIFEST_REPOSITORY, 'profile': 'delivery', 'provider': 'docker', 'githubAuth': 'gh-cli',
    'images': '/fixture/images.lock.json', 'modelUpstream': '/fixture/upstream.json',
    'modelCredentialFile': '/fixture/token.txt', 'bridgeConfig': '/fixture/bridge.json',
    'projectManifest': str(MANIFEST), 'flowConsole': True, 'admissionFeedback': True, 'skipModelProbe': True,
    'workers': 2, 'timeout': '20m'}


def quickstart_options():
    """What quickstart passes to local: its install.json plus cli_options."""
    answers = install_quickstart.validate(dict(QUICKSTART_ANSWERS))
    files = {key: Path(answers[key]) for key in install_quickstart.PATHS if answers.get(key)}
    document = install_quickstart.installation(answers, files, MANIFEST)
    document['projectManifest'] = str(MANIFEST)
    return local_config_options(document) | _flags(install_quickstart.cli_options(answers, files, 'local'))


# Reasons shared by several surfaces.
DOCUMENT = 'the configuration document itself (--config)'
HOST = 'the host subcommand (inotify sysctl), not an installation option'
ROTATION = 'a one-off credential rotation, never recorded as desired state'
REPOSITORY_ROTATION = 'the internal installer run of repository rotate, bound to its live intent file (#1643)'
KONFLUX = 'the frozen Konflux/Saferus prepared path (E4), outside the installation modes of #1597'
KIND_PROVISIONING = 'kind cluster provisioning or the host model bridge (F12; step 9 moves it to cluster kind up)'
LOCAL_NO_OPENSHIFT = 'LocalInstallation v1 refuses platform openshift (F1; step 8, installation document v2)'
LOCAL_GAP = 'GAP F1: LocalInstallation v1 holds 25 fields (step 8, installation document v2)'
LOCAL_CREDENTIAL = 'credential paths stay CLI flags in LocalInstallation; openshift-beta records them (F3; step 8)'
QUICKSTART_SUBSET = 'quickstart is a guided first install on kind with a fixed delivery bundle (step 8 makes it write v2)'
QUICKSTART_NOT_KIND = 'quickstart installs on kind only; an OpenShift option does not apply'
QUICKSTART_ADVANCED = 'GAP: quickstart offers no way to enable it; edit install.json or use local (step 8)'

KONFLUX_OPTIONS = ('--build-bundle', '--configure-prepared', '--provenance-trust', '--build-images', '--release-target',
                   '--browser-profile', '--release-images')
KIND_OPTIONS = ('--provider', '--workers', '--node-pids-limit', '--node-memory', '--node-cpus', '--shared-storage',
                '--resource-check', '--resource-margin', '--bridge-config')
OPENSHIFT_OPTIONS = ('--kubeconfig', '--context', '--admin-group', '--admin-user', '--tekton-ci-node-selector',
                     '--tekton-ci-pipelines-operator-user', '--configure-openshift-pipelines', '--shared-storage-class',
                     '--console-route', '--console-route-group', '--console-route-proxy-image',
                     '--console-route-cookie-secret', '--console-route-host', '--console-route-oauth-cidr',
                     '--console-route-api-cidr', '--console-route-cookie-expire-hours')
# Feature options only the OpenShift beta install section expresses (F2 closed
# there by step 2; LocalInstallation and quickstart follow in step 8).
FEATURE_GAPS = ('--repository-manager-url', '--tekton-ci-candidate-pods', '--tekton-ci-fetch-pods',
                '--tekton-ci-repository', '--dependency-overlay-size', '--dependency-overlay-wait',
                '--dependency-cache-auto-size', '--dependency-cache-auto-wait', '--delivery-approval-timeout-hours',
                '--delivery-images', '--console-images')
# Feature options the OpenShift beta install section reaches and the
# LocalInstallation document does not.
LOCAL_FEATURE_GAPS = ('--admission-feedback', '--delivery-approval', '--delivery-registry',
                      '--delivery-registry-egress-cidr', '--delivery-registry-host', '--delivery-registry-insecure',
                      '--delivery-registry-push-secret', '--dependency-cache-auto', '--dependency-cache-warm-ci-seconds',
                      '--dependency-cache-warm-required', '--dependency-cache-warm-seconds', '--dependency-overlay',
                      '--dependency-proxy', '--flow-console', '--generation-tool-calls', '--generation-tool-seconds',
                      '--github-auth', '--model-upstream', '--model-upstream-ca-file', '--production-url', '--repository-manager',
                      '--repository-manager-accept-terms', '--repository-manager-egress-cidr', '--skip-model-probe',
                      '--repair-budget', '--storage-class', '--tekton-ci', '--timeout', '--verification-dependency-maintenance',
                      '--verification-repair', '--vulnerability-intake', '--vulnerability-intake-login',
                      '--vulnerability-intake-policy')

# surface -> {option: why it is not reachable from that surface today}.
# A later step that closes a gap deletes the entry; an entry for an option
# the surface reaches, or that install.py no longer has, fails.
UNREACHABLE = {
    'LocalInstallation (install_config)': {
        '--config': DOCUMENT, '--configure-host': HOST, '--rotation-intent': REPOSITORY_ROTATION,
        '--refresh-github-credential': ROTATION, '--refresh-model-credential': ROTATION,
        **dict.fromkeys(set(KONFLUX_OPTIONS) - {'--build-bundle'}, KONFLUX),
        '--bridge-config': KIND_PROVISIONING, '--node-pids-limit': KIND_PROVISIONING, '--node-memory': KIND_PROVISIONING,
        '--node-cpus': KIND_PROVISIONING, '--workers': KIND_PROVISIONING, '--shared-storage': KIND_PROVISIONING,
        '--resource-check': KIND_PROVISIONING, '--resource-margin': KIND_PROVISIONING,
        **dict.fromkeys(OPENSHIFT_OPTIONS, LOCAL_NO_OPENSHIFT),
        '--codex-auth-file': LOCAL_CREDENTIAL, '--model-credential-file': LOCAL_CREDENTIAL,
        '--repository-manager-credential-file': LOCAL_CREDENTIAL,
        **dict.fromkeys(FEATURE_GAPS + LOCAL_FEATURE_GAPS, LOCAL_GAP),
    },
    'openshift-beta install (openshift_up.installer_args)': {
        '--config': DOCUMENT, '--configure-host': HOST, '--refresh-github-credential': ROTATION,
        '--rotation-intent': REPOSITORY_ROTATION,
        **dict.fromkeys(KONFLUX_OPTIONS, KONFLUX),
        **dict.fromkeys(KIND_OPTIONS, KIND_PROVISIONING),
    },
    'quickstart (install.json + cli_options)': {
        '--config': DOCUMENT, '--configure-host': HOST, '--rotation-intent': REPOSITORY_ROTATION,
        '--refresh-github-credential': ROTATION, '--refresh-model-credential': ROTATION,
        **dict.fromkeys(KONFLUX_OPTIONS, KONFLUX),
        '--node-pids-limit': KIND_PROVISIONING, '--node-memory': KIND_PROVISIONING, '--node-cpus': KIND_PROVISIONING,
        '--shared-storage': KIND_PROVISIONING, '--resource-check': KIND_PROVISIONING,
        '--resource-margin': KIND_PROVISIONING,
        '--platform': 'quickstart always installs on kind, the installer default',
        **dict.fromkeys(OPENSHIFT_OPTIONS + ('--runtime-class',), QUICKSTART_NOT_KIND),
        '--codex-auth-file': QUICKSTART_SUBSET + '; it takes a model upstream instead',
        '--generation-seconds': QUICKSTART_SUBSET, '--generation-steps': QUICKSTART_SUBSET,
        '--generation-answer-tokens': QUICKSTART_SUBSET, '--review-verdict-reask': QUICKSTART_SUBSET,
        '--external-review-repair': QUICKSTART_SUBSET, '--external-review-actor': QUICKSTART_SUBSET,
        '--external-review-resolve-not-applicable': QUICKSTART_SUBSET, '--ci-failure-repair': QUICKSTART_SUBSET,
        **dict.fromkeys(FEATURE_GAPS + tuple(set(LOCAL_FEATURE_GAPS) - {
            '--admission-feedback', '--flow-console', '--github-auth', '--model-upstream', '--skip-model-probe',
            '--timeout'}) + ('--delivery', '--repository-manager-credential-file'), QUICKSTART_ADVANCED),
    },
}


def schema_fields(schema, prefix=''):
    """Dotted paths of every property a JSON schema object declares, into
    nested objects that declare properties of their own."""
    fields = set()
    for key, item in schema.get('properties', {}).items():
        fields.add(prefix + key)
        if isinstance(item, dict) and 'properties' in item:
            fields |= schema_fields(item, prefix + key + '.')
    return fields


def fixture_fields(documents, schema, prefix=''):
    """The same dotted paths, as set by the fixture documents."""
    fields = set()
    properties = schema.get('properties', {})
    for document in documents:
        for key, value in document.items():
            fields.add(prefix + key)
            if isinstance(value, dict) and 'properties' in properties.get(key, {}):
                fields |= fixture_fields([value], properties[key], prefix + key + '.')
    return fields


class OptionReachabilityTests(unittest.TestCase):
    """T2: every installer option is reachable from every config surface,
    or named in that surface's UNREACHABLE allowlist."""

    def surfaces(self):
        return {'LocalInstallation (install_config)': set().union(*map(local_config_options, LOCAL_DOCUMENTS)),
                'openshift-beta install (openshift_up.installer_args)': openshift_options(),
                'quickstart (install.json + cli_options)': quickstart_options()}

    def test_every_installer_option_is_reachable_or_named_as_a_gap(self):
        options = set(installer_options())
        for surface, reached in self.surfaces().items():
            allowlist = UNREACHABLE[surface]
            with self.subTest(surface=surface):
                self.assertLessEqual(reached, options, 'The surface emits options install.py does not have')
                self.assertEqual(sorted(options - reached - set(allowlist)), [],
                                 'Installer options this surface cannot reach: map them, or name each gap in '
                                 'UNREACHABLE with its reason (docs/architecture/installation-modes.md)')
                self.assertEqual(sorted(set(allowlist) & reached), [],
                                 'Now reachable: delete these UNREACHABLE entries')
                self.assertEqual(sorted(set(allowlist) - options), [],
                                 'install.py no longer has these options: delete the entries')

    def test_the_option_registry_declares_what_each_surface_reaches(self):
        # tools/install_options.py is the source of truth: a surface that
        # starts or stops reaching an option changes its registry entry.
        declared = {'LocalInstallation (install_config)': 'local',
                    'openshift-beta install (openshift_up.installer_args)': 'openshift',
                    'quickstart (install.json + cli_options)': 'quickstart'}
        for surface, reached in self.surfaces().items():
            with self.subTest(surface=surface):
                self.assertEqual(sorted(option.flag for option in install_options.OPTIONS
                                        if getattr(option, declared[surface])), sorted(reached))

    def test_the_fixtures_cover_every_field_of_each_surface(self):
        # Otherwise a new config field, nested ones included, would not be
        # exercised by the test above.
        local = json.loads((ROOT / 'spec/local-install.schema.json').read_text())
        self.assertEqual(fixture_fields(LOCAL_DOCUMENTS, local), schema_fields(local))
        beta = json.loads((ROOT / 'spec/openshift-beta.schema.json').read_text())['properties']
        self.assertEqual(fixture_fields([OPENSHIFT_INSTALL, OPENSHIFT_INSTALL_EXTERNAL], beta['install']),
                         schema_fields(beta['install']))
        route = beta['console']['properties']['route']
        self.assertEqual(fixture_fields([OPENSHIFT_ROUTE], route),
                         schema_fields(route) - {'prepare', 'members'})   # up's own Route preparation, not installer options
        self.assertEqual(fixture_fields([OPENSHIFT_STORAGE], beta['storage']), schema_fields(beta['storage']))
        self.assertEqual(set(QUICKSTART_ANSWERS) | {'release', 'allowReleaseMismatch', 'resolvedRevision', 'recorded',
                                                    'modelPreset', 'modelUrl', 'generateManifest'},
                         set(install_quickstart.REQUIRED) | set(install_quickstart.OPTIONAL))

    def test_a_fixture_missing_a_nested_field_is_caught(self):
        install_schema = json.loads((ROOT / 'spec/openshift-beta.schema.json').read_text())['properties']['install']
        fixture, external = copy.deepcopy(OPENSHIFT_INSTALL), copy.deepcopy(OPENSHIFT_INSTALL_EXTERNAL)
        for document in (fixture, external):
            del document['dependencyCacheWarm']['enabled']
        self.assertEqual(schema_fields(install_schema) - fixture_fields([fixture, external], install_schema),
                         {'dependencyCacheWarm.enabled'})
        # A free-form map (no declared properties) contributes only its key.
        self.assertIn('tektonCINodeSelector', fixture_fields([fixture], install_schema))
        self.assertNotIn('tektonCINodeSelector.node-role.kubernetes.io/worker', fixture_fields([fixture], install_schema))

    def test_the_fixtures_are_valid_documents_of_their_schemas(self):
        # Field names alone do not prove the fixtures exercise valid values.
        try:
            import jsonschema
        except ImportError:
            self.skipTest('jsonschema is installed by tools/quality-requirements.txt')
        local = json.loads((ROOT / 'spec/local-install.schema.json').read_text())
        for document in LOCAL_DOCUMENTS:
            with self.subTest(document=document['platform']):
                jsonschema.Draft202012Validator(local).validate(document)
        beta = json.loads((ROOT / 'spec/openshift-beta.schema.json').read_text())
        for config in openshift_configurations():
            config = {key: value for key, value in config.items() if key != 'refreshModelCredential'}
            with self.subTest(installerIdentity=config['installerIdentity']['mode']):
                jsonschema.Draft202012Validator(beta).validate(config)


# --- T3: registry = installer and schemas ---------------------------------

def option_kind(action):
    """The registry kind of an argparse action."""
    if isinstance(action, argparse._StoreTrueAction):
        return install_options.FLAG
    if isinstance(action, argparse._AppendAction):
        return install_options.LIST
    if action.choices is not None:
        return install_options.CHOICE
    return {int: install_options.INT, Path: install_options.PATH, None: install_options.STR}[action.type]


def schema_property(schema, path):
    """The schema of a dotted property path, or None."""
    for key in path.split('.'):
        schema = schema.get('properties', {}).get(key)
        if schema is None:
            return None
    return schema


class OptionRegistryTests(unittest.TestCase):
    """T3: tools/install_options.py is the source of truth for the options."""

    def test_the_registry_lists_every_installer_option_with_its_kind_and_default(self):
        actions = installer_options()
        self.assertEqual(sorted(install_options.BY_FLAG), sorted(actions),
                         'Add the option to tools/install_options.py (or delete its entry)')
        for flag, action in actions.items():
            option = install_options.BY_FLAG[flag]
            with self.subTest(flag=flag):
                self.assertEqual(option.kind, option_kind(action))
                self.assertEqual(option.default, action.default)
                self.assertEqual(install_options.dest(option), action.dest)

    def test_the_local_installation_fields_are_the_registry_fields(self):
        schema = json.loads((ROOT / 'spec/local-install.schema.json').read_text())
        self.assertEqual(set(schema['properties']) - {'apiVersion', 'kind'}, set(install_options.local_fields()))
        self.assertEqual(set(install_config.FIELDS), set(schema['properties']) - {'apiVersion', 'kind'})
        self.assertEqual(set(install_config.REQUIRED), set(schema['required']) - {'apiVersion', 'kind'})

    def test_the_openshift_fields_are_the_registry_fields(self):
        schema = json.loads((ROOT / 'spec/openshift-beta.schema.json').read_text())
        install_schema = schema['properties']['install']
        self.assertEqual(set(install_schema['properties']), install_options.install_fields())
        self.assertEqual(openshift_up.INSTALL_FIELDS, install_options.install_fields())
        for option in install_options.OPTIONS:
            path = option.openshift
            if path is None or path.startswith(('up --', 'fixed: ')):
                continue
            with self.subTest(flag=option.flag):
                self.assertIsNotNone(schema_property(schema, path), path + ' is not an openshift-beta property')
        expected = {install_options.FLAG: 'boolean', install_options.INT: 'integer', install_options.STR: 'string',
                    install_options.PATH: 'string', install_options.LIST: 'array'}
        for option in install_options.OPTIONS:
            if not option.generic:
                continue
            field = schema_property(schema, option.openshift)
            with self.subTest(flag=option.flag):
                self.assertEqual(field.get('type'), expected[option.kind])
                if option.kind == install_options.INT:
                    self.assertEqual((field['minimum'], field['maximum']), option.bounds)

    def test_the_generic_fields_carry_the_installer_rules(self):
        import dependency_cache_auto_install
        import dependency_overlay_install
        bounds = install_options.integer_bounds()
        installer = {'generationToolCalls': (candidate_install.MIN_TOOL_CALLS, candidate_install.MAX_TOOL_CALLS),
                     'generationToolSeconds': (candidate_install.MIN_TOOL_SECONDS, candidate_install.MAX_TOOL_SECONDS),
                     'dependencyOverlayWait': (dependency_overlay_install.MIN_WAIT, dependency_overlay_install.MAX_WAIT),
                     'dependencyCacheAutoWait': (dependency_cache_auto_install.MIN_WAIT,
                                                 dependency_cache_auto_install.MAX_WAIT),
                     'tektonCICandidatePods': (1, tekton_ci_install.MAX_PODS),
                     'tektonCIFetchPods': (1, tekton_ci_install.MAX_PODS),
                     'generationSeconds': (candidate_install.MIN_GENERATION_SECONDS,
                                           candidate_install.MAX_GENERATION_SECONDS),
                     'generationSteps': (candidate_install.MIN_GENERATION_STEPS,
                                         candidate_install.MAX_GENERATION_STEPS),
                     'generationAnswerTokens': (candidate_install.MIN_ANSWER_TOKENS,
                                                candidate_install.MAX_ANSWER_TOKENS),
                     'deliveryApprovalTimeoutHours': (install.MIN_APPROVAL_TIMEOUT_HOURS,
                                                      install.MAX_APPROVAL_TIMEOUT_HOURS)}
        # Every generic integer field is bounded by the installer's own constants.
        self.assertEqual(set(installer), set(bounds))
        for field, rule in installer.items():
            self.assertEqual(bounds[field], rule, field)
        # The LocalInstallation schema states the same bounds.
        local_schema = json.loads((ROOT / 'spec/local-install.schema.json').read_text())
        for option in install_options.OPTIONS:
            if option.local and option.bounds:
                field = local_schema['properties'][option.local]
                self.assertEqual((field['minimum'], field['maximum']), option.bounds, option.local)
        install_schema = json.loads((ROOT / 'spec/openshift-beta.schema.json').read_text())['properties']['install']
        self.assertEqual(set(openshift_up.STRING_PATTERNS), {field for field, _ in openshift_up.STRING_FLAGS})
        self.assertEqual(set(openshift_up.LIST_PATTERNS), {field for field, _ in openshift_up.LIST_FLAGS})
        for field, (pattern, longest) in openshift_up.STRING_PATTERNS.items():
            field_schema = install_schema['properties'][field]
            self.assertEqual((field_schema['pattern'], field_schema['maxLength']), ('^' + pattern.pattern + '$', longest),
                             field)
        for field, (pattern, most, longest) in openshift_up.LIST_PATTERNS.items():
            items = install_schema['properties'][field]
            self.assertEqual((items['items']['pattern'], items['maxItems'], items['items']['maxLength']),
                             ('^' + pattern.pattern + '$', most, longest), field)
        # The installer's grammars, not looser ones: CI repositories are
        # lowercase (tekton_ci_install.REPOSITORY, #1610 audit note b).
        self.assertIs(openshift_up.LIST_PATTERNS['tektonCIRepositories'][0], tekton_ci_install.REPOSITORY)
        self.assertIs(openshift_up.STRING_PATTERNS['tektonCIPipelinesOperatorUser'][0],
                      tekton_ci_install.SERVICE_ACCOUNT_USER)
        # Every refinement names a generic field and a boolean feature.
        generic = {field for kind in install_options.KINDS for field, _ in install_options.generic(kind)}
        features = {field for field, _ in openshift_up.BOOLEAN_FLAGS}
        for field, feature in openshift_up.REFINES.items():
            self.assertIn(field, generic)
            self.assertIn(feature, features)

    def test_each_length_cap_is_the_longest_value_its_grammar_admits(self):
        # #1610 audit note c: a cap stricter (or looser) than the installer's
        # grammar refuses (or admits) what the installer would not.
        longest = {'dependencyOverlaySize': '999Gi', 'dependencyCacheAutoSize': '999Gi', 'repairBudget': 'per-kind',
                   'tektonCIPipelinesOperatorUser': 'system:serviceaccount:' + 'n' * 63 + ':' + 's' * 253}
        for field, (pattern, cap) in openshift_up.STRING_PATTERNS.items():
            with self.subTest(field=field):
                self.assertTrue(pattern.fullmatch(longest[field]))
                self.assertEqual(len(longest[field]), cap)
                self.assertIsNone(pattern.fullmatch(longest[field] + 's'))
        repository = 'o' * 100 + '/' + 'r' * 100
        pattern, _, cap = openshift_up.LIST_PATTERNS['tektonCIRepositories']
        self.assertTrue(pattern.fullmatch(repository))
        self.assertEqual(len(repository), cap)
        self.assertIsNone(pattern.fullmatch(repository + 'r'))

    def test_openshift_up_refuses_what_the_installer_refuses(self):
        base = {'repository': MANIFEST_REPOSITORY, 'profile': 'verification', 'tektonCI': True}
        user = 'system:serviceaccount:' + 'n' * 63 + ':' + 's' * 253
        openshift_config(dict(base, tektonCIPipelinesOperatorUser=user))
        tekton_ci_install.ci_manifests('openshift', pipelines_operator_user=user)
        refused = (dict(base, tektonCIRepositories=['Os-Santiago/Quarkus-Super-Heroes']),
                   dict(base, generationSeconds=candidate_install.MIN_GENERATION_SECONDS - 1),
                   dict(base, generationSteps=candidate_install.MAX_GENERATION_STEPS + 1),
                   dict(base, generationAnswerTokens=candidate_install.MAX_ANSWER_TOKENS + 1))
        for spec in refused:
            with self.subTest(spec=spec):
                with self.assertRaises(ValueError):
                    openshift_config(spec)
        with self.assertRaises(ValueError):
            tekton_ci_install.cache_claim('Os-Santiago/Quarkus-Super-Heroes')

    def test_the_local_only_fields_are_exactly_the_credentials_and_cluster_changes(self):
        # #1610 audit note a: dropping one from LOCAL_ONLY would hand a
        # credential path to the offline plan.
        self.assertEqual(set(openshift_up.LOCAL_ONLY), {'timeout', 'codexAuthFile', 'modelCredentialFile',
                                                         'repositoryManager.credentialFile',
                                                         'configureOpenShiftPipelines'})

    def test_each_option_has_one_default_the_installer_applies(self):
        """Step 5: the registry's value of an option is what the installer
        applies without it; a new value needs its installer counterpart here."""
        import dependency_cache_auto_install
        import dependency_cache_warm_install
        import dependency_overlay_install
        import host_resources
        main = effective_options(['plan'])
        installer = {flag: main[install_options.dest(install_options.BY_FLAG[flag])]
                     for flag in ('--platform', '--cluster', '--provider', '--repository', '--environment',
                                  '--profile')}
        installer.update({
            '--images': install.LOCAL / 'images.lock.json',
            '--delivery-approval-timeout-hours': yaml.safe_load((install.CHART / 'values.yaml').read_text())
            ['delivery']['approval']['timeoutHours'],
            '--delivery-registry': delivery_registry.DEFAULT_MODE,
            '--dependency-overlay-size': dependency_overlay_install.DEFAULT_SIZE,
            '--dependency-overlay-wait': dependency_overlay_install.DEFAULT_WAIT,
            '--dependency-cache-auto-size': dependency_cache_auto_install.DEFAULT_SIZE,
            '--dependency-cache-auto-wait': dependency_cache_auto_install.DEFAULT_WAIT,
            '--dependency-cache-warm-ci-seconds': dependency_cache_warm_install.DEFAULT_CI_SECONDS,
            '--tekton-ci-pipelines-operator-user': tekton_ci_install.OPENSHIFT_PIPELINES_OPERATOR_USER,
            '--tekton-ci-candidate-pods': tekton_ci_install.DEFAULT_PODS['candidate'],
            '--tekton-ci-fetch-pods': tekton_ci_install.DEFAULT_PODS['fetch'],
            '--resource-check': host_resources.resolve_mode(None),
            '--resource-margin': host_resources.margin_percent(None),
            '--generation-seconds': candidate_install.DEFAULT_GENERATION_SECONDS,
            '--generation-steps': candidate_install.DEFAULT_GENERATION_STEPS,
            '--generation-answer-tokens': candidate_install.DEFAULT_ANSWER_TOKENS,
            '--generation-tool-seconds': candidate_install.DEFAULT_TOOL_SECONDS,
        })
        valued = {option.flag for option in install_options.OPTIONS
                  if option.value is not None and option.default is None}
        self.assertEqual(sorted(valued), sorted(installer), 'Name the installer constant of each registry value')
        for flag, applied in installer.items():
            value = install_options.value(flag)
            with self.subTest(flag=flag):
                self.assertEqual(ROOT / value if flag == '--images' else value, applied)
        # The named platform and entry-point defaults.
        sandbox, = install_options.PLATFORM_DEFAULTS
        self.assertEqual((sandbox.flag, sandbox.platform, sandbox.value),
                         ('--generation-tool-seconds', 'openshift', candidate_install.SANDBOX_TOOL_SECONDS))
        self.assertTrue(candidate_install.vm_sandbox_runtime('openshift', 'kata'))
        self.assertFalse(candidate_install.vm_sandbox_runtime('kind', 'kata'))
        warm = install_options.entry_default('--dependency-cache-warm-seconds', install_options.OPENSHIFT_UP)
        self.assertEqual(warm.value, dependency_cache_warm_install.DEFAULT_SECONDS)
        self.assertEqual(install_quickstart.DEFAULT_ENVIRONMENT, install_options.value('--environment'))
        self.assertEqual((openshift_up.ENVIRONMENT, openshift_up.GITHUB_AUTH),
                         (install_options.value('--environment'), install_options.value('--github-auth')))

    def test_the_schemas_declare_the_registry_defaults(self):
        """An optional, non-path, non-switch field documents its default as
        the schema's default: the registry value, or for openshift-beta the
        openshift up entry default. No other field declares one."""
        documents = {'local': json.loads((ROOT / 'spec/local-install.schema.json').read_text()),
                     'openshift': json.loads((ROOT / 'spec/openshift-beta.schema.json').read_text())}
        for option in install_options.OPTIONS:
            for surface, schema in documents.items():
                path = getattr(option, surface)
                if not path or path.startswith(('up --', 'fixed: ')) or (surface == 'openshift'
                                                                          and not path.startswith('install.')):
                    continue
                parent = schema_property(schema, path.rsplit('.', 1)[0]) if '.' in path else schema
                field = schema_property(schema, path)
                entry = install_options.entry_default(option.flag, install_options.OPENSHIFT_UP)
                value = entry.value if surface == 'openshift' and entry else option.value
                if option.kind in (install_options.PATH, install_options.FLAG) or path.rsplit('.', 1)[-1] in \
                        parent.get('required', ()):
                    value = None
                with self.subTest(flag=option.flag, surface=surface):
                    self.assertEqual(field.get('default'), value)

    def test_the_quickstart_answers_exist(self):
        answers = set(install_quickstart.REQUIRED) | set(install_quickstart.OPTIONAL)
        for option in install_options.OPTIONS:
            answer = option.quickstart
            if answer is None or answer.startswith('fixed: '):
                continue
            with self.subTest(flag=option.flag):
                if answer == install_options.DELIVERY_BUNDLE:
                    self.assertIn(option.local, install_quickstart.PROFILES['delivery'])
                else:
                    self.assertIn(answer, answers)

    def test_every_option_declares_its_scope(self):
        # The registry's scopes (#1640), frozen here so a reclassification is
        # a reviewed change: the repository-scoped options are what a rotation
        # (install_rotation.rotation_variant) rebinds or drops.
        for option in install_options.OPTIONS:
            with self.subTest(flag=option.flag):
                self.assertIn(option.scope, install_options.SCOPES)
        self.assertEqual(set(install_options.repository_scoped()), REPOSITORY_SCOPED)
        covered = [flag for rule in install_rotation.RULES for flag in rule.flags]
        self.assertCountEqual(covered, install_options.repository_scoped(),
                              'Each repository-scoped option is in exactly one install_rotation rule')

    def test_every_install_field_has_one_scope(self):
        scopes = {}
        for option in install_options.OPTIONS:
            field = install_options.install_field(option)
            if field is not None:
                scopes.setdefault(field, set()).add(option.scope)
        self.assertEqual({field: found for field, found in scopes.items() if len(found) > 1}, {})


# The operator's repository-scoped options (epic #1639, #1640), plus the
# options the installer refuses without one of them: --external-review-repair
# and --external-review-resolve-not-applicable need the reviewer logins
# (--external-review-actor), --generation-tool-seconds the manifest's
# tekton.tools like --generation-tool-calls, and the --dependency-overlay
# size and wait the overlay.
REPOSITORY_SCOPED = {
    '--repository', '--project-manifest', '--build-bundle', '--tekton-ci-repository',
    '--delivery', '--delivery-approval', '--delivery-approval-timeout-hours', '--delivery-registry',
    '--delivery-registry-host', '--delivery-registry-push-secret', '--delivery-registry-insecure',
    '--delivery-registry-egress-cidr', '--delivery-images',
    '--vulnerability-intake', '--vulnerability-intake-login', '--vulnerability-intake-policy',
    '--dependency-overlay', '--dependency-overlay-size', '--dependency-overlay-wait',
    '--dependency-cache-auto', '--dependency-cache-auto-size', '--dependency-cache-auto-wait',
    '--dependency-cache-warm-seconds', '--dependency-cache-warm-ci-seconds', '--dependency-cache-warm-required',
    '--generation-tool-calls', '--generation-tool-seconds',
    '--external-review-actor', '--external-review-repair', '--external-review-resolve-not-applicable',
}


# --- T4: defaults parity ----------------------------------------------------

# Where the installation goes, not what it does: these differ by platform
# and front door by design (target, provisioning, the document itself).
TARGET_OPTIONS = {'command', 'config', 'platform', 'cluster', 'kubeconfig', 'context', 'provider', 'workers',
                  'runtime_class', 'admin_group', 'admin_user', 'project_manifest', 'model_upstream', 'images'}
# Step 5: an option's effective default is its registry value; a front door
# may differ only through a named install_options.ENTRY_DEFAULTS entry.
CHECKOUT_LOCK = install_options.CHECKOUT_LOCK
DOORS = {'local': install_options.LOCAL, 'quickstart': install_options.QUICKSTART,
         'openshift up': install_options.OPENSHIFT_UP}


def effective(key, value):
    """An option's effective value: absent means its registry value (off for
    a switch), so a door that passes the default explicitly agrees."""
    option = install_options.BY_FLAG.get('--' + key.replace('_', '-'))
    if value is None and option is not None:
        value = False if option.kind == install_options.FLAG else option.value
        if option.kind == install_options.PATH and value is not None:
            value = ROOT / value
    return str(Path(value).resolve()) if isinstance(value, Path) else value


def normalised(options):
    return {key: effective(key, value) for key, value in options.items()}


class DefaultsParityTests(unittest.TestCase):
    """T4: one desired installation, the same effective options from each
    front door, except where the registry names an entry default."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.directory = Path(directory.name)
        self.upstream = self.directory / 'upstream.json'
        self.upstream.write_text('{}')
        shutil.copy(MANIFEST, self.directory / MANIFEST.name)

    def local(self, extra=()):
        """./install.sh local --config with the LocalInstallation fields of the
        desired state; the rest of it as CLI flags."""
        document = dict(LOCAL_BASE, provider='auto', projectManifest=MANIFEST.name, independentReview=True,
                        reviewRepair=True, publication=True, merge=True,
                        images=str(install.LOCAL / 'images.lock.json'))
        path = self.directory / 'local.json'
        path.write_text(json.dumps(document))
        return effective_options(['local', '--config', str(path), '--model-upstream', str(self.upstream),
                                  '--github-auth', 'gh-cli', *extra])

    def quickstart(self):
        """The local argv quickstart derives (collect, installation,
        cli_options), as main runs it."""
        args = install_quickstart.parser().parse_args([
            '--yes', '--cluster', 'ai-sdlc-eval', '--profile', 'delivery', '--repository', MANIFEST_REPOSITORY,
            '--project-manifest', str(MANIFEST), '--model-upstream', str(self.upstream)])
        answers = install_quickstart.collect(args, interactive=False)
        files = {key: Path(answers[key]) for key in install_quickstart.PATHS if answers.get(key)}
        checkout = install_quickstart.checkout_images(answers)
        # materialize resolves the checkout's signed lock over the network;
        # the committed lock stands in for it here.
        files.setdefault('images', install.LOCAL / 'images.lock.json')
        path = self.directory / 'install.json'
        path.write_text(json.dumps(install_quickstart.installation(answers, files, self.directory / MANIFEST.name)))
        options = effective_options(['local', '--config', str(path)]
                                    + install_quickstart.cli_options(answers, files, 'local'))
        if checkout:
            options['images'] = CHECKOUT_LOCK
        return options

    def openshift(self, **extra):
        spec = {'repository': MANIFEST_REPOSITORY, 'profile': 'verification', 'projectManifest': str(MANIFEST),
                'modelUpstream': str(self.upstream), 'githubAuth': 'gh-cli', 'independentReview': True,
                'reviewRepair': True, 'publication': True, 'merge': True, **extra}
        return effective_options(openshift_up.installer_args(openshift_config(spec), 'local'))

    def differences(self, doors):
        values = {name: normalised(options) for name, options in doors.items()}
        keys = set().union(*values.values()) - TARGET_OPTIONS
        found = {}
        for key in sorted(keys):
            seen = {name: options.get(key) for name, options in values.items()}
            if len({json.dumps(v, sort_keys=True, default=str) for v in seen.values()}) > 1:
                found[key] = seen
        return found, {name: options.get('images') for name, options in values.items()}

    def explained(self, key, seen):
        """Whether the registry's entry defaults explain one difference: each
        door has its entry default's value, or else the option's value."""
        option = install_options.BY_FLAG.get('--' + key.replace('_', '-'))
        if option is None:
            return False
        for door, observed in seen.items():
            entry = install_options.entry_default(option.flag, DOORS[door])
            expected = effective(key, None) if entry is None else entry.value
            if json.dumps(observed, sort_keys=True, default=str) != json.dumps(expected, sort_keys=True, default=str):
                return False
        return any(install_options.entry_default(option.flag, DOORS[door]) for door in seen)

    def test_the_same_desired_state_has_the_same_defaults_from_every_front_door(self):
        delivery, images = self.differences({'local': self.local(), 'quickstart': self.quickstart(),
                                             'openshift up': self.openshift()})
        if len({str(v) for v in images.values()}) > 1:
            delivery['images'] = images
        # The dependency stations: quickstart does not offer them (T2).
        stations = dict(tektonCI=True, repositoryManager={'mode': 'nexus', 'acceptTerms': True},
                        dependencyCacheAuto=True)
        dependencies, _ = self.differences({
            'local': self.local(['--tekton-ci', '--repository-manager', 'nexus', '--repository-manager-accept-terms',
                                 '--dependency-cache-auto']),
            'openshift up': self.openshift(**stations)})
        for name, found in (('delivery', delivery), ('dependency stations', dependencies)):
            with self.subTest(desired=name):
                unexplained = {key: seen for key, seen in found.items() if not self.explained(key, seen)}
                self.assertEqual(unexplained, {}, 'Front doors disagree on these defaults: give the option one '
                                 'value in tools/install_options.py, or name the difference in ENTRY_DEFAULTS '
                                 'with its reason')
        # The admission feedback, flow console, image lock and warm cache
        # entry defaults are each observed here.
        observed = set(delivery) | set(dependencies)
        self.assertEqual(observed, {'admission_feedback', 'flow_console', 'images', 'dependency_cache_warm_seconds'})

    def test_a_difference_the_registry_does_not_name_fails(self):
        self.assertFalse(self.explained('timeout', {'local': '10m', 'openshift up': '20m'}))
        self.assertFalse(self.explained('flow_console', {'local': True, 'quickstart': True}))
        self.assertTrue(self.explained('flow_console', {'local': False, 'quickstart': True}))

    def test_each_entry_default_is_what_its_front_door_derives(self):
        """Every ENTRY_DEFAULTS entry is live: the door derives exactly that
        value when its condition holds, and the option's value otherwise."""
        args = install_quickstart.parser().parse_args(['--yes', '--cluster', 'ai-sdlc-eval', '--profile', 'delivery',
                                                      '--repository', MANIFEST_REPOSITORY])
        answers = install_quickstart.collect(args, interactive=False)
        shadow = install_quickstart.collect(install_quickstart.parser().parse_args(
            ['--yes', '--cluster', 'ai-sdlc-eval', '--profile', 'shadow', '--repository', MANIFEST_REPOSITORY]),
            interactive=False)
        for default in install_options.entry_defaults(install_options.QUICKSTART):
            answer = install_options.BY_FLAG[default.flag].quickstart
            with self.subTest(flag=default.flag, door='quickstart'):
                if default.when is None:
                    self.assertEqual(default.flag, '--images')
                    self.assertTrue(callable(install_quickstart.checkout_images))
                    continue
                self.assertEqual(answers.get(answer), default.value)
                self.assertNotIn(answer, shadow)
        spec = {'repository': MANIFEST_REPOSITORY, 'profile': 'verification', 'projectManifest': str(MANIFEST),
                'modelUpstream': str(self.upstream), 'githubAuth': 'gh-cli', 'independentReview': True,
                'tektonCI': True, 'repositoryManager': {'mode': 'nexus', 'acceptTerms': True}}
        for default in install_options.entry_defaults(install_options.OPENSHIFT_UP):
            option = install_options.BY_FLAG[default.flag]
            with self.subTest(flag=default.flag, door='openshift up'):
                on = effective_options(openshift_up.installer_args(openshift_config(dict(spec, **{default.when: True})),
                                                                   'local'))
                off = effective_options(openshift_up.installer_args(openshift_config(spec), 'local'))
                self.assertEqual(on[install_options.dest(option)], default.value)
                self.assertEqual(effective(install_options.dest(option), off[install_options.dest(option)]),
                                 effective(install_options.dest(option), None))


class RotationVariantParityTests(unittest.TestCase):
    """T4 for a repository rotation (#1640): one desired installation, rotated
    to an evaluation repository through each front door
    (install_config.rotation_variant, openshift_up.rotation_variant), gives
    install.py the same effective options, except the entry defaults the
    registry names."""

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.directory = Path(directory.name)
        self.upstream = self.directory / 'upstream.json'
        self.upstream.write_text('{}')
        evaluation = str(ROOT / 'tools/evaluation')
        sys.path.insert(0, evaluation)
        self.addCleanup(sys.path.remove, evaluation)
        import eval_repos
        self.eval_repos = eval_repos

    def target(self, role):
        repository = 'os-santiago/' + self.eval_repos.PREFIX + role + '-20261222a'
        path = self.directory / (role + '.project.json')
        path.write_text(json.dumps(self.eval_repos.fill(self.eval_repos.load_template(role), repository)))
        return repository, path

    def local(self, repository, manifest, environment):
        """The rotated LocalInstallation; --tekton-ci, which the document
        does not express, as a CLI flag."""
        document = dict(LOCAL_BASE, environment=environment, projectManifest=str(MANIFEST), independentReview=True,
                        reviewRepair=True, publication=True, merge=True, delivery=True, externalReviewRepair=True,
                        externalReviewActors=['coderabbitai[bot]'], images=str(install.LOCAL / 'images.lock.json'))
        path = self.directory / 'local.json'
        path.write_text(json.dumps(install_config.rotation_variant(document, repository, manifest)))
        return effective_options(['local', '--config', str(path), '--model-upstream', str(self.upstream),
                                  '--github-auth', 'gh-cli', '--tekton-ci'])

    def openshift(self, repository, manifest, environment):
        spec = {'repository': MANIFEST_REPOSITORY, 'profile': 'verification', 'projectManifest': str(MANIFEST),
                'environment': environment, 'modelUpstream': str(self.upstream), 'githubAuth': 'gh-cli',
                'independentReview': True, 'reviewRepair': True, 'publication': True, 'merge': True,
                'tektonCI': True, 'delivery': True, 'externalReviewRepair': {'actors': ['coderabbitai[bot]']}}
        config = openshift_config(spec, production={'exposure': 'nodeport'})
        variant = openshift_up.rotation_variant(config, repository, manifest)
        self.assertEqual(variant['production'], config['production'])
        return effective_options(openshift_up.installer_args(variant, 'local'))

    def test_both_front_doors_derive_the_same_variant(self):
        for role in ('go', 'python'):
            for environment in ('ai-sdlc-production', 'ai-sdlc-eval'):
                with self.subTest(role=role, environment=environment):
                    repository, manifest = self.target(role)
                    doors = {'local': self.local(repository, manifest, environment),
                             'openshift up': self.openshift(repository, manifest, environment)}
                    found, _ = DefaultsParityTests.differences(self, doors)
                    unexplained = {key: seen for key, seen in found.items()
                                   if not DefaultsParityTests.explained(self, key, seen)}
                    self.assertEqual(unexplained, {}, 'The front doors rotate the same installation differently')
                    for options in doors.values():
                        self.assertEqual(options['repository'], repository)
                        self.assertEqual(Path(options['project_manifest']), manifest.resolve())
                        self.assertEqual(options['environment'], environment)
                        for key in ('delivery', 'external_review_repair', 'external_review_actor'):
                            self.assertIn(options[key], (None, False), key)


# --- T5: the OpenShift DNS egress rule from one source ----------------------

def dns_rules(documents):
    """The OpenShift DNS egress rules of the NetworkPolicies in documents."""
    rules = []
    for document in documents:
        if document and document.get('kind') == 'NetworkPolicy':
            rules += [rule for rule in document['spec'].get('egress', []) if 'openshift-dns' in json.dumps(rule)]
    return rules


def text_documents(text):
    return [d for d in yaml.safe_load_all(text) if d]


def helm_rules():
    return dns_rules(render_plan(openshift_up.installer_args(RENDER_SCENARIOS['maintenance'](), 'plan')))


def tekton_ci_rules():
    files = {name: (tekton_ci_install.CI_DIR / name).read_text() for name in tekton_ci_install.CI_FILES}
    return dns_rules(text_documents(tekton_ci_install.openshift_ci_files(files)['network-policy.yaml']))


def vulnerability_intake_rules():
    texts = dict(vulnerability_intake_install.static_manifests('openshift'))
    return dns_rules(text_documents(texts['network-policy.yaml']))


def delivery_registry_rules():
    selection = delivery_registry.select('internal', platform='openshift', namespace='ai-sdlc-production')
    return [rule for rule in delivery_registry.network_policy(selection, openshift=True) if 'openshift-dns' in json.dumps(rule)]


def ortelius_rules():
    return dns_rules(text_documents((ROOT / 'deploy/inventory-remediation/ortelius/platform/openshift/dns.yaml').read_text()))


def remediation_trigger_rules():
    kustomization = yaml.safe_load((ROOT / 'deploy/inventory-remediation/trigger/openshift/kustomization.yaml').read_text())
    operations = [op for patch_ in kustomization['patches'] for op in yaml.safe_load(patch_['patch'])]
    return [op['value'] for op in operations if op['op'] == 'replace' and 'openshift-dns' in json.dumps(op['value'])]


def production_role_rules():
    """The route-exposure branch of the production role's module policy
    template (the Jinja conditional lines are not YAML; the branch is)."""
    text = (ROOT / 'deploy/ansible/local-evaluation/roles/production/templates/module.yaml.j2').read_text()
    branches = [m.group(1) for m in re.finditer(r"\{% if ai_sdlc_production_exposure == 'route' %\}\n(.*?)\{% else %\}",
                                                text, re.S) if 'openshift-dns' in m.group(1)]
    rules = [rule for branch in branches for rule in yaml.safe_load(textwrap.dedent(branch))]
    return [rule for rule in rules if 'openshift-dns' in json.dumps(rule)]


# file -> (producer of the rule as data, how it produces it). Each must
# render the same rule; step 11 collapses them into the platform profile.
DNS_PRODUCERS = {
    'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/templates/_helpers.tpl':
        (helm_rules, 'Helm helper openshiftDNSEgress, rendered through the installer plan'),
    'tools/openshift_manifests.py':
        (tekton_ci_rules, 'regex rewrite of the committed kind rule (Tekton CI catalog, openshift_ci_files)'),
    'tools/vulnerability_intake_install.py':
        (vulnerability_intake_rules, 'the same regex rewrite, for the vulnerability intake (static_manifests)'),
    'tools/delivery_registry.py':
        (delivery_registry_rules, 'Python dict for the delivery push Task egress (network_policy)'),
    'deploy/inventory-remediation/ortelius/platform/openshift/dns.yaml':
        (ortelius_rules, 'demo stack Kustomize platform file (Ortelius)'),
    'deploy/inventory-remediation/trigger/openshift/kustomization.yaml':
        (remediation_trigger_rules, 'demo stack Kustomize JSON patch (remediation trigger)'),
    'deploy/ansible/local-evaluation/roles/production/templates/module.yaml.j2':
        (production_role_rules, 'Ansible production role Jinja template'),
}
# Files that name the OpenShift DNS peer without producing a rule.
DNS_REFERENCES = {
    'tools/openshift_admission.py': 'the restricted-v2 emulation that checks rendered rules (OPENSHIFT_DNS_*)',
    'tools/tekton_ci_install.py': 'docstring and plan summary; the rule comes from openshift_manifests',
    'deploy/inventory-remediation/ortelius/platform/openshift/kustomization.yaml': 'comment naming dns.yaml',
}
DNS_SIGNATURE = re.compile(r'openshift-dns|daemonset-dns')
# Tests and prose may name the peer freely.
DNS_SCAN_EXCLUDED = re.compile(r'(^|/)(test_[^/]*\.py|tests/.*|docs/.*|[^/]*\.md)$')


def repository_files():
    try:
        listed = subprocess.run(['git', '-C', str(ROOT), 'ls-files', '-z'], capture_output=True, check=True,
                                timeout=60).stdout.decode().split('\0')
    except (OSError, subprocess.SubprocessError):
        listed = [str(p.relative_to(ROOT)) for p in ROOT.rglob('*')
                  if p.is_file() and not {'.git', 'node_modules'} & set(p.relative_to(ROOT).parts)]
    return [name for name in listed if name and not DNS_SCAN_EXCLUDED.search(name)]


class RepositoryAllowlistParityTests(unittest.TestCase):
    """#1757 S2: `repository allowlist` is one shared base behind both front
    doors: the same arguments, and the same delivery grant digest for the
    same desired delivery options."""

    def test_both_front_doors_take_the_same_allowlist_arguments(self):
        import argparse
        import install_repository_allowlist
        parsers = []
        for prog in ('install.sh repository allowlist', 'install.sh openshift repository allowlist'):
            parser = argparse.ArgumentParser(prog=prog)
            parser.add_argument('--config', type=Path, required=True)
            install_repository_allowlist.add_arguments(parser)
            parsers.append(parser)
        argv = ['--config', 'c.json', '--add', 'os-santiago/rest-fights', '--project-manifest', 'm.json',
                '--grant-delivery', '--reason', 'r', '--plan']
        self.assertEqual(*[vars(parser.parse_args(argv)) for parser in parsers])
        source = (ROOT / 'tools/openshift_up.py').read_text()
        self.assertIn('allowlist.add_arguments(parser)', source)
        self.assertIn('allowlist.run_from_args(adapter(bound), args)', source)

    def test_the_delivery_grant_digest_is_the_same_from_both_front_doors(self):
        import install_repository_allowlist
        # The local front door's options, as install_repository_rotate.local_adapter derives them.
        document = dict(LOCAL_BASE, projectManifest=str(MANIFEST), independentReview=True, publication=True, merge=True,
                        delivery=True)
        local_config_options(document)  # a valid LocalInstallation
        flags = {option.local: option.flag for option in install_options.OPTIONS if option.local}
        local = {flags[key]: value for key, value in document.items() if key in flags}
        spec = {'repository': MANIFEST_REPOSITORY, 'profile': 'verification', 'projectManifest': str(MANIFEST),
                'githubAuth': 'gh-cli', 'independentReview': True, 'publication': True, 'merge': True, 'tektonCI': True,
                'delivery': True}
        remote = openshift_up.install_section_options(openshift_config(spec))
        self.assertEqual(install_repository_allowlist.delivery_options_digest(local),
                         install_repository_allowlist.delivery_options_digest(remote))


class DnsRuleSingleSourceTests(unittest.TestCase):
    """T5: a characterisation of the four (today seven) places that produce
    the OpenShift DNS egress rule. They must agree, and a new copy fails."""

    def test_every_producer_renders_the_same_rule(self):
        rules = {}
        for path, (producer, _) in DNS_PRODUCERS.items():
            if producer is helm_rules and not HELM:
                # The other producers are still compared; required in CI.
                self.assertFalse(REQUIRE_RENDER, 'helm is required to render the chart\'s DNS rule')
                continue
            produced = producer()
            with self.subTest(producer=path):
                self.assertTrue(produced, path + ' no longer produces the OpenShift DNS rule: update DNS_PRODUCERS')
            for rule in produced:
                rules.setdefault(json.dumps(rule, sort_keys=True), []).append(path)
        self.assertEqual(len(rules), 1, 'The OpenShift DNS egress rule differs between producers:\n'
                         + '\n'.join('%s <- %s' % (rule, sorted(set(paths))) for rule, paths in rules.items()))
        rule = json.loads(next(iter(rules)))
        # The admission emulation checks the same peer and port.
        self.assertEqual(rule['to'][0]['namespaceSelector']['matchLabels']['kubernetes.io/metadata.name'],
                         openshift_admission.OPENSHIFT_DNS_NAMESPACE)
        self.assertEqual({p['port'] for p in rule['ports']}, {openshift_admission.OPENSHIFT_DNS_PORT})
        self.assertEqual((openshift_manifests.OPENSHIFT_DNS_NAMESPACE, openshift_manifests.OPENSHIFT_DNS_PORT),
                         (openshift_admission.OPENSHIFT_DNS_NAMESPACE, openshift_admission.OPENSHIFT_DNS_PORT))

    def test_no_unregistered_file_produces_the_rule(self):
        found = set()
        for name in repository_files():
            try:
                text = (ROOT / name).read_text()
            except (OSError, UnicodeDecodeError):
                continue
            if DNS_SIGNATURE.search(text):
                found.add(name)
        registered = set(DNS_PRODUCERS) | set(DNS_REFERENCES)
        self.assertEqual(sorted(found - registered), [], 'New files name the OpenShift DNS peer: take the rule from '
                         'an existing producer (step 11: the platform profile) or, if it only refers to it, add a '
                         'DNS_REFERENCES entry with its reason')
        self.assertEqual(sorted(registered - found), [],
                         'Registered files no longer name the OpenShift DNS peer: delete their entries')
