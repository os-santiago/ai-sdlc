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
- bounds: the inclusive integer range openshift up checks before anything
  runs (the installer's plan then checks the real rules);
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

A new installer option is added here first; the tests then name every
surface that must express it, or the reasoned allowlist entry it needs.
"""
from collections import namedtuple

FLAG, INT, STR, PATH, CHOICE, LIST = 'flag', 'int', 'str', 'path', 'choice', 'list'
KINDS = (FLAG, INT, STR, PATH, CHOICE, LIST)
DELIVERY_BUNDLE = 'profile: delivery'

Option = namedtuple('Option', 'flag kind default local openshift generic local_only bounds quickstart')


def _option(flag, kind, default=None, local=None, openshift=None, generic=False, local_only=False, bounds=None,
            quickstart=None):
    return Option(flag, kind, default, local, openshift, generic, local_only, bounds, quickstart)


# In install.py's argparse order (console_route_options last).
OPTIONS = (
    _option('--configure-host', FLAG, default=False),
    _option('--config', PATH),
    _option('--platform', CHOICE, local='platform', openshift='fixed: openshift'),
    _option('--cluster', STR, local='cluster', openshift='cluster', quickstart='cluster'),
    _option('--kubeconfig', PATH, openshift='kubeconfig'),
    _option('--context', STR, openshift='context'),
    _option('--provider', CHOICE, local='provider', quickstart='provider'),
    _option('--images', PATH, local='images', openshift='install.images', quickstart='images'),
    _option('--build-bundle', PATH, local='buildBundle'),
    _option('--configure-prepared', FLAG, default=False),
    _option('--provenance-trust', PATH),
    _option('--build-images', PATH),
    _option('--release-target', PATH),
    _option('--browser-profile', PATH),
    _option('--release-images', PATH),
    _option('--timeout', STR, default='10m', openshift='install.timeout', local_only=True, quickstart='timeout'),
    _option('--repository', STR, local='repository', openshift='install.repository', quickstart='repository'),
    _option('--environment', STR, local='environment', openshift='install.environment',
            quickstart='fixed: ai-sdlc-production'),
    _option('--profile', CHOICE, local='profile', openshift='install.profile', quickstart='profile'),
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
    _option('--delivery-approval-timeout-hours', INT, openshift='install.deliveryApprovalTimeoutHours', generic=True,
            bounds=(1, 168)),
    _option('--delivery-registry', CHOICE, openshift='install.deliveryRegistry.mode'),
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
    _option('--dependency-overlay-size', STR, openshift='install.dependencyOverlaySize', generic=True),
    _option('--dependency-overlay-wait', INT, openshift='install.dependencyOverlayWait', generic=True,
            bounds=(60, 1800)),
    _option('--dependency-cache-auto', FLAG, openshift='install.dependencyCacheAuto', generic=True),
    _option('--dependency-cache-auto-size', STR, openshift='install.dependencyCacheAutoSize', generic=True),
    _option('--dependency-cache-auto-wait', INT, openshift='install.dependencyCacheAutoWait', generic=True,
            bounds=(60, 3600)),
    _option('--dependency-cache-warm-seconds', INT, openshift='install.dependencyCacheWarm.seconds'),
    _option('--dependency-cache-warm-ci-seconds', INT, openshift='install.dependencyCacheWarm.ciSeconds'),
    _option('--dependency-cache-warm-required', FLAG, openshift='install.dependencyCacheWarm.required'),
    _option('--repository-manager-egress-cidr', LIST, openshift='install.repositoryManager.egressCIDRs'),
    _option('--tekton-ci', FLAG, openshift='install.tektonCI', generic=True),
    _option('--tekton-ci-node-selector', LIST, openshift='install.tektonCINodeSelector'),
    _option('--tekton-ci-pipelines-operator-user', STR, openshift='install.tektonCIPipelinesOperatorUser',
            generic=True),
    _option('--admin-group', LIST, openshift='admins.group'),
    _option('--admin-user', LIST, openshift='installerIdentity.mode'),
    _option('--configure-openshift-pipelines', FLAG, openshift='install.configureOpenShiftPipelines', local_only=True),
    _option('--vulnerability-intake', FLAG, openshift='install.vulnerabilityIntake'),
    _option('--vulnerability-intake-login', STR, openshift='install.vulnerabilityIntake.login'),
    _option('--vulnerability-intake-policy', STR, openshift='install.vulnerabilityIntake.policy'),
    _option('--tekton-ci-repository', LIST, openshift='install.tektonCIRepositories', generic=True),
    _option('--tekton-ci-candidate-pods', INT, openshift='install.tektonCICandidatePods', generic=True,
            bounds=(1, 32)),
    _option('--tekton-ci-fetch-pods', INT, openshift='install.tektonCIFetchPods', generic=True, bounds=(1, 32)),
    _option('--shared-storage', FLAG),
    _option('--workers', INT, quickstart='workers'),
    _option('--node-pids-limit', INT),
    _option('--node-memory', STR),
    _option('--node-cpus', STR),
    _option('--console-images', PATH, openshift='install.consoleImages', generic=True),
    _option('--resource-check', CHOICE),
    _option('--resource-margin', INT),
    _option('--generation-seconds', INT, local='generationSeconds', openshift='install.generationSeconds',
            generic=True, bounds=(1, 100000)),
    _option('--generation-steps', INT, local='generationSteps', openshift='install.generationSteps', generic=True,
            bounds=(1, 100000)),
    _option('--generation-answer-tokens', INT, local='generationAnswerTokens',
            openshift='install.generationAnswerTokens', generic=True, bounds=(1, 100000)),
    _option('--generation-tool-calls', INT, openshift='install.generationToolCalls', generic=True, bounds=(1, 8)),
    _option('--generation-tool-seconds', INT, openshift='install.generationToolSeconds', generic=True,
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
    if len(BY_FLAG) != len(OPTIONS):
        raise AssertionError('Duplicate flag in the option registry')


_check()
