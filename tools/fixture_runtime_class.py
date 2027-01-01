"""Grant disposable fixture controllers read access to exactly one RuntimeClass.

The chart grants the execution and verification controllers only `get` on the
configured sandbox RuntimeClass, by name (templates/sandbox.yaml). The kind
fixtures give their controller identities the same single-name permission, so
the controllers' real preflight reads the class the kind installer created
(`./install.sh sandbox`). The cluster-scoped objects carry a per-run nonce
label and are removed by that label, never by name alone.

A run killed before its cleanup (for example by SIGKILL) leaves its grant
behind. Each new grant first sweeps such stale grants: those whose label
carries a well-formed nonce and that are older than any fixture run.
"""
from datetime import datetime, timezone
import json
import re
import secrets

RUNTIME_CLASS = 'ai-sdlc-offline'
LABEL = 'ai-sdlc.io/runtime-class-fixture'
# Longer than any fixture run (each bounds its own steps to minutes), so a
# concurrent run's grant on the same cluster is never swept.
STALE_SECONDS = 3600
_NONCE = re.compile(r'[0-9a-f]{16}')


def new_nonce():
    return secrets.token_hex(8)


def objects(nonce, subjects, runtime_class=RUNTIME_CLASS):
    """The ClusterRole and ClusterRoleBinding for (namespace, service account) subjects."""
    if not subjects:
        raise ValueError('RuntimeClass fixture grant needs a subject')
    name = 'ai-sdlc-fixture-runtime-class-' + nonce
    metadata = {'name': name, 'labels': {LABEL: nonce}}
    return {'apiVersion': 'v1', 'kind': 'List', 'items': [
        {'apiVersion': 'rbac.authorization.k8s.io/v1', 'kind': 'ClusterRole', 'metadata': metadata,
         'rules': [{'apiGroups': ['node.k8s.io'], 'resources': ['runtimeclasses'],
                    'resourceNames': [runtime_class], 'verbs': ['get']}]},
        {'apiVersion': 'rbac.authorization.k8s.io/v1', 'kind': 'ClusterRoleBinding', 'metadata': metadata,
         'roleRef': {'apiGroup': 'rbac.authorization.k8s.io', 'kind': 'ClusterRole', 'name': name},
         'subjects': [{'kind': 'ServiceAccount', 'name': account, 'namespace': namespace}
                      for namespace, account in subjects]}]}


def sweep(call, now=None):
    """Revoke grants older than STALE_SECONDS that an interrupted run left.

    Only objects carrying the fixture label with a nonce new_nonce() could
    have produced are considered, and each is removed by its own nonce label.
    """
    now = now or datetime.now(timezone.utc)
    listed = json.loads(call(['get', 'clusterrolebinding,clusterrole', '-l', LABEL, '-o', 'json']) or b'{}')
    stale = set()
    for item in listed.get('items', []):
        metadata = item.get('metadata', {})
        nonce = metadata.get('labels', {}).get(LABEL, '')
        try:
            created = datetime.fromisoformat(metadata['creationTimestamp'].replace('Z', '+00:00'))
        except (KeyError, AttributeError, ValueError):
            continue
        if _NONCE.fullmatch(nonce) and (now - created).total_seconds() > STALE_SECONDS:
            stale.add(nonce)
    for nonce in sorted(stale):
        revoke(call, nonce)
    return sorted(stale)


def grant(call, nonce, subjects, runtime_class=RUNTIME_CLASS):
    sweep(call)
    call(['create', '-f', '-'], objects(nonce, subjects, runtime_class))


def revoke(call, nonce):
    """Remove only this run's grant; safe when nothing was created."""
    call(['delete', 'clusterrolebinding,clusterrole', '-l', LABEL + '=' + nonce,
          '--ignore-not-found', '--wait=true'])
