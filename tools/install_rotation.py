"""The rotation variant of an installation's desired state (issue #1640, epic #1639).

A repository rotation re-points one installation at another repository (an
evaluation repository, then back home) without removing it. Its desired state
is the installation's own, with every option the registry scopes REPOSITORY
(tools/install_options.py) rebound to the target or dropped, and every
INSTALLATION option kept: the cluster, platform, profile, environment,
stations, credentials and budgets stay what they are.

This module is the shared base: rotation_variant works on registry flags. Each
front door is a thin overlay that reads its document into flags and writes the
variant back into the same document:

- install_config.rotation_variant for the LocalInstallation document (local);
- openshift_up.rotation_variant for the openshift-beta configuration
  (openshift up), which never touches anything outside install, production.*
  included.

The derivation is offline: it reads the target's project manifest (a file of
installation configuration, checked by project_install.load for the target)
and nothing else. It applies nothing; the audited rebind is `repository
rotate` (#1643).
"""
from collections import namedtuple
import hashlib
import json
from pathlib import Path

import candidate_install
import dependency_cache_auto_install
import dependency_overlay_install
import install_options
import project_install

REBIND, REFUSE, DROP, KEEP = 'rebind', 'refuse', 'drop', 'keep'

# flags: the repository-scoped options it covers (each in exactly one rule).
# action: REBIND (set to the target), REFUSE (the variant is refused while the
# configuration sets one of the flags), DROP (always dropped), KEEP (always
# kept as configured: an option the installer treats as immutable,
# candidate_install.immutable_flags, #1689) or a predicate of the target
# manifest: the flags are kept as configured when it holds and dropped
# otherwise, each time with the installer's own manifest check.
Rule = namedtuple('Rule', 'flags action reason')


def _group(prefix):
    return tuple(flag for flag in install_options.repository_scoped() if flag.startswith(prefix))


RULES = (
    Rule(('--repository',), REBIND, 'the target repository'),
    Rule(('--project-manifest',), REBIND, 'the target\'s reviewed project manifest'),
    Rule(('--tekton-ci-repository',), REBIND,
         'set only when configured, to the target alone: a run binds only its own repository\'s Maven cache, and '
         'the installer never deletes a cache claim, so the home cache survives the rotation'),
    Rule(('--build-bundle',), REFUSE,
         'a build desired state is the reviewed Konflux Saferus scope (install_config.load): it does not rotate'),
    Rule(_group('--delivery'), project_install.has_delivery,
         'delivery and its approval, registry and images need the target manifest\'s delivery section '
         '(project_install.delivery_scope)'),
    Rule(_group('--dependency-overlay'), dependency_overlay_install.manifest_supported,
         'the overlay station needs verification.dependencies.overlayPath in the target manifest'),
    Rule(_group('--dependency-cache-'), lambda manifest: dependency_cache_auto_install.manifest_refusal(manifest) is None,
         'the cache fill and its warm run need verification.dependencies and tekton.modules in the target manifest'),
    Rule(_group('--generation-tool-'), KEEP,
         'the installed generator tool budget never changes without a reinstallation '
         '(candidate_install.INSTALLED_BOUNDS): it stays installed whatever the target manifest declares, and a '
         'target without tekton.tools offers its generations no tool (#1689)'),
    Rule(_group('--vulnerability-intake'), DROP,
         'the intake files issues in the home repository under its login and policy; its cursor resumes when the '
         'installation returns home'),
    Rule(_group('--external-review-'), DROP,
         'the reviewer logins are trusted for the home repository; the installer refuses the repair and its '
         'resolution without them'),
)

# options: the variant's {flag: value}. dropped: every repository-scoped flag
# the rotation drops for this target, configured or not, so a front door
# removes the whole field (an object such as dependencyCacheWarm with
# members that are no flag).
Variant = namedtuple('Variant', 'options dropped')


# Delivery never crosses repositories by default (#1643, from the #1640
# audit): its approval, registry (the push credential included) and images
# are the home repository's settings for the home environment. "The target
# supports delivery" and "the home's delivery settings are safe to reuse" are
# separate questions, so for a target other than the home repository the
# delivery rule drops every delivery option, whatever the target manifest
# declares, unless the operator answered the second question for this exact
# target: an allowlist delivery grant (#1757 S3) whose options digest is the
# configuration's (delivery_options_digest).
DELIVERY_FLAGS = _group('--delivery')


def delivery_options_digest(options, contents=None):
    """The SHA-256 of a configuration's delivery options (#1757): every
    configured option of DELIVERY_FLAGS, in flag order, a path option by the
    SHA-256 of the file it names, as canonical JSON. None when delivery is
    off (--delivery unset). Raises ValueError for a path option whose file
    cannot be read. contents ({flag: bytes}) are the bytes a caller already
    read from a path option and uses, hashed instead of reading the file
    again. The allowlist records it in a delivery grant; a rotation keeps a
    non-home target's delivery only while it is the grant's."""
    selected = {}
    for flag in sorted(DELIVERY_FLAGS):
        value = options.get(flag)
        if value in (None, False, [], ''):
            continue
        if install_options.BY_FLAG[flag].kind == install_options.PATH:
            try:
                data = contents[flag] if contents is not None and contents.get(flag) is not None else Path(value).read_bytes()
                value = {'sha256': hashlib.sha256(data).hexdigest()}
            except OSError:
                raise ValueError('The delivery option ' + flag + ' names a file that cannot be read') from None
        elif isinstance(value, Path):
            value = str(value)
        elif isinstance(value, tuple):
            value = list(value)
        selected[flag] = value
    if not selected.get('--delivery'):
        return None
    return hashlib.sha256(json.dumps(selected, sort_keys=True, separators=(',', ':')).encode()).hexdigest()


def delivery_granted(options, document, grant):
    """Whether a non-home target keeps the configuration's delivery options
    (#1757 S3): all three must hold, else they are dropped as before.
    - grant: the target's allowlist delivery grant ({environment,
      optionsSHA256}); the caller passes it only for the live environment;
    - the target manifest has a delivery section;
    - the configuration's delivery options digest is the grant's (a file an
      option names is read again: an edited images file is another digest)."""
    if not isinstance(grant, dict) or not project_install.has_delivery(document):
        return False
    try:
        current = delivery_options_digest(options)
    except ValueError:
        return False
    return current is not None and current == grant.get('optionsSHA256')


def rotation_variant(options, target, manifest, home=None, delivery_grant=None):
    """The variant of a configuration's options for the target repository.

    options: {flag: value} for what the configuration sets, of any scope.
    target: the repository (lowercase owner/name) to serve.
    manifest: the path of the target's filled project manifest.
    home: the installation's recorded home repository. A rotation back to it
    may keep the delivery options; any other target drops them
    (DELIVERY_FLAGS) unless delivery_granted holds for delivery_grant.
    delivery_grant: the target's allowlist delivery grant, or None (the
    result is then exactly the pre-#1757 S3 variant).

    Returns a Variant: the INSTALLATION options as given, --repository and
    --project-manifest bound to the target, and each other repository-scoped
    option kept, rebound or dropped by RULES. Refuses (ValueError) a
    configuration with a build bundle, an option the registry does not know,
    and a manifest that is not the target's.
    """
    unknown = sorted(set(options) - set(install_options.BY_FLAG))
    if unknown:
        raise ValueError('Not an installer option: ' + ', '.join(unknown))
    for rule in RULES:
        if rule.action == REFUSE and any(options.get(flag) not in (None, False) for flag in rule.flags):
            raise ValueError('A rotation variant is refused with ' + ', '.join(rule.flags) + ': ' + rule.reason)
    document = project_install.load(manifest, target)
    variant = {flag: value for flag, value in options.items()
               if install_options.BY_FLAG[flag].scope == install_options.INSTALLATION}
    variant['--repository'] = target
    variant['--project-manifest'] = Path(manifest).resolve()
    if '--tekton-ci-repository' in options:
        variant['--tekton-ci-repository'] = [target]
    dropped = []
    for rule in RULES:
        if rule.action in (REBIND, REFUSE):
            continue
        if rule.action == KEEP:
            variant.update((flag, options[flag]) for flag in rule.flags if flag in options)
        elif rule.flags == DELIVERY_FLAGS and target != home:
            if delivery_granted(options, document, delivery_grant):
                variant.update((flag, options[flag]) for flag in rule.flags if flag in options)
            else:
                dropped.extend(rule.flags)
        elif rule.action == DROP and home is not None and target == home:
            # Back home (repository rotate --restore): the home's own
            # settings, so the restored policy is the recorded one.
            variant.update((flag, options[flag]) for flag in rule.flags if flag in options)
        elif rule.action != DROP and rule.action(document):
            variant.update((flag, options[flag]) for flag in rule.flags if flag in options)
        else:
            dropped.extend(rule.flags)
    return Variant(variant, tuple(dropped))


def immutable_changes(options, variant_options):
    """The options the installer treats as immutable
    (candidate_install.immutable_flags) that the variant's options drop, add
    or change compared with the configuration's: phase 4's installer run
    would refuse each one after phase 3 re-scoped the credentials (#1689)."""
    def value(flag, values):
        found = values.get(flag)
        return str(found) if isinstance(found, Path) else found
    return [flag for flag in candidate_install.immutable_flags() if value(flag, options) != value(flag, variant_options)]


def _check():
    covered = [flag for rule in RULES for flag in rule.flags]
    if sorted(covered) != sorted(install_options.repository_scoped()) or len(set(covered)) != len(covered):
        raise AssertionError('Each repository-scoped option is in exactly one rotation rule')
    for rule in RULES:
        if not rule.flags or not rule.reason or not (rule.action in (REBIND, REFUSE, DROP, KEEP) or callable(rule.action)):
            raise AssertionError('Invalid rotation rule: ' + ', '.join(rule.flags))
        # An option the installer never lets a run change is never dropped
        # (#1689): its rule keeps it, whatever the target manifest declares.
        if set(rule.flags) & set(candidate_install.immutable_flags()) and rule.action != KEEP:
            raise AssertionError('An immutable installer option must be kept by its rotation rule: ' + ', '.join(rule.flags))
    # A front door drops a whole install field, so a field is in one rule.
    fields = {}
    for rule in RULES:
        for flag in rule.flags:
            field = install_options.install_field(install_options.BY_FLAG[flag])
            if field is not None and fields.setdefault(field, rule) is not rule:
                raise AssertionError('install.' + field + ' spans two rotation rules')


_check()
