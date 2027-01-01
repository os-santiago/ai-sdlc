#!/usr/bin/python
"""Idempotent client allowlist of the host model service."""
import ipaddress
import json
import os
import re
import tempfile

from ansible.module_utils.basic import AnsibleModule

DOCUMENTATION = r'''
module: ai_sdlc_allowlist
short_description: Add kind node addresses to the host model service allowlist
description:
  - Reads the JSON configuration of the host model service, adds addresses to
    its C(allowedClients) list and, when asked, prunes stale addresses inside
    one network. Every other key is preserved and never returned.
  - The file is replaced atomically (Ansible's atomic_move), keeping its mode,
    owner and SELinux context, and the directory is synced. POSIX ACLs on the
    file are not carried over.
options:
  path: {description: Configuration file, required: true, type: path}
  add: {description: Addresses that must be allowed, type: list, elements: str, default: []}
  keep: {description: Addresses never pruned (for example the bridge gateway), type: list, elements: str, default: []}
  live: {description: Addresses in use by running kind nodes of any cluster; never pruned, type: list, elements: str, default: []}
  prune: {description: Remove addresses inside prune_network that are not in add, keep or live, type: bool, default: false}
  prune_network: {description: Network (CIDR) that prune may remove addresses from; required with prune, type: str}
  backup: {description: Keep a timestamped copy before a change, type: bool, default: false}
  backup_keep: {description: Newest backup copies kept (older ones are deleted), type: int, default: 5}
'''

RETURN = r'''
allowed_clients: {description: The resulting allowlist, type: list}
added: {description: Addresses added, type: list}
removed: {description: Addresses pruned, type: list}
'''


def address(value):
    """A canonical IP address string; raises ValueError otherwise."""
    return str(ipaddress.ip_address(str(value).strip()))


def merge(current, add=(), keep=(), live=(), prune=False, prune_network=None):
    """Return (allowlist, added, removed). Order is preserved; new
    addresses are appended. Only addresses inside prune_network that no
    running node, keep entry or add entry claims are pruned; entries that
    are not addresses are never touched."""
    if not isinstance(current, list):
        raise ValueError('allowedClients must be a list')
    add = list(dict.fromkeys(address(a) for a in add if str(a).strip()))
    protected = set(add) | {address(a) for a in keep} | {address(a) for a in live}
    result = list(current)
    if prune:
        if not prune_network:
            raise ValueError('prune needs prune_network, so pruning stays inside one network')
        network = ipaddress.ip_network(prune_network, strict=False)

        def stale(entry):
            try:
                value = ipaddress.ip_address(str(entry))
            except ValueError:
                return False
            return value in network and str(value) not in protected
        result = [entry for entry in result if not stale(entry)]
    for entry in add:
        if entry not in result:
            result.append(entry)
    added = [entry for entry in result if entry not in current]
    removed = [entry for entry in current if entry not in result]
    return result, added, removed


def write_atomic(module, path, document):
    """Write next to path, then move over it with atomic_move, which copies
    the destination's mode, owner and SELinux context; sync the directory so
    the rename survives a crash."""
    directory = os.path.dirname(os.path.abspath(path))
    fd, temporary = tempfile.mkstemp(prefix='.allowlist-', dir=directory)
    try:
        with os.fdopen(fd, 'w') as handle:
            json.dump(document, handle, indent=2)
            handle.write('\n')
            handle.flush()
            os.fsync(handle.fileno())
        module.atomic_move(temporary, path)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)
    handle = os.open(directory, os.O_RDONLY)
    try:
        os.fsync(handle)
    finally:
        os.close(handle)


def prune_backups(path, keep):
    """Delete all but the newest keep copies made by backup_local."""
    directory, name = os.path.split(os.path.abspath(path))
    pattern = re.compile(re.escape(name) + r'\.[0-9]+\.[0-9]{4}-[0-9]{2}-[0-9]{2}@[0-9]{2}:[0-9]{2}:[0-9]{2}~')
    copies = sorted((entry for entry in os.scandir(directory) if pattern.fullmatch(entry.name) and entry.is_file(follow_symlinks=False)),
                    key=lambda entry: entry.stat(follow_symlinks=False).st_mtime, reverse=True)
    removed = []
    for entry in copies[max(keep, 0):]:
        os.unlink(entry.path)
        removed.append(entry.path)
    return removed


def main():
    module = AnsibleModule(
        argument_spec=dict(
            path=dict(type='path', required=True),
            add=dict(type='list', elements='str', default=[]),
            keep=dict(type='list', elements='str', default=[]),
            live=dict(type='list', elements='str', default=[]),
            prune=dict(type='bool', default=False),
            prune_network=dict(type='str'),
            backup=dict(type='bool', default=False),
            backup_keep=dict(type='int', default=5),
        ),
        supports_check_mode=True,
    )
    path = module.params['path']
    if os.path.islink(path) or not os.path.isfile(path):
        module.fail_json(msg='%s must be a regular file' % path)
    try:
        with open(path) as handle:
            document = json.load(handle)
    except (OSError, ValueError) as error:
        # Never echo the content: the file references credentials.
        module.fail_json(msg='Cannot read %s as JSON: %s' % (path, type(error).__name__))
    if not isinstance(document, dict):
        module.fail_json(msg='%s must hold a JSON object' % path)
    current = document.get('allowedClients', [])
    try:
        result, added, removed = merge(current, module.params['add'], module.params['keep'], module.params['live'],
                                       module.params['prune'], module.params['prune_network'])
    except ValueError as error:
        module.fail_json(msg=str(error))
    changed = result != current
    response = dict(changed=changed, allowed_clients=result, added=added, removed=removed,
                    diff=dict(before={'allowedClients': current}, after={'allowedClients': result}))
    if changed and not module.check_mode:
        if module.params['backup']:
            response['backup_file'] = module.backup_local(path)
            response['backups_removed'] = prune_backups(path, module.params['backup_keep'])
        document['allowedClients'] = result
        write_atomic(module, path, document)
    module.exit_json(**response)


if __name__ == '__main__':
    main()
