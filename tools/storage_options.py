"""Storage classes and access modes of an installation (docs/operations/storage.md).

Every PersistentVolumeClaim the platform creates uses the cluster's default
StorageClass unless an option selects another, so a kind installation renders
and applies exactly as before. Two installer options select classes:

``--storage-class NAME``
    The class of every claim: the chart's (database, dependency proxy,
    repository manager, backup) through ``storage.storageClass``, the per-run
    Tekton workspace claims the controllers create (the chart sets
    ``AI_SDLC_WORKSPACE_STORAGE_CLASS``, and the CI admission policy is
    rendered to admit exactly that class), the Tekton CI Maven cache claims,
    the dependency cache and overlay work claims, and the vulnerability
    intake's run claims. Their access mode stays ReadWriteOnce.

``--shared-storage-class NAME`` (not on kind, where ``--shared-storage``
creates the class)
    A ReadWriteMany class for the claims several pods may mount from
    different nodes: the Tekton CI Maven caches and the dependency cache and
    overlay work claims. Without it those stay ReadWriteOnce, so the pods
    that mount one claim must run on the node that holds it (the scheduling
    consequences are in docs/operations/storage.md).
"""
import re

# The chart schema's pattern (values.schema.json): a DNS-1123 subdomain.
CLASS = re.compile(r'[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?')


def check_class(value, option):
    """A StorageClass name, or a ValueError naming the option."""
    if not isinstance(value, str) or not CLASS.fullmatch(value):
        raise ValueError('%s must be a StorageClass name (a DNS-1123 subdomain)' % option)
    return value


def validate(args):
    """Refuses the options where they cannot apply, before any effect."""
    storage_class = getattr(args, 'storage_class', None)
    shared_class = getattr(args, 'shared_storage_class', None)
    if storage_class is None and shared_class is None:
        return
    if args.command not in ('plan', 'local') or args.platform not in ('kind', 'openshift'):
        raise ValueError('--storage-class and --shared-storage-class require plan or local on the kind or openshift platform')
    if storage_class is not None:
        check_class(storage_class, '--storage-class')
    if shared_class is not None:
        check_class(shared_class, '--shared-storage-class')
        if args.platform == 'kind':
            raise ValueError('--shared-storage-class is for clusters with a ReadWriteMany class; on kind use '
                             '--workers N --shared-storage, which creates ai-sdlc-shared')


def chart_values(args):
    """The chart's storage values; empty without --storage-class, so default
    values, and so renders, are unchanged."""
    storage_class = getattr(args, 'storage_class', None)
    return {'storage': {'storageClass': storage_class}} if storage_class else {}


def shared_class(args, kind_shared=False):
    """The ReadWriteMany class of the shared claims, or None (ReadWriteOnce):
    --shared-storage-class, or ai-sdlc-shared on a kind cluster created with
    --shared-storage."""
    if getattr(args, 'shared_storage_class', None):
        return args.shared_storage_class
    if kind_shared:
        import kind_nodes
        return kind_nodes.SHARED_CLASS
    return None


def report(args):
    """The plan's storage section; empty without either option."""
    storage_class = getattr(args, 'storage_class', None)
    shared = getattr(args, 'shared_storage_class', None)
    if not storage_class and not shared:
        return {}
    return {'storage': {'storageClass': storage_class or '(cluster default)',
                        'sharedClaims': ({'storageClass': shared, 'accessMode': 'ReadWriteMany'} if shared else
                                         {'storageClass': storage_class or '(cluster default)', 'accessMode': 'ReadWriteOnce'})}}


CONFIGMAP = 'ai-sdlc-config'
INSTALLED_KEY = 'AI_SDLC_WORKSPACE_STORAGE_CLASS'


def installed_class(run, kubectl, namespace):
    """The installed --storage-class: the class name, '' for the cluster
    default, or None before the first installation. Read-only."""
    import json
    result = run(kubectl + ['--request-timeout=10s', 'get', 'configmap', CONFIGMAP, '-n', namespace,
                            '--ignore-not-found', '-o', 'json'], capture_output=True, timeout=15)
    if not result.stdout.strip():
        return None
    try:
        data = json.loads(result.stdout).get('data') or {}
        installed = data.get(INSTALLED_KEY, '')
        if not isinstance(installed, str) or (installed and not CLASS.fullmatch(installed)):
            raise ValueError()
    except (AttributeError, ValueError):
        raise ValueError('The installed runtime configuration is malformed; preserve it for review') from None
    return installed


def check_reinstall(run, kubectl, namespace, args, created):
    """require_unchanged where an installation may exist. On OpenShift always:
    a fresh local state directory (another workstation, a recreated
    --cluster directory) says nothing about the cluster. On kind only for an
    existing cluster, which a fresh one cannot hold."""
    if args.command != 'local' or args.platform not in ('kind', 'openshift') or (args.platform == 'kind' and created):
        return None
    return require_unchanged(run, kubectl, namespace, getattr(args, 'storage_class', None))


def require_classes(run, kubectl, names):
    """Each named StorageClass exists (read-only); kind's counterpart of the
    OpenShift preflight check."""
    for option, name in names:
        if name and run(kubectl + ['get', 'storageclass', name, '-o', 'name'], capture_output=True,
                        check=False).returncode != 0:
            raise ValueError('StorageClass %s (%s) does not exist in the cluster' % (name, option))


def with_workspace_class(rendered, storage_class):
    """A rendered run whose source workspace claim takes the installed
    class, as the controllers' runs do (the CI policy admits only that
    class); unchanged without one."""
    if not storage_class:
        return rendered
    import copy
    rendered = copy.deepcopy(rendered)
    for workspace in rendered['spec'].get('workspaces', []):
        if workspace.get('name') == 'source' and 'volumeClaimTemplate' in workspace:
            workspace['volumeClaimTemplate']['spec']['storageClassName'] = check_class(storage_class, 'the installed storage class')
    return rendered


def require_unchanged(run, kubectl, namespace, explicit):
    """A reinstall keeps the installed --storage-class. A claim's class cannot
    change (neither a PersistentVolumeClaim's nor a StatefulSet's claim
    template), so a different class, or omitting the option on an
    installation that set one, is refused before any change instead of
    failing in the middle of the chart upgrade. Read-only; nothing before the
    first installation."""
    installed = installed_class(run, kubectl, namespace)
    if installed is None:
        return None
    if (explicit or '') != installed:
        if installed and explicit is None:
            raise ValueError('The installation uses StorageClass %s; pass --storage-class %s to keep it '
                             '(claims cannot change class)' % (installed, installed))
        raise ValueError('The installation\'s claims use %s; their class cannot change, so --storage-class %s is refused '
                         '(docs/operations/storage.md#changing-classes)'
                         % ('StorageClass ' + installed if installed else 'the default StorageClass', explicit))
    return installed or None
