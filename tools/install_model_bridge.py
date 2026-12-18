"""The local model bridge: a model upstream on the kind network's host side (#1125).

With the `local-bridge` preset, the model service runs on this host and
listens on the kind network's gateway address (10.89.0.1 on podman's kind
network). Two failures of that setup used to surface only late, as a
generic probe timeout or as crash-looping gateways at the rollout deadline:

- ``bridge_down``: with podman, the kind network's bridge interface exists
  only while a container is attached to the network. After the last kind
  node stops, the address disappears and the service cannot listen on it.
  The installer checks this before the probe and names it
  ``model-bridge-network-down`` with the exact remedy.
- ``reconcile_clients``: a service that admits clients by address
  (``allowedClients``) must admit every node of a new cluster, because pod
  traffic leaves through SNAT to the node address. After the cluster is
  created and before the chart, the installer either adds the node
  addresses to the service configuration (only with ``--bridge-config``,
  for a file this user owns) or checks, from inside each node, that the
  service admits it, and waits a bounded time for the operator to allow
  the addresses (``model-bridge-client-denied``).

Every check is read-only except the opt-in configuration update. No
credential is printed or placed on a command line: the node check sends the
operator's --model-credential-file token on standard input.
"""
import errno
import ipaddress
import json
import os
from pathlib import Path
import socket
import stat
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit

DOWN = 'model-bridge-network-down'
DENIED = 'model-bridge-client-denied'
# kind's default network on podman (and the local-bridge preset's address).
PODMAN_KIND_SUBNET = '10.89.0.0/24'
KEEPER = 'ai-sdlc-bridge-keeper'
KEEPER_IMAGE = 'registry.k8s.io/pause:3.10'
CLIENT_WAIT_SECONDS = 180
CLIENT_POLL_SECONDS = 5
RELOAD_GRACE_SECONDS = 15
NODE_CHECK_SECONDS = 10
DOCS = 'docs/quickstart.md#local-model-bridge'
SERVICE_DOCS = 'tools/local_model_service/README.md'


def upstream_address(url):
    """The literal IP address of a plain-HTTP upstream URL, else None (an
    HTTPS upstream is a DNS name and never the local bridge)."""
    if not isinstance(url, str) or not url.startswith('http://'):
        return None
    try:
        return ipaddress.ip_address(urlsplit(url).hostname or '')
    except ValueError:
        return None


def address_present(address):
    """Whether a local interface holds address: binding a UDP socket to it
    (any port) fails with EADDRNOTAVAIL exactly when no interface has it.
    Any other error is not evidence of absence."""
    family = socket.AF_INET6 if ipaddress.ip_address(address).version == 6 else socket.AF_INET
    try:
        with socket.socket(family, socket.SOCK_DGRAM) as probe:
            probe.bind((str(address), 0))
    except OSError as error:
        return error.errno != errno.EADDRNOTAVAIL
    return True


def network_name(provider):
    """The network kind uses (KIND_EXPERIMENTAL_<PROVIDER>_NETWORK, default kind)."""
    return os.environ.get('KIND_EXPERIMENTAL_%s_NETWORK' % str(provider).upper(), 'kind')


def kind_network(run, provider):
    """('present', {'name', 'subnets', 'gateways'}), ('absent', None) or
    ('unknown', None) for the provider's kind network, read with
    `<provider> network inspect` (podman and docker JSON shapes)."""
    name = network_name(provider)
    try:
        result = run([provider, 'network', 'inspect', name], capture_output=True, check=False, timeout=30)
    except (OSError, subprocess.SubprocessError):
        return 'unknown', None
    if result.returncode != 0:
        text = (result.stderr or '').lower()
        absent = any(word in text for word in ('no such network', 'not found', 'unable to find network'))
        return ('absent' if absent else 'unknown'), None
    try:
        document = json.loads(result.stdout or 'null')
    except ValueError:
        return 'unknown', None
    item = document[0] if isinstance(document, list) and document else document
    if not isinstance(item, dict):
        return 'unknown', None
    pairs = [(s.get('subnet'), s.get('gateway')) for s in item.get('subnets') or [] if isinstance(s, dict)]
    pairs += [(c.get('Subnet'), c.get('Gateway')) for c in ((item.get('IPAM') or {}).get('Config') or [])
              if isinstance(c, dict)]
    return 'present', {'name': name, 'subnets': [s for s, _ in pairs if s], 'gateways': [g for _, g in pairs if g]}


def _remedy(provider, name, exists, address):
    steps = []
    if not exists:
        steps.append('%s network create %s --subnet %s' % (provider, name, PODMAN_KIND_SUBNET))
    steps.append('%s run -d --name %s --network %s --restart always %s   (keeps the bridge up while no kind node runs)'
                 % (provider, KEEPER, name, KEEPER_IMAGE))
    steps.append('restart the local model service so it listens on %s again (it waits for the address; %s)'
                 % (address, SERVICE_DOCS))
    steps.append('rerun the same command')
    return steps


def bridge_down(url, provider, run, present=None):
    """None when the upstream is not on the local kind bridge or its address
    is up; otherwise the model-bridge-network-down report. Only an address
    that is the kind network's gateway (or, with no kind network at all, an
    address in podman's default kind subnet) is reported: any other private
    address is a remote service the probe checks as usual."""
    address = upstream_address(url)
    if address is None or address.is_loopback or (present or address_present)(address) or not provider:
        return None
    state, network = kind_network(run, provider)
    name = network_name(provider)
    if state == 'present' and str(address) in network['gateways']:
        detail = ('the container network %s exists but no local interface holds its gateway %s: with podman the '
                  'bridge exists only while a container is attached (for example after the previous kind nodes '
                  'stopped), so the local model service cannot listen there' % (name, address))
        exists = True
    elif state == 'absent' and address in ipaddress.ip_network(PODMAN_KIND_SUBNET):
        detail = ('the container network %s does not exist, so no local interface holds %s and the local model '
                  'service cannot listen there' % (name, address))
        exists = False
    else:
        return None
    return {'reason': DOWN, 'address': str(address), 'network': name, 'networkExists': exists, 'detail': detail,
            'remedy': _remedy(provider, name, exists, address)}


def describe_down(report):
    return ('Model upstream unavailable (' + DOWN + '): ' + report['detail'] + '. Remedy: '
            + '; '.join('%d. %s' % (n, step) for n, step in enumerate(report['remedy'], 1)) + ' (' + DOCS + ')')


def require_bridge(url, provider, run, present=None):
    """Raise ValueError naming model-bridge-network-down when it applies."""
    report = bridge_down(url, provider, run, present)
    if report is not None:
        raise ValueError(describe_down(report))


def is_bridge(url, present=None):
    """Whether the upstream listens on an address this host holds: the local
    bridge service, whose client allowlist decides which nodes it admits."""
    address = upstream_address(url)
    return address is not None and not address.is_loopback and (present or address_present)(address)


# Node admission ------------------------------------------------------------


def _models_url(url):
    parts = urlsplit(url)
    return '%s://%s/v1/models' % (parts.scheme, parts.netloc)


def node_status(run, provider, node, url, credential=None):
    """GET /v1/models from inside a kind node, so the request leaves from the
    node address the gateways' traffic is translated to. Returns the HTTP
    status as an int, 0 for a connection failure, or None when the node
    cannot run the check. A credential goes on standard input, never on a
    command line."""
    argv = [provider, 'exec'] + (['-i'] if credential else []) + [
        node, 'curl', '-sS', '-o', '/dev/null', '-w', '%{http_code}', '--max-time', str(NODE_CHECK_SECONDS)]
    if credential:
        argv += ['-H', '@-']
    argv.append(_models_url(url))
    try:
        result = run(argv, capture_output=True, check=False, timeout=NODE_CHECK_SECONDS + 20,
                     input=('Authorization: Bearer ' + credential + '\n') if credential else None)
    except (OSError, subprocess.SubprocessError):
        return None
    code = (result.stdout or '').strip()[-3:]
    if result.returncode in (126, 127) or not code.isdigit():
        return None
    return int(code)


def admission(run, provider, addresses, url, credential=None):
    """{node: status} for every node with an address."""
    return {node: node_status(run, provider, node, url, credential) for node in sorted(addresses) if addresses[node]}


def wait_for_admission(run, provider, addresses, url, credential=None, seconds=CLIENT_WAIT_SECONDS,
                       sleep=time.sleep, clock=time.monotonic, stream=None, config=None, config_changed=False):
    """Block before the rollout until the bridge admits every node (HTTP 200
    from each), or raise ValueError naming model-bridge-client-denied at the
    deadline. Only HTTP 401/403 blocks: a node that cannot run the check or
    another answer is reported and left to the rollout's own diagnostics."""
    stream = stream or sys.stderr
    deadline = clock() + seconds
    announced = False
    # The installer just added the nodes to allowedClients: a service with
    # hot reload admits them within seconds, so a denial that outlasts the
    # grace means an older service that must be restarted (#1140).
    grace_deadline = clock() + RELOAD_GRACE_SECONDS if config_changed else None
    while True:
        statuses = admission(run, provider, addresses, url, credential)
        denied = sorted(n for n, s in statuses.items() if s in (401, 403))
        if not denied:
            result = 'admitted' if statuses and all(s == 200 for s in statuses.values()) else 'unverified'
            return {'result': result, 'nodes': {n: addresses[n] for n in statuses}, 'statuses': statuses}
        listed = ', '.join('%s (%s)' % (addresses[n], n) for n in denied)
        if not announced:
            announced = True
            where = ('in ' + str(config)) if config else 'in its configuration'
            print('ACTION REQUIRED before the rollout: the local model service at %s denies the kind node addresses '
                  '%s (HTTP %s). Add them to "allowedClients" %s and restart the service (or rerun with '
                  '--bridge-config PATH to let the installer add them); waiting up to %d s and checking every %d s...'
                  % (_models_url(url).rsplit('/v1/', 1)[0], listed, statuses[denied[0]], where,
                     RELOAD_GRACE_SECONDS if config_changed else seconds, CLIENT_POLL_SECONDS),
                  file=stream, flush=True)
        if grace_deadline is not None and clock() >= grace_deadline:
            raise ValueError('Model upstream denies the kind nodes (' + DENIED + '): the local model service at '
                             + url + ' still answered HTTP %s to %s %d s after the installer added them to "allowedClients". '
                             'Either the service predates hot reload and must be restarted (for example: systemctl '
                             'restart ai-sdlc-local-maas), or it rejects the model credential (a wrong token also '
                             'answers HTTP 401): check both, then rerun the installer. Nothing was rolled out (%s)'
                             % (statuses[denied[0]], listed, RELOAD_GRACE_SECONDS, DOCS))
        if clock() >= deadline:
            raise ValueError('Model upstream denies the kind nodes (' + DENIED + '): the local model service at '
                             + url + ' answered HTTP %s to %s. Add these addresses to "allowedClients" in the service '
                             'configuration and restart it, or rerun with --bridge-config PATH (a file you own) so the '
                             'installer adds them; nothing was rolled out (%s)' % (statuses[denied[0]], listed, DOCS))
        sleep(CLIENT_POLL_SECONDS)


# Opt-in configuration update ------------------------------------------------


def update_allowed_clients(path, addresses, url):
    """_update_allowed_clients under an exclusive lock on a stable sibling
    lock file (never the configuration itself, whose inode the atomic replace
    changes), so two installers updating the same file never lose an address."""
    import fcntl
    path = Path(path).expanduser().absolute()
    try:
        lock = os.open(path.parent / ('.' + path.name + '.lock'), os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    except OSError:
        raise ValueError('Cannot lock --bridge-config %s (its directory must be writable by you)' % path) from None
    try:
        fcntl.flock(lock, fcntl.LOCK_EX)
        return _update_allowed_clients(path, addresses, url)
    finally:
        os.close(lock)


def _update_allowed_clients(path, addresses, url):
    """Add the node addresses to the "allowedClients" list of the local model
    service configuration at path. Refuses a link, a file another user owns,
    or a service that does not listen on the upstream's address and port. A
    configuration without an allowlist (token only) is left unchanged. The
    file is replaced atomically with its mode kept; every other key is
    preserved and never printed. Returns {'path', 'changed', 'added',
    'mode'}."""
    path = Path(path).expanduser().absolute()
    try:
        info = os.lstat(path)
    except OSError:
        raise ValueError('--bridge-config %s is not readable' % path) from None
    if not stat.S_ISREG(info.st_mode):
        raise ValueError('--bridge-config %s must be a regular file, not a link' % path)
    if info.st_uid != os.geteuid():
        raise ValueError('--bridge-config %s is owned by another user; the installer changes only a service '
                         'configuration you own' % path)
    try:
        # Open without following a link and check it is the file inspected
        # above, so a swap between the check and the read is refused.
        handle = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    except OSError:
        raise ValueError('--bridge-config %s must be a regular file, not a link' % path) from None
    try:
        opened = os.fstat(handle)
        if (opened.st_ino, opened.st_dev) != (info.st_ino, info.st_dev) or not stat.S_ISREG(opened.st_mode):
            raise ValueError('--bridge-config %s changed while it was read; rerun' % path)
        with os.fdopen(handle, 'rb', closefd=False) as stream:
            raw = stream.read(1024 * 1024 + 1)
    finally:
        os.close(handle)
    try:
        if len(raw) > 1024 * 1024:
            raise ValueError('too large')
        document = json.loads(raw.decode('utf-8'))
    except (UnicodeDecodeError, ValueError) as error:
        # Never echo the content: the file references the service token.
        raise ValueError('Cannot read --bridge-config %s as JSON (%s)' % (path, type(error).__name__)) from None
    parts = urlsplit(url)
    port = document.get('port', 18090) if isinstance(document, dict) else None
    if type(port) is not int:
        raise ValueError('--bridge-config %s: port must be an integer' % path)
    if not isinstance(document, dict) or str(document.get('address')) != parts.hostname or port != parts.port:
        raise ValueError('--bridge-config %s does not configure the model upstream %s (its address and port differ)'
                         % (path, url))
    current = document.get('allowedClients')
    if current is None or current == []:
        # No allowlist: the service admits by token (an empty list means none).
        return {'path': str(path), 'changed': False, 'added': [], 'mode': 'token'}
    if not isinstance(current, list):
        raise ValueError('--bridge-config %s: allowedClients must be a list' % path)
    wanted = [str(ipaddress.ip_address(a)) for a in addresses if a]
    added = [a for a in dict.fromkeys(wanted) if a not in current]
    if added:
        document['allowedClients'] = list(current) + added
        fd, temporary = tempfile.mkstemp(prefix='.' + path.name + '.', dir=path.parent)
        try:
            with os.fdopen(fd, 'w') as handle:
                json.dump(document, handle, indent=2)
                handle.write('\n')
                handle.flush()
                os.fchmod(handle.fileno(), stat.S_IMODE(info.st_mode))
                os.fsync(handle.fileno())
            os.replace(temporary, path)
        finally:
            if os.path.exists(temporary):
                os.unlink(temporary)
    return {'path': str(path), 'changed': bool(added), 'added': added, 'mode': 'allowlist'}


def reconcile_clients(run, provider, addresses, url, credential=None, config=None, needs_credential=False,
                      wait=None, present=None, stream=None):
    """After the cluster exists and before the chart: None when the upstream
    is not the local bridge; otherwise the public report of the optional
    allowlist update and the node admission check. An upstream that needs a
    credential the operator did not pass (it exists only in the cluster
    Secret, which the installer never reads) is not checked from the nodes:
    every request would be denied for want of the token."""
    if not is_bridge(url, present):
        return None
    stream = stream or sys.stderr
    report = {'url': url}
    if config is not None:
        update = update_allowed_clients(config, addresses.values(), url)
        report['config'] = update
        if update['changed']:
            print('Added the kind node addresses %s to allowedClients in %s. The local model service reloads its '
                  'allowlist when the file changes; an older service needs a restart (for example systemctl restart '
                  'ai-sdlc-local-maas).' % (', '.join(update['added']), update['path']), file=stream, flush=True)
    if needs_credential and credential is None:
        report.update(result='unverified', reason='model-upstream-credential-unavailable')
        return report
    report.update((wait or wait_for_admission)(run, provider, addresses, url, credential, stream=stream, config=config,
                                               config_changed=update['changed'] if config is not None else False))
    return report
