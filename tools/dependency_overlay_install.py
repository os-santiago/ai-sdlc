#!/usr/bin/env python3
"""Validate and render the trusted dependency overlay resolution option.

`./install.sh local ... --dependency-overlay` (docs/operations/dependency-cache.md#candidate-overlays,
epic #1035 step 2) lets the verifier request, for a candidate whose accepted
dependency version update needs releases, the catalog pipeline
ai-sdlc-maven-dependency-overlay, which resolves the releases through the
repository manager and seals them as the candidate's overlay claim. The chart
renders the sealer account, its RBAC and admission policies from the
dependencyOverlay values this module returns. Everything is checked before any
effect.
"""
import re

import kind_nodes

# Gi only, 1-999: the canonical quantity form, which the admission policy
# compares as a string (1024Mi would arrive as 1Gi).
SIZE = re.compile(r'[1-9][0-9]{0,2}Gi')
# The longest size SIZE admits (999Gi).
SIZE_LENGTH = 5
DEFAULT_SIZE = '2Gi'
# One resolution run (900 s at most) and its wait for the CI fetch pod.
DEFAULT_WAIT = 1200
MIN_WAIT, MAX_WAIT = 60, 1800


def manifest_supported(project_manifest):
    """Whether a project manifest declares what --dependency-overlay needs:
    verification.dependencies.overlayPath (also what a repository rotation,
    tools/install_rotation.py, keeps the option for)."""
    verification = (project_manifest or {}).get('verification') if isinstance(project_manifest, dict) else None
    dependencies = verification.get('dependencies') if isinstance(verification, dict) else None
    return isinstance(dependencies, dict) and bool(dependencies.get('overlayPath'))


def parse(args, project_manifest, repository_manager):
    """The validated options, or None without --dependency-overlay."""
    size, wait = getattr(args, 'dependency_overlay_size', None), getattr(args, 'dependency_overlay_wait', None)
    if not getattr(args, 'dependency_overlay', None):
        if size is not None or wait is not None:
            raise ValueError('--dependency-overlay-size and --dependency-overlay-wait require --dependency-overlay')
        return None
    if args.command not in ('plan', 'local') or getattr(args, 'configure_prepared', False):
        # The prepared transition renders from its durable intent, which does
        # not record the option; refuse rather than silently omit it.
        raise ValueError('--dependency-overlay requires plan or local without --configure-prepared')
    if args.profile != 'verification':
        raise ValueError('--dependency-overlay requires the verification profile: the verifier requests the overlays')
    if not args.tekton_ci:
        raise ValueError('--dependency-overlay resolves with the reviewed Tekton catalog: it requires --tekton-ci')
    if repository_manager is None:
        raise ValueError('--dependency-overlay resolves only through a repository manager: it requires '
                         '--repository-manager nexus or --repository-manager-url')
    if 'credential' in repository_manager:
        raise ValueError('--dependency-overlay reads the repository manager anonymously; '
                         '--repository-manager-credential-file is not supported with it yet')
    if not manifest_supported(project_manifest):
        raise ValueError('--dependency-overlay requires --project-manifest with verification.dependencies.overlayPath')
    size = DEFAULT_SIZE if size is None else size
    if not isinstance(size, str) or not SIZE.fullmatch(size):
        raise ValueError('--dependency-overlay-size takes 1Gi to 999Gi, for example 2Gi')
    wait = DEFAULT_WAIT if wait is None else wait
    if type(wait) is not int or not MIN_WAIT <= wait <= MAX_WAIT:
        raise ValueError('--dependency-overlay-wait takes %d to %d seconds' % (MIN_WAIT, MAX_WAIT))
    return {'storageSize': size, 'waitSeconds': wait}


def values(options, shared_storage):
    """The chart's dependencyOverlay values. With shared storage the work claim, like
    the dependency caches, uses the shared ReadWriteMany class, so the sealed
    volume has no node affinity: True selects kind's ai-sdlc-shared (a kind
    cluster created with --shared-storage), a string names the class
    (--shared-storage-class). Otherwise the claim is ReadWriteOnce, with the
    chart's storage.storageClass or the default class."""
    shared_class = shared_storage if isinstance(shared_storage, str) and shared_storage else (
        kind_nodes.SHARED_CLASS if shared_storage else '')
    return {'enabled': True, 'storageSize': options['storageSize'],
            'storageClass': shared_class,
            'accessMode': 'ReadWriteMany' if shared_class else 'ReadWriteOnce',
            'waitSeconds': options['waitSeconds']}
