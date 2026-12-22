#!/usr/bin/env python3
"""Validate and render the automated dependency cache refresh option.

`./install.sh local ... --dependency-cache-auto` (issue #1057,
docs/operations/dependency-cache.md#automated-refresh-and-seal) lets the
verifier request, when a verification finds no sealed deps-<key> cache for its
base key, the catalog pipeline ai-sdlc-maven-dependency-cache, which fills the
cache from the verification's pinned base revision through the repository
manager and seals it, and wait (bounded) for it instead of stopping with
dependencies-unavailable. The chart renders the cache sealer account, its RBAC
and admission policies from the dependencyCacheAuto values this module
returns. Everything is checked before any effect.
"""
import re

import kind_nodes
import repository_manager_install

# Gi only, 1-999: the canonical quantity form, which the admission policy
# compares as a string (1024Mi would arrive as 1Gi).
SIZE = re.compile(r'[1-9][0-9]{0,2}Gi')
# The longest size SIZE admits (999Gi).
SIZE_LENGTH = 5
DEFAULT_SIZE = '8Gi'
DEFAULT_WAIT = 1200
# One fill run is bounded to 3600 s; a fill that outlasts the wait keeps
# running and seals for later verifications.
MIN_WAIT, MAX_WAIT = 60, 3600
# The module slots of the cache pipeline (tekton_ci_install.CACHE_PIPELINE_SLOTS).
MAX_MODULES = 8


def manifest_refusal(project_manifest):
    """Why a project manifest cannot be filled with --dependency-cache-auto,
    or None: it needs verification.dependencies and 1 to MAX_MODULES
    tekton.modules (also what a repository rotation, tools/install_rotation.py,
    keeps the option for)."""
    manifest = project_manifest if isinstance(project_manifest, dict) else {}
    verification = manifest.get('verification')
    dependencies = verification.get('dependencies') if isinstance(verification, dict) else None
    if not isinstance(dependencies, dict):
        return '--dependency-cache-auto requires --project-manifest with verification.dependencies'
    tekton = manifest.get('tekton')
    modules = tekton.get('modules') if isinstance(tekton, dict) else None
    if not isinstance(modules, dict) or not 1 <= len(modules) <= MAX_MODULES:
        return '--dependency-cache-auto fills the manifest\'s tekton.modules: it requires 1 to %d of them' % MAX_MODULES
    return None


def parse(args, project_manifest, repository_manager):
    """The validated options, or None without --dependency-cache-auto."""
    size, wait = getattr(args, 'dependency_cache_auto_size', None), getattr(args, 'dependency_cache_auto_wait', None)
    if not getattr(args, 'dependency_cache_auto', None):
        if size is not None or wait is not None:
            raise ValueError('--dependency-cache-auto-size and --dependency-cache-auto-wait require --dependency-cache-auto')
        return None
    if args.command not in ('plan', 'local') or getattr(args, 'configure_prepared', False):
        # The prepared transition renders from its durable intent, which does
        # not record the option; refuse rather than silently omit it.
        raise ValueError('--dependency-cache-auto requires plan or local without --configure-prepared')
    if args.profile != 'verification':
        raise ValueError('--dependency-cache-auto requires the verification profile: the verifier requests the fills')
    if not args.tekton_ci:
        raise ValueError('--dependency-cache-auto fills with the reviewed Tekton catalog: it requires --tekton-ci')
    if not repository_manager_install.refresh_allowed(repository_manager):
        # The fill builds the base revision (compile and package plugins can
        # run repository code) with the manager's egress, so that egress must
        # be the manager alone: the in-cluster manager, or an external one
        # whose networks --repository-manager-egress-cidr pins.
        raise ValueError('--dependency-cache-auto fills only through a repository manager whose egress is pinned: it requires '
                         '--repository-manager nexus, or --repository-manager-url with --repository-manager-egress-cidr')
    reason = manifest_refusal(project_manifest)
    if reason:
        raise ValueError(reason)
    size = DEFAULT_SIZE if size is None else size
    if not isinstance(size, str) or not SIZE.fullmatch(size):
        raise ValueError('--dependency-cache-auto-size takes 1Gi to 999Gi, for example 8Gi')
    wait = DEFAULT_WAIT if wait is None else wait
    if type(wait) is not int or not MIN_WAIT <= wait <= MAX_WAIT:
        raise ValueError('--dependency-cache-auto-wait takes %d to %d seconds' % (MIN_WAIT, MAX_WAIT))
    return {'storageSize': size, 'waitSeconds': wait}


def values(options, shared_storage):
    """The chart's dependencyCacheAuto values. With shared storage the work claim, like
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
