#!/usr/bin/python
"""Read-only discovery of kind node containers: names, addresses, shared mount."""
import json

from ansible.module_utils.basic import AnsibleModule

DOCUMENTATION = r'''
module: ai_sdlc_kind_nodes
short_description: Discover the running node containers of a kind cluster
description:
  - Lists every container labelled C(io.x-k8s.kind.cluster), running or
    stopped, and returns the running nodes of one cluster with their
    addresses and the host directory they all mount at the shared storage
    path, the addresses of every kind node of any cluster, the names of
    stopped kind nodes (they hold no address until restarted, and then get a
    new one) and the gateways of the container network. Read only; supports
    check mode.
options:
  provider: {description: podman or docker, type: str, default: podman, choices: [podman, docker]}
  cluster: {description: kind cluster name, type: str, required: true}
  network: {description: Only report addresses on this container network (empty for all), type: str, default: kind}
  shared_path: {description: Path every node mounts the shared host directory at, type: str, default: /var/local/ai-sdlc-shared}
'''

LABEL = 'io.x-k8s.kind.cluster'
ROLE = 'io.x-k8s.kind.role'


def describe(document, network='kind', shared_path='/var/local/ai-sdlc-shared'):
    """One node from a container inspect document."""
    labels = (document.get('Config') or {}).get('Labels') or {}
    networks = (document.get('NetworkSettings') or {}).get('Networks') or {}
    addresses = [value.get('IPAddress') for name, value in sorted(networks.items())
                 if (not network or name == network) and value and value.get('IPAddress')]
    mounts = document.get('Mounts') or []
    shared = next(((m.get('Source') or m.get('source') or '') for m in mounts
                   if (m.get('Destination') or m.get('destination')) == shared_path), None)
    name = (document.get('Name') or '').lstrip('/')
    running = bool((document.get('State') or {}).get('Running'))
    return {'name': name, 'cluster': labels.get(LABEL), 'role': labels.get(ROLE), 'addresses': addresses,
            'sharedSource': shared, 'running': running}


def gateways(documents):
    """Gateways of a network from podman or docker network inspect."""
    found = []
    for document in documents or []:
        for subnet in document.get('subnets') or []:
            found.append(subnet.get('gateway'))
        for config in (document.get('IPAM') or {}).get('Config') or []:
            found.append(config.get('Gateway'))
    return sorted({g for g in found if g})


def summarize(documents, cluster, network='kind', shared_path='/var/local/ai-sdlc-shared'):
    """Nodes of cluster, their addresses, the common shared source, and the
    addresses of every kind node. A partial or inconsistent shared mount is
    refused, as the installer does."""
    described = [describe(d, network, shared_path) for d in documents]
    nodes = sorted((n for n in described if n['cluster'] == cluster and n['running']), key=lambda n: n['name'])
    sources = [n['sharedSource'] for n in nodes]
    found = {s for s in sources if s is not None}
    if found and (len(found) != 1 or None in sources or '' in found):
        raise ValueError('The nodes of %s do not all mount one shared storage directory' % cluster)
    return {
        'nodes': nodes,
        'addresses': [a for n in nodes for a in n['addresses']],
        'shared_source': found.pop() if found else None,
        # On every network: pruning may cover any subnet, and a node of
        # another cluster may sit on another network.
        'all_kind_addresses': sorted({a for d in documents for a in describe(d, '', shared_path)['addresses']}),
        'stopped_nodes': sorted(n['name'] for n in described if not n['running']),
    }


def main():
    module = AnsibleModule(
        argument_spec=dict(
            provider=dict(type='str', default='podman', choices=['podman', 'docker']),
            cluster=dict(type='str', required=True),
            network=dict(type='str', default='kind'),
            shared_path=dict(type='str', default='/var/local/ai-sdlc-shared'),
        ),
        supports_check_mode=True,
    )
    provider = module.get_bin_path(module.params['provider'], required=True)
    rc, out, err = module.run_command([provider, 'ps', '--all', '--filter', 'label=' + LABEL, '--format', '{{.ID}}'])
    if rc != 0:
        module.fail_json(msg='Cannot list containers', stderr=err)
    ids = [line.strip() for line in out.splitlines() if line.strip()]
    documents = []
    if ids:
        rc, out, err = module.run_command([provider, 'inspect'] + ids)
        if rc != 0:
            module.fail_json(msg='Cannot inspect kind node containers', stderr=err)
        documents = json.loads(out)
    try:
        result = summarize(documents, module.params['cluster'], module.params['network'], module.params['shared_path'])
    except ValueError as error:
        module.fail_json(msg=str(error))
    result['gateways'] = []
    if module.params['network']:
        rc, out, err = module.run_command([provider, 'network', 'inspect', module.params['network']])
        if rc == 0:
            result['gateways'] = gateways(json.loads(out))
    module.exit_json(changed=False, **result)


if __name__ == '__main__':
    main()
