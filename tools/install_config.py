"""Strict, credential-free desired state for the supported local installer."""
import hashlib
import json
from pathlib import Path
import re

import install_options

# The LocalInstallation fields, from the option registry (tools/install_options.py).
FIELDS = install_options.local_fields()
REQUIRED = ('cluster', 'provider', 'repository', 'environment', 'profile', 'images')
OPTIONAL = tuple(sorted(set(FIELDS) - set(REQUIRED)))
# Every field that is not a JSON string: booleans, integers and lists.
NOT_STRINGS = tuple(sorted(field for field, kind in install_options.local_kinds().items()
                           if kind in (install_options.FLAG, install_options.INT, install_options.LIST)))


def _unique(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError('Duplicate installation configuration field')
        result[key] = value
    return result


def load(path):
    path = Path(path).resolve()
    with path.open('rb') as source:
        raw = source.read(16385)
    if len(raw) > 16384:
        raise ValueError('Installation configuration exceeds 16 KiB')
    try:
        config = json.loads(raw, object_pairs_hook=_unique)
    except (UnicodeError, json.JSONDecodeError) as exc:
        raise ValueError('Invalid installation configuration JSON') from exc
    fields = {'apiVersion', 'kind', *REQUIRED}
    budget = ('generationSeconds', 'generationSteps', 'generationAnswerTokens')
    if not isinstance(config, dict) or set(config) - set(OPTIONAL) != fields:
        raise ValueError('Installation configuration requires exactly the documented fields')
    if any(not isinstance(value, str) for key, value in config.items() if key not in NOT_STRINGS):
        raise ValueError('Installation configuration fields must be strings')
    if 'projectManifest' in config and (not config['projectManifest'] or '\x00' in config['projectManifest']
            or config['profile'] != 'verification' or config['repository'] in ('os-santiago/homedir', 'os-santiago/saferus')):
        raise ValueError('A project manifest requires the verification profile and a non-reference repository')
    if config['apiVersion'] != 'ai-sdlc.io/local-install/v1' or config['kind'] != 'LocalInstallation':
        raise ValueError('Unsupported installation configuration version or kind')
    if (not re.fullmatch(r'[a-z][a-z0-9-]{0,35}', config['cluster'])
            or config['provider'] not in ('auto', 'docker', 'podman')
            or not re.fullmatch(r'[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+', config['repository'])
            or any(part in ('.', '..') for part in config['repository'].split('/'))
            or not re.fullmatch(r'[a-z0-9][a-z0-9-]{0,62}', config['environment'])
            or config['profile'] not in ('maintenance', 'shadow', 'candidate', 'verification')
            or not config['images'] or '\x00' in config['images']):
        raise ValueError('Invalid or unsupported local installation scope')
    if config.get('platform', 'kind') not in ('kind', 'konflux'):
        raise ValueError('Unsupported installation platform')
    if 'buildBundle' in config and (not config['buildBundle'] or '\x00' in config['buildBundle']
            or config.get('platform') != 'konflux' or config['profile'] != 'verification'
            or config['repository'] != 'os-santiago/saferus' or config['environment'] != 'ai-sdlc-production'
            or config.get('merge') is not True or config.get('publication') is not True or config.get('independentReview') is not True):
        raise ValueError('Build desired state requires reviewed Konflux Saferus scope')
    if config.get('platform') == 'konflux' and 'buildBundle' not in config and (config['profile'] != 'maintenance'
            or config['repository'] != 'os-santiago/saferus' or config['environment'] != 'ai-sdlc-production'
            or config.get('publication') or config.get('merge') or 'independentReview' in config):
        raise ValueError('Konflux capability supports only frozen Saferus test production')
    if 'independentReview' in config and (type(config['independentReview']) is not bool or config['profile'] != 'verification'):
        raise ValueError('Independent review requires a boolean and verification profile')
    if 'reviewVerdictReask' in config and (type(config['reviewVerdictReask']) is not bool or (config['reviewVerdictReask'] and config.get('independentReview') is not True)):
        raise ValueError('A review verdict re-ask requires a boolean and independent review')
    if 'reviewRepair' in config and (type(config['reviewRepair']) is not bool or (config['reviewRepair'] and config.get('independentReview') is not True)):
        raise ValueError('Review repair requires a boolean and independent review')
    if 'publication' in config and (type(config['publication']) is not bool or (config['publication'] and (config['profile'] != 'verification' or config.get('independentReview') is not True or (config['repository'] not in ('os-santiago/homedir', 'os-santiago/saferus') and 'projectManifest' not in config)))):
        raise ValueError('Publication requires verification, independent review and a reviewed repository')
    if 'merge' in config and (type(config['merge']) is not bool or (config['merge'] and config.get('publication') is not True)):
        raise ValueError('Merge requires explicit verified publication')
    # The delivery station (--delivery). The installer also requires
    # --tekton-ci and checks the manifest's delivery.namespace against the
    # environment once it reads the manifest.
    if 'delivery' in config and (type(config['delivery']) is not bool or (config['delivery'] and (
            'projectManifest' not in config or config.get('merge') is not True))):
        raise ValueError('Delivery requires a boolean, a project manifest and merge')
    if 'externalReviewRepair' in config and (type(config['externalReviewRepair']) is not bool or (config['externalReviewRepair'] and (
            config.get('publication') is not True or config.get('merge') is not True or config.get('independentReview') is not True))):
        raise ValueError('External review repair requires a boolean, publication, merge and independent review')
    if 'externalReviewActors' in config and (config.get('externalReviewRepair') is not True or not isinstance(config['externalReviewActors'], list)
            or not all(isinstance(a, str) for a in config['externalReviewActors'])):
        raise ValueError('externalReviewActors requires external review repair and a list of logins')
    if 'externalReviewResolveNotApplicable' in config and (config.get('externalReviewRepair') is not True or type(config['externalReviewResolveNotApplicable']) is not bool):
        raise ValueError('externalReviewResolveNotApplicable requires external review repair and a boolean')
    if config.get('externalReviewRepair') is True and not config.get('externalReviewActors'):
        raise ValueError('External review repair requires externalReviewActors')
    if 'ciFailureRepair' in config and (type(config['ciFailureRepair']) is not bool or (config['ciFailureRepair'] and (
            config.get('publication') is not True or config.get('merge') is not True or config.get('independentReview') is not True))):
        raise ValueError('CI-failure repair requires a boolean, publication, merge and independent review')
    if 'generationSeconds' in config and (type(config['generationSeconds']) is not int or not 600 <= config['generationSeconds'] <= 1800):
        raise ValueError('generationSeconds must be an integer from 600 to 1800')
    if 'generationSteps' in config and (type(config['generationSteps']) is not int or not 24 <= config['generationSteps'] <= 64):
        raise ValueError('generationSteps must be an integer from 24 to 64')
    if 'generationAnswerTokens' in config and (type(config['generationAnswerTokens']) is not int
                                               or not 4096 <= config['generationAnswerTokens'] <= 8192):
        raise ValueError('generationAnswerTokens must be an integer from 4096 to 8192')
    if any(key in config for key in budget) and config['profile'] not in ('candidate', 'verification'):
        raise ValueError('A generation budget requires the candidate or verification profile')
    # The sandbox RuntimeClass, so a reinstall need not repeat --runtime-class.
    # Only an OpenShift installation (--platform openshift) selects a class
    # other than ai-sdlc-offline; the installer refuses it on kind or Konflux.
    if 'runtimeClass' in config:
        import candidate_install
        try:
            candidate_install.validate_runtime_class(config['runtimeClass'])
        except ValueError:
            raise ValueError('runtimeClass must be a DNS-1123 RuntimeClass name such as kata') from None
        if config['profile'] not in ('candidate', 'verification'):
            raise ValueError('runtimeClass requires the candidate or verification profile')
        if 'platform' in config and config['runtimeClass'] != 'ai-sdlc-offline':
            raise ValueError('runtimeClass selects a platform sandbox class only with --platform openshift (kind and Konflux use ai-sdlc-offline)')
    digest = 'sha256:' + hashlib.sha256(json.dumps(config, sort_keys=True, separators=(',', ':')).encode()).hexdigest()
    values = {FIELDS[key]: value for key, value in config.items() if key not in ('apiVersion', 'kind')}
    values['images'] = (path.parent / config['images']).resolve()
    if 'buildBundle' in config:
        values['build_bundle'] = (path.parent / config['buildBundle']).resolve()
    if 'projectManifest' in config:
        values['project_manifest'] = (path.parent / config['projectManifest']).resolve()
    return values, digest


def resolve(args):
    """Reject conflicting CLI scope before any external calls; never import auth."""
    if args.config is None:
        return None
    if args.command not in ('plan', 'local', 'status', 'credentials', 'sandbox'):
        raise ValueError('--config supports plan, local, status, credentials and sandbox only')
    values, digest = load(args.config)
    for key, value in values.items():
        supplied = getattr(args, key)
        if key in ('images', 'build_bundle', 'project_manifest') and supplied is not None:
            supplied = supplied.resolve()
        if supplied is not None and supplied != value:
            raise ValueError('CLI option conflicts with installation configuration: ' + key)
        # Status and credential operations address the same scope without
        # changing the installed profile or requesting shadow activation.
        if key in ('build_bundle', 'delivery', 'generation_seconds', 'generation_steps', 'generation_answer_tokens', 'runtime_class') and args.command not in ('plan', 'local'):
            continue
        if key != 'profile' or args.command in ('plan', 'local'):
            setattr(args, key, value)
    return digest


def rotation_variant(config, target, manifest, home=None, delivery_grant=None):
    """The LocalInstallation document of this installation re-pointed at the
    target repository (the local overlay of install_rotation.rotation_variant,
    issue #1640): repository and projectManifest (absolute) bound to the
    target, the fields the rotation drops removed, every other field as given.
    home: the recorded home repository (delivery is kept for it, and for
    another target only under its allowlist delivery_grant, #1757 S3).
    Offline; it applies nothing (`repository rotate`, #1643)."""
    import install_rotation
    flags = {option.local: option.flag for option in install_options.OPTIONS if option.local}
    variant = install_rotation.rotation_variant(
        {flags[key]: value for key, value in config.items() if key in flags}, target, manifest, home, delivery_grant)
    result = {key: value for key, value in config.items()
              if key not in flags or flags[key] not in variant.dropped}
    for key, flag in flags.items():
        if install_options.BY_FLAG[flag].scope == install_options.REPOSITORY and flag in variant.options:
            value = variant.options[flag]
            result[key] = str(value) if isinstance(value, Path) else value
    return result
