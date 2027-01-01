#!/usr/bin/python
"""Resolve the host directory of a shared-storage claim from its live volume."""
import json
import os
import time

from ansible.module_utils.basic import AnsibleModule

DOCUMENTATION = r'''
module: ai_sdlc_claim_directory
short_description: Host directory of a bound ai-sdlc-shared PersistentVolumeClaim
description:
  - Reads the claim's C(spec.volumeName), then that PersistentVolume's node
    path, and maps it under the host directory the kind nodes mount at the
    shared storage path. The directory is derived from the live volume
    identity, never from a glob, so a directory left by an earlier cluster
    cannot be chosen. Read only; supports check mode.
options:
  kubectl: {description: kubectl binary, type: path, required: true}
  kubeconfig: {description: kubeconfig file, type: path, required: true}
  context: {description: kubectl context, type: str, required: true}
  namespace: {description: Claim namespace, type: str, required: true}
  claim: {description: Claim name, type: str, required: true}
  shared_host_dir: {description: Host directory the nodes mount at shared_path, type: path, required: true}
  shared_path: {description: Node path of the shared storage, type: str, default: /var/local/ai-sdlc-shared}
  wait_seconds: {description: How long to wait for the claim to bind, type: int, default: 0}
'''


def volume_path(volume):
    spec = volume.get('spec') or {}
    return (spec.get('hostPath') or {}).get('path') or (spec.get('local') or {}).get('path')


def host_directory(volume, shared_path, shared_host_dir):
    """Map the volume's node path to the host. The path must be one direct
    child of shared_path named after the volume, as local-path names it."""
    name = (volume.get('metadata') or {}).get('name') or ''
    path = volume_path(volume) or ''
    prefix = shared_path.rstrip('/') + '/'
    child = path[len(prefix):] if path.startswith(prefix) else ''
    if not name or not child or '/' in child or child in ('.', '..') or not child.startswith(name + '_'):
        raise ValueError('Volume %s is not a shared-storage directory under %s' % (name or '?', shared_path))
    return os.path.join(shared_host_dir, child)


def main():
    module = AnsibleModule(
        argument_spec=dict(
            kubectl=dict(type='path', required=True),
            kubeconfig=dict(type='path', required=True),
            context=dict(type='str', required=True),
            namespace=dict(type='str', required=True),
            claim=dict(type='str', required=True),
            shared_host_dir=dict(type='path', required=True),
            shared_path=dict(type='str', default='/var/local/ai-sdlc-shared'),
            wait_seconds=dict(type='int', default=0),
        ),
        supports_check_mode=True,
    )
    p = module.params
    base = [p['kubectl'], '--kubeconfig', p['kubeconfig'], '--context', p['context'], '--request-timeout=30s']

    def get(*args):
        rc, out, err = module.run_command(base + ['get'] + list(args) + ['-o', 'json'])
        return json.loads(out) if rc == 0 else None

    deadline = time.monotonic() + max(p['wait_seconds'], 0)
    while True:
        claim = get('pvc', p['claim'], '-n', p['namespace'])
        volume_name = ((claim or {}).get('spec') or {}).get('volumeName')
        if claim and volume_name and (claim.get('status') or {}).get('phase') == 'Bound':
            break
        if time.monotonic() >= deadline:
            module.fail_json(msg='Claim %s/%s is %s' % (p['namespace'], p['claim'],
                                                        'not bound' if claim else 'absent'))
        time.sleep(2)
    volume = get('pv', volume_name)
    if not volume:
        module.fail_json(msg='Cannot read volume %s' % volume_name)
    claim_ref = (volume.get('spec') or {}).get('claimRef') or {}
    if (claim_ref.get('namespace'), claim_ref.get('name')) != (p['namespace'], p['claim']):
        module.fail_json(msg='Volume %s is not bound to %s/%s' % (volume_name, p['namespace'], p['claim']))
    try:
        directory = host_directory(volume, p['shared_path'], p['shared_host_dir'])
    except ValueError as error:
        module.fail_json(msg=str(error))
    if os.path.islink(directory) or not os.path.isdir(directory):
        module.fail_json(msg='The host directory of volume %s is missing or not a directory: %s' % (volume_name, directory))
    with os.scandir(directory) as entries:
        empty = next(entries, None) is None
    module.exit_json(changed=False, directory=directory, volume_name=volume_name, empty=empty)


if __name__ == '__main__':
    main()
