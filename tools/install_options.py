"""The installer option registry (epic #1597, step 2).

One entry per `./install.sh` (tools/install.py) option: its flag, kind and
argparse default, and where each configuration surface expresses it:

- local: the LocalInstallation field (spec/local-install.schema.json,
  tools/install_config.py), or None;
- openshift: the openshift-beta path (spec/openshift-beta.schema.json) that
  `openshift up` translates into the flag (tools/openshift_up.py
  installer_args), "up --..." for an up argument, "fixed: ..." for a value up
  always passes, or None;
- generic: openshift up derives the flag mechanically from that install
  field by kind (a boolean switch, an integer, a string, a path relative to
  the configuration file, or a repeated list), with no hand-written
  translation;
- local_only: openshift up passes it to `local` only, never to the offline
  `plan` (credentials and cluster changes belong to local);
- bounds: the inclusive integer range openshift up and the schemas accept,
  the installer's own (checked against its constants);
- value: the one effective default, what the installer applies when the
  option is absent (the argparse default when it has one; otherwise the
  installer module applies it and a test compares the two). None: off or
  absent unless given.
- quickstart: the quickstart answer that sets it, "profile: delivery" for the
  delivery bundle (install_quickstart.PROFILES), "fixed: ..." for a value
  quickstart always writes, or None.

The registry is data only. Derived from it: install_config's field mapping,
openshift_up's PATH_FIELDS, BOOLEAN_FLAGS, INTEGER_FLAGS, STRING_FLAGS,
LIST_FLAGS, INTEGER_BOUNDS, INSTALL_FIELDS and LOCAL_ONLY. Checked against
it by tests: install.py's argparse options (flag, kind, default), both
schemas' properties, and what every surface reaches (T2 in
tools/test_install_modes_contract.py). argparse and the schemas are not
generated from it yet (docs/architecture/installation-modes.md, section 6.2).

Defaults (epic #1597, step 5): an option has one effective default, its
value. An entry point or platform that defaults differently does so only
through a named, justified ENTRY_DEFAULTS or PLATFORM_DEFAULTS entry, which
its code derives from (openshift_up.BOOLEAN_DEFAULTS and warm_options,
install_quickstart's delivery answers) and T4 checks against what each front
door actually derives.

A new installer option is added here first; the tests then name every
surface that must express it, or the reasoned allowlist entry it needs.
"""
from collections import namedtuple

FLAG, INT, STR, PATH, CHOICE, LIST = 'flag', 'int', 'str', 'path', 'choice', 'list'
KINDS = (FLAG, INT, STR, PATH, CHOICE, LIST)
DELIVERY_BUNDLE = 'profile: delivery'

# The image lock install.py uses without --images, relative to the checkout.
COMMITTED_LOCK = 'runtime/k8s/deploy/local/images.lock.json'
# The OpenShift Pipelines operator's service account user, which the CI
# admission policies exempt (tekton_ci_install.OPENSHIFT_PIPELINES_OPERATOR_USER).
PIPELINES_OPERATOR_USER = 'system:serviceaccount:openshift-operators:openshift-pipelines-operator'
# --delivery-approval-timeout-hours, inclusive (install.MIN_APPROVAL_TIMEOUT_HOURS and
# MAX_APPROVAL_TIMEOUT_HOURS).
DELIVERY_APPROVAL_TIMEOUT_HOURS = (1, 168)

Option = namedtuple('Option', 'flag kind default local openshift generic local_only bounds quickstart value')


def _option(flag, kind, default=None, local=None, openshift=None, generic=False, local_only=False, bounds=None,
            quickstart=None, value=None):
    return Option(flag, kind, default, local, openshift, generic, local_only, bounds, quickstart,
                  default if value is None else value)


# In install.py's argparse order (console_route_options last).
OPTIONS = (
    _option('--configure-host', FLAG, default=False),
    _option('--config', PATH),
    _option('--platform', CHOICE, value='kind', local='platform', openshift='fixed: openshift'),
    _option('--cluster', STR, value='ai-sdlc', local='cluster', openshift='cluster', quickstart='cluster'),
    _option('--kubeconfig', PATH, openshift='kubeconfig'),
    _option('--context', STR, openshift='context'),
    _option('--provider', CHOICE, value='auto', local='provider', quickstart='provider'),
    _option('--images', PATH, value=COMMITTED_LOCK, local='images', openshift='install.images', quickstart='images'),
    _option('--build-bundle', PATH, local='buildBundle'),
    _option('--configure-prepared', FLAG, default=False),
    _option('--provenance-trust', PATH),
    _option('--build-images', PATH),
    _option('--release-target', PATH),
    _option('--browser-profile', PATH),
    _option('--release-images', PATH),
    _option('--timeout', STR, default='10m', openshift='install.timeout', local_only=True, quickstart='timeout'),
    _option('--repository', STR, value='os-santiago/ai-sdlc', local='repository', openshift='install.repository',
            quickstart='repository'),
    _option('--environment', STR, value='ai-sdlc-production', local='environment', openshift='install.environment',
            quickstart='fixed: ai-sdlc-production'),
    _option('--profile', CHOICE, value='maintenance', local='profile', openshift='install.profile',
            quickstart='profile'),
    _option('--merge', FLAG, local='merge', openshift='install.merge', generic=True, quickstart=DELIVERY_BUNDLE),
    _option('--publication', FLAG, local='publication', openshift='install.publication', generic=True,
            quickstart=DELIVERY_BUNDLE),
    _option('--independent-review', FLAG, local='independentReview', openshift='install.independentReview',
            generic=True, quickstart=DELIVERY_BUNDLE),
    _option('--review-verdict-reask', FLAG, local='reviewVerdictReask', openshift='install.reviewVerdictReask',
            generic=True),
    _option('--review-repair', FLAG, local='reviewRepair', openshift='install.reviewRepair', generic=True,
            quickstart=DELIVERY_BUNDLE),
    _option('--external-review-repair', FLAG, local='externalReviewRepair', openshift='install.externalReviewRepair'),
    _option('--ci-failure-repair', FLAG, local='ciFailureRepair', openshift='install.ciFailureRepair', generic=True),
    _option('--external-review-actor', LIST, local='externalReviewActors',
            openshift='install.externalReviewRepair.actors'),
    _option('--external-review-resolve-not-applicable', FLAG, local='externalReviewResolveNotApplicable',
            openshift='install.externalReviewRepair.resolveNotApplicable'),
    _option('--verification-repair', FLAG, openshift='install.verificationRepair', generic=True),
    _option('--admission-feedback', FLAG, openshift='install.admissionFeedback', generic=True,
            quickstart='admissionFeedback'),
    _option('--github-auth', CHOICE, default='none', openshift='install.githubAuth', quickstart='githubAuth'),
    _option('--refresh-github-credential', FLAG, default=False),
    _option('--codex-auth-file', PATH, openshift='install.codexAuthFile', generic=True, local_only=True),
    _option('--refresh-model-credential', FLAG, default=False, openshift='up --refresh-model-credential'),
    _option('--model-upstream', PATH, openshift='install.modelUpstream', generic=True, quickstart='modelUpstream'),
    _option('--skip-model-probe', FLAG, openshift='install.skipModelProbe', generic=True, quickstart='skipModelProbe'),
    _option('--bridge-config', PATH, quickstart='bridgeConfig'),
    _option('--model-upstream-ca-file', PATH, openshift='install.modelUpstreamCaFile', generic=True),
    _option('--model-credential-file', PATH, openshift='install.modelCredentialFile', generic=True, local_only=True,
            quickstart='modelCredentialFile'),
    _option('--runtime-class', STR, local='runtimeClass', openshift='install.runtimeClass'),
    _option('--project-manifest', PATH, local='projectManifest', openshift='install.projectManifest', generic=True,
            quickstart='projectManifest'),
    _option('--delivery', FLAG, local='delivery', openshift='install.delivery', generic=True),
    _option('--delivery-approval', FLAG, openshift='install.deliveryApproval', generic=True),
    _option('--delivery-approval-timeout-hours', INT, value=24, openshift='install.deliveryApprovalTimeoutHours',
            generic=True, bounds=DELIVERY_APPROVAL_TIMEOUT_HOURS),
    _option('--delivery-registry', CHOICE, value='zot', openshift='install.deliveryRegistry.mode'),
    _option('--delivery-registry-host', STR, openshift='install.deliveryRegistry.host'),
    _option('--delivery-registry-push-secret', STR, openshift='install.deliveryRegistry.pushSecret'),
    _option('--delivery-registry-insecure', FLAG, openshift='install.deliveryRegistry.insecure'),
    _option('--delivery-registry-egress-cidr', LIST, openshift='install.deliveryRegistry.egressCIDRs'),
    _option('--delivery-images', PATH, openshift='install.deliveryImages', generic=True),
    _option('--flow-console', FLAG, openshift='install.flowConsole', generic=True, quickstart='flowConsole'),
    _option('--production-url', STR, openshift='install.productionUrl'),
    _option('--dependency-proxy', STR, openshift='install.dependencyProxy'),
    _option('--repository-manager', STR, openshift='install.repositoryManager.mode'),
    _option('--repository-manager-url', STR, openshift='install.repositoryManager.url'),
    _option('--repository-manager-credential-file', PATH, openshift='install.repositoryManager.credentialFile',
            local_only=True),
    _option('--repository-manager-accept-terms', FLAG, openshift='install.repositoryManager.acceptTerms'),
    _option('--verification-dependency-maintenance', FLAG, openshift='install.verificationDependencyMaintenance',
            generic=True),
    _option('--dependency-overlay', FLAG, openshift='install.dependencyOverlay', generic=True),
    _option('--dependency-overlay-size', STR, value='2Gi', openshift='install.dependencyOverlaySize', generic=True),
    _option('--dependency-overlay-wait', INT, value=1200, openshift='install.dependencyOverlayWait', generic=True,
            bounds=(60, 1800)),
    _option('--dependency-cache-auto', FLAG, openshift='install.dependencyCacheAuto', generic=True),
    _option('--dependency-cache-auto-size', STR, value='8Gi', openshift='install.dependencyCacheAutoSize',
            generic=True),
    _option('--dependency-cache-auto-wait', INT, value=1200, openshift='install.dependencyCacheAutoWait', generic=True,
            bounds=(60, 3600)),
    _option('--dependency-cache-warm-seconds', INT, openshift='install.dependencyCacheWarm.seconds'),
    _option('--dependency-cache-warm-ci-seconds', INT, value=3600, openshift='install.dependencyCacheWarm.ciSeconds'),
    _option('--dependency-cache-warm-required', FLAG, openshift='install.dependencyCacheWarm.required'),
    _option('--repository-manager-egress-cidr', LIST, openshift='install.repositoryManager.egressCIDRs'),
    _option('--tekton-ci', FLAG, openshift='install.tektonCI', generic=True),
    _option('--tekton-ci-node-selector', LIST, openshift='install.tektonCINodeSelector'),
    _option('--tekton-ci-pipelines-operator-user', STR, value=PIPELINES_OPERATOR_USER,
            openshift='install.tektonCIPipelinesOperatorUser', generic=True),
    _option('--admin-group', LIST, openshift='admins.group'),
    _option('--admin-user', LIST, openshift='installerIdentity.mode'),
    _option('--configure-openshift-pipelines', FLAG, openshift='install.configureOpenShiftPipelines', local_only=True),
    _option('--vulnerability-intake', FLAG, openshift='install.vulnerabilityIntake'),
    _option('--vulnerability-intake-login', STR, openshift='install.vulnerabilityIntake.login'),
    _option('--vulnerability-intake-policy', STR, openshift='install.vulnerabilityIntake.policy'),
    _option('--tekton-ci-repository', LIST, openshift='install.tektonCIRepositories', generic=True),
    _option('--tekton-ci-candidate-pods', INT, value=1, openshift='install.tektonCICandidatePods', generic=True,
            bounds=(1, 32)),
    _option('--tekton-ci-fetch-pods', INT, value=1, openshift='install.tektonCIFetchPods', generic=True,
            bounds=(1, 32)),
    _option('--shared-storage', FLAG),
    _option('--workers', INT, quickstart='workers'),
    _option('--node-pids-limit', INT),
    _option('--node-memory', STR),
    _option('--node-cpus', STR),
    _option('--console-images', PATH, openshift='install.consoleImages', generic=True),
    _option('--resource-check', CHOICE, value='warn'),
    _option('--resource-margin', INT, value=5),
    _option('--generation-seconds', INT, value=600, local='generationSeconds', openshift='install.generationSeconds',
            generic=True, bounds=(600, 1800)),
    _option('--generation-steps', INT, value=24, local='generationSteps', openshift='install.generationSteps',
            generic=True, bounds=(24, 64)),
    _option('--generation-answer-tokens', INT, value=4096, local='generationAnswerTokens',
            openshift='install.generationAnswerTokens', generic=True, bounds=(4096, 8192)),
    _option('--generation-tool-calls', INT, openshift='install.generationToolCalls', generic=True, bounds=(1, 8)),
    _option('--generation-tool-seconds', INT, value=300, openshift='install.generationToolSeconds', generic=True,
            bounds=(120, 900)),
    _option('--storage-class', STR, openshift='storage.storageClass'),
    _option('--shared-storage-class', STR, openshift='storage.sharedStorageClass'),
    _option('--console-route', FLAG, openshift='console.route'),
    _option('--console-route-group', STR, openshift='console.route.group'),
    _option('--console-route-proxy-image', STR, openshift='console.route.proxyImage'),
    _option('--console-route-cookie-secret', STR, openshift='console.route.cookieSecret'),
    _option('--console-route-host', STR, openshift='console.route.host'),
    _option('--console-route-oauth-cidr', LIST, openshift='console.route.oauthCIDRs'),
    _option('--console-route-api-cidr', LIST, openshift='console.route.apiServerCIDRs'),
    _option('--console-route-cookie-expire-hours', INT, openshift='console.route.cookieExpireHours'),
)

BY_FLAG = {option.flag: option for option in OPTIONS}

# The front doors of an installation: ./install.sh local (with or without
# --config), ./install.sh quickstart and ./install.sh openshift up.
LOCAL, QUICKSTART, OPENSHIFT_UP = 'local', 'quickstart', 'openshift up'
ENTRY_POINTS = (LOCAL, QUICKSTART, OPENSHIFT_UP)
# What the quickstart computes itself instead of a fixed value.
CHECKOUT_LOCK = '<the signed image lock of the installer checkout commit>'

# A front door that defaults an option differently from its value, and why.
# when: the install field (openshift-beta install section, or the quickstart
# profile's LocalInstallation fields) that must be on for the default to
# apply, DELIVERY_BUNDLE for the quickstart delivery profile, or None when the
# entry point computes it in its own code (the reason names where).
EntryDefault = namedtuple('EntryDefault', 'flag entry_points value when reason')

# Each one would change what an existing installation gets on its next run
# if it were unified (a feature toggle, a credential scope or an install-time
# wait), so it stays a named entry-point default (step 5).
ENTRY_DEFAULTS = (
    EntryDefault('--github-auth', (QUICKSTART,), 'gh-cli', DELIVERY_BUNDLE,
                 'the delivery try-it publishes and merges with the operator\'s gh login; local and openshift up '
                 'keep none so a re-run never starts reading a host credential it did not use before'),
    EntryDefault('--flow-console', (QUICKSTART,), True, DELIVERY_BUNDLE,
                 'the delivery try-it ends by opening the console (docs/quickstart.md#console); local and openshift '
                 'up keep it off: on a re-run it would add a Deployment, a database role and console image pins'),
    EntryDefault('--admission-feedback', (QUICKSTART, OPENSHIFT_UP), True, 'publication',
                 'a newcomer\'s blocked issue gets a comment naming the fix (docs/operations/admission-feedback.md'
                 '#openshift-beta-and-quickstart-defaults); raw local keeps it off: on a re-run it would start '
                 'commenting and require issue write on the existing publication credential'),
    EntryDefault('--images', (QUICKSTART,), CHECKOUT_LOCK, None,
                 'quickstart installs the signed lock of the checkout\'s own commit (install_quickstart.'
                 'checkout_images, #1123); local and openshift up use the committed lock or the given one'),
    EntryDefault('--dependency-cache-warm-seconds', (OPENSHIFT_UP,), 1800, 'dependencyCacheAuto',
                 'openshift up warms the dependency cache with dependencyCacheAuto (#1184; install.'
                 'dependencyCacheWarm.enabled false opts out); local keeps the install-time wait opt-in, so a re-run '
                 'neither requests a fill nor waits up to 30 minutes it did not before'),
)

# A platform whose effective default differs for a platform reason. The
# installer applies it on that platform from every front door.
PlatformDefault = namedtuple('PlatformDefault', 'flag platform value when reason')

PLATFORM_DEFAULTS = (
    PlatformDefault('--generation-tool-seconds', 'openshift', 600, 'a kata RuntimeClass',
                    'a Maven build_test with database sidecars in a Kata VM over CephFS caches takes 4-5 minutes '
                    '(#1194); lowered to the room the generation budget leaves, never below the value '
                    '(candidate_install.SANDBOX_TOOL_SECONDS)'),
)


def dest(option):
    """The argparse destination of an option (--dependency-overlay-size ->
    dependency_overlay_size)."""
    return option.flag[2:].replace('-', '_')


def local_fields():
    """LocalInstallation field -> argparse destination."""
    return {option.local: dest(option) for option in OPTIONS if option.local}


def local_kinds():
    """LocalInstallation field -> option kind."""
    return {option.local: option.kind for option in OPTIONS if option.local}


def _install_field(option):
    path = option.openshift or ''
    return path[len('install.'):] if path.startswith('install.') else None


def install_fields():
    """The top-level fields of the openshift-beta install section."""
    return {field.split('.')[0] for field in map(_install_field, OPTIONS) if field}


def generic(kind):
    """(install field, flag) pairs openshift up derives mechanically, of one kind."""
    return tuple((_install_field(option), option.flag) for option in OPTIONS
                 if option.generic and option.kind == kind)


def integer_bounds():
    """install field -> (lowest, highest) of the generic integer fields."""
    return {_install_field(option): option.bounds for option in OPTIONS if option.generic and option.kind == INT}


def value(flag):
    """The one effective default of an option (None: off or absent)."""
    return BY_FLAG[flag].value


def entry_defaults(entry_point):
    """The ENTRY_DEFAULTS of one front door."""
    return tuple(default for default in ENTRY_DEFAULTS if entry_point in default.entry_points)


def entry_default(flag, entry_point):
    """The EntryDefault of an option at a front door, or None."""
    return next((default for default in entry_defaults(entry_point) if default.flag == flag), None)


def local_only():
    """The install fields openshift up passes to local only, never to plan."""
    return tuple(_install_field(option) for option in OPTIONS if option.local_only)


def _check():
    for option in OPTIONS:
        if option.kind not in KINDS or not option.flag.startswith('--'):
            raise AssertionError('Invalid option registry entry: ' + option.flag)
        field = _install_field(option)
        if option.generic and (field is None or '.' in field):
            raise AssertionError(option.flag + ': a generic option maps one top-level install field')
        if (option.bounds is not None) != (option.generic and option.kind == INT):
            raise AssertionError(option.flag + ': bounds belong to the generic integer fields')
        if option.bounds is not None and option.value is not None \
                and not option.bounds[0] <= option.value <= option.bounds[1]:
            raise AssertionError(option.flag + ': its value is outside its bounds')
    if len(BY_FLAG) != len(OPTIONS):
        raise AssertionError('Duplicate flag in the option registry')
    seen = set()
    for default in ENTRY_DEFAULTS:
        if default.flag not in BY_FLAG or not default.entry_points \
                or not set(default.entry_points) < set(ENTRY_POINTS) or not default.reason:
            raise AssertionError(default.flag + ': an entry default names a registry option, some (not all) '
                                 'entry points and its reason')
        if default.value == BY_FLAG[default.flag].value:
            raise AssertionError(default.flag + ': an entry default that equals the value is not a difference')
        for entry_point in default.entry_points:
            if (default.flag, entry_point) in seen:
                raise AssertionError(default.flag + ': two entry defaults for ' + entry_point)
            seen.add((default.flag, entry_point))
    for default in PLATFORM_DEFAULTS:
        if default.flag not in BY_FLAG or default.value == BY_FLAG[default.flag].value or not default.reason:
            raise AssertionError(default.flag + ': a platform default names a registry option, a different value '
                                 'and its reason')


_check()
