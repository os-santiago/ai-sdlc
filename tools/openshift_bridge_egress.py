"""Keep the remote model bridge's allowlist in step with the cluster egress (#1191).

Opt-in with the modelBridge block of the OpenShift beta configuration
(spec/openshift-beta.schema.json), for a model upstream served by the remote
model bridge kit on the installer host itself
(docs/operations/remote-model-bridge.md): Caddy (unit ai-sdlc-remote-caddy)
admits only the addresses in CLUSTER_EGRESS of its environment file, and a
cluster egress that changes (a new cluster, a node replaced, a cluster
restart) otherwise turns into 403 answers and crash-looping gateways.

./install.sh openshift up, with the block:

1. before any change (prepare): the environment file is readable and
   writable, the unit is loaded, the model upstream is HTTPS, and, with
   admitInstallerHost, the installer host's public address is read from
   egressEchoURL (./install.sh local probes the upstream from this host);
2. after the operators, before the installer, as the configured (admin)
   identity (admit): one short-lived pod per schedulable node, pinned with
   nodeName in a temporary namespace up owns (ai-sdlc-egress-probe-<run id>), reads
   the node's public egress address from egressEchoURL. Every node must
   answer: a partial measurement never becomes the allowlist. CLUSTER_EGRESS
   becomes exactly the measured addresses, additionalCIDRs and (while up
   installs) the installer host; the file is rewritten atomically only when
   that set changed (other lines, mode and owner kept, the previous file
   kept as a backup), the unit restarted and waited for, and the same pods
   then check from every node that GET <upstream>/v1/models answers 401
   (admitted, token required), never 403;
3. after a successful installer run (release): the installer host address is
   removed again when only the installation needed it (releaseInstallerHost),
   and the 401 check repeated.

status measures the same way (the temporary namespace is created and deleted;
the environment file is only read) and reports model-bridge-egress-drift with
the observed and allowed addresses. No credential is read, sent or printed:
the check expects 401 precisely because it sends none, and only the
CLUSTER_EGRESS line of the environment file is interpreted.
"""
import collections
import contextlib
import datetime
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import stat
import subprocess
import tempfile
import time
from urllib.parse import urlsplit

import install
import install_model_probe

MODE = 'local-caddy'
DEFAULTS = {'envFile': '/etc/ai-sdlc-remote-caddy/caddy.env', 'service': 'ai-sdlc-remote-caddy',
            'admitInstallerHost': True, 'releaseInstallerHost': True, 'additionalCIDRs': [],
            'egressEchoURL': 'https://api.ipify.org',
            'probeImage': 'registry.access.redhat.com/ubi9/ubi-minimal', 'probeSeconds': 180}
FIELDS = ('mode',) + tuple(DEFAULTS)
VARIABLE = 'CLUSTER_EGRESS'
# One namespace per probe session (prefix + run id), so a concurrent up and
# status never delete each other's pods; leftovers of an interrupted session
# (owned, older than STALE_SECONDS) are removed by the next one.
NAMESPACE = 'ai-sdlc-egress-probe'
PROBE_LABEL = 'ai-sdlc.io/egress-probe'
STALE_SECONDS = 3600
PENDING_SUFFIX = '.ai-sdlc-up.pending'
RUN_LABEL = 'ai-sdlc.io/egress-probe-run'
NODE_ANNOTATION = 'ai-sdlc.io/egress-probe-node'
REQUIRED_SCC_ANNOTATION = 'openshift.io/required-scc'
REQUIRED_SCC = 'restricted-v2'
BACKUP_SUFFIX = '.ai-sdlc-up.bak'
DRIFT = 'model-bridge-egress-drift'
INCOMPLETE = 'model-bridge-egress-incomplete'
REFUSED = 'model-bridge-egress-refused'
ADMITTED_CODE = '401'
CURL_SECONDS = 15
SERVICE_SECONDS = 60
VERIFY_ATTEMPTS = 3
POLL_SECONDS = 5
MAX_ADDITIONAL = 32
MAX_ENV_BYTES = 65536
EGRESS_IP = 'egressips.k8s.ovn.org'
DOCS = 'docs/operations/remote-model-bridge.md#7-restrict-to-the-clusters-egress-addresses'

_UNIT = re.compile(r'[A-Za-z0-9_][A-Za-z0-9:_.@-]{0,250}')
_IMAGE = re.compile(r'[a-z0-9][a-z0-9._/:@-]{0,511}')
_ECHO = re.compile(r'https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?')
_CIDR = re.compile(r'[0-9a-fA-F:.]+/[0-9]{1,3}')
# The pod's script: the URLs arrive as positional arguments, never spliced
# into the script. Line 1: the egress address; line 2: the HTTP status of
# GET /v1/models without any credential (000 when unreachable).
PROBE_SCRIPT = ('a=$(curl -q -sS --proto =https --max-time %d "$1" 2>/dev/null) || a=; printf "%%s\\n" "$a"; '
                'c=$(curl -q -sS --proto =https --max-time %d -o /dev/null -w "%%{http_code}" "$2" 2>/dev/null) || :; '
                'printf "%%s\\n" "${c:-000}"' % (CURL_SECONDS, CURL_SECONDS))


# --- configuration ------------------------------------------------------------

def settings(config):
    """The modelBridge block with its defaults, or None when not configured."""
    block = config.get('modelBridge')
    return None if block is None else dict(DEFAULTS, **block)


def validate(config):
    """The block's structure and cross-field rules (the loader's half of the
    schema). The upstream document itself is checked by prepare."""
    if 'modelBridge' not in config:
        return
    block = config['modelBridge']
    if not isinstance(block, dict):
        raise ValueError('modelBridge must be an object')
    unknown = sorted(set(block) - set(FIELDS))
    if unknown or 'mode' not in block:
        raise ValueError('modelBridge: ' + ('unknown field ' + unknown[0] if unknown else 'mode is required'))
    if block['mode'] != MODE:
        raise ValueError('modelBridge.mode must be ' + MODE)
    for key in ('admitInstallerHost', 'releaseInstallerHost'):
        if type(block.get(key, True)) is not bool:
            raise ValueError('modelBridge.' + key + ' must be true or false')
    checks = (('envFile', lambda v: v.startswith('/') and '\n' not in v and len(v) <= 4096),
              ('service', lambda v: _UNIT.fullmatch(v)), ('egressEchoURL', lambda v: _ECHO.fullmatch(v) and len(v) <= 512),
              ('probeImage', lambda v: _IMAGE.fullmatch(v)))
    for key, valid in checks:
        if key in block and not (isinstance(block[key], str) and valid(block[key])):
            raise ValueError('modelBridge.' + key + ' is invalid')
    seconds = block.get('probeSeconds', DEFAULTS['probeSeconds'])
    if type(seconds) is not int or not 30 <= seconds <= 900:
        raise ValueError('modelBridge.probeSeconds must be an integer from 30 to 900')
    extra = block.get('additionalCIDRs', [])
    if not isinstance(extra, list) or len(extra) > MAX_ADDITIONAL:
        raise ValueError('modelBridge.additionalCIDRs must list at most %d networks' % MAX_ADDITIONAL)
    for cidr in extra:
        if not (isinstance(cidr, str) and _CIDR.fullmatch(cidr)):
            raise ValueError('modelBridge.additionalCIDRs entry is not a network: ' + str(cidr)[:64])
        try:
            ipaddress.ip_network(cidr, strict=True)
        except ValueError:
            raise ValueError('modelBridge.additionalCIDRs entry is not a network: ' + cidr) from None
    if len(set(extra)) != len(extra):
        raise ValueError('modelBridge.additionalCIDRs must not repeat an entry')
    if not config['install'].get('modelUpstream'):
        raise ValueError('modelBridge requires install.modelUpstream (the bridge\'s HTTPS endpoint)')


def models_url(path):
    """GET /v1/models of the configured upstream (install.modelUpstream),
    validated like the installer's. The document names at most a Secret;
    no credential file is opened."""
    import model_upstream_runtime_upgrade as upstreams
    with Path(path).open('rb') as source:
        raw = source.read(4097)
    if len(raw) > 4096:
        raise ValueError('Model upstream document exceeds 4 KiB')
    try:
        document = json.loads(raw)
    except (UnicodeError, ValueError):
        raise ValueError('Invalid model upstream JSON') from None
    upstream = upstreams.validate_upstream(document)
    parts = urlsplit(upstream['url'])
    if parts.scheme != 'https':
        raise ValueError('modelBridge requires an HTTPS model upstream (the bridge\'s Caddy front end); '
                         'install.modelUpstream names a plain HTTP endpoint')
    return 'https://' + parts.netloc + '/v1/models'


def plan_steps(config, when):
    """--plan: the bridge steps before the installer ('before') or after it ('after')."""
    bridge = settings(config)
    if bridge is None:
        return []
    if when == 'after':
        if not (bridge['admitInstallerHost'] and bridge['releaseInstallerHost']):
            return []
        return [{'step': 'model-bridge-release-host', 'identity': 'admin',
                 'run': 'after a successful installer run: remove the installer host address from ' + VARIABLE
                        + ' unless a node or additionalCIDRs needs it, restart ' + bridge['service']
                        + ', then repeat the 401 check from every node',
                 'note': 'a failed up keeps the host admitted; the next successful up removes it'}]
    return [{'step': 'model-bridge-egress', 'identity': 'admin',
             'preflight': 'before any change: ' + bridge['envFile'] + ' readable and writable (root), unit '
                          + bridge['service'] + ' loaded, install.modelUpstream HTTPS'
                          + (', the installer host\'s public address from ' + bridge['egressEchoURL']
                             if bridge['admitInstallerHost'] else ''),
             'measure': {'namespace': NAMESPACE + '-RUN_ID', 'note': 'one per probe session (labelled '
                         'ai-sdlc.io/openshift-up), deleted afterwards; owned leftovers older than %d s are removed'
                         % STALE_SECONDS, 'pods': 'one per schedulable node (nodeName; restricted-v2: non-root, '
                         'no fixed UID, every capability dropped, RuntimeDefault seccomp, read-only root)',
                         'image': bridge['probeImage'], 'echo': bridge['egressEchoURL'],
                         'timeoutSeconds': bridge['probeSeconds'],
                         'refusedWhen': 'any node gives no address (a partial measurement never becomes the '
                                        'allowlist), or an EgressIP exists (measure its addresses instead)'},
             'allowlist': {'file': bridge['envFile'], 'variable': VARIABLE,
                           'value': 'the measured node addresses (/32), additionalCIDRs'
                                    + (' and the installer host (while up installs)' if bridge['admitInstallerHost'] else ''),
                           'rewriteWhen': 'the set differs (atomic; other lines, mode and owner kept; previous file '
                                          'kept as ' + bridge['envFile'] + BACKUP_SUFFIX + ')',
                           'then': 'systemctl restart ' + bridge['service'] + ', waited until active'},
             'verify': 'from every node, GET MODEL_UPSTREAM/v1/models with no credential answers 401 (403: refused)',
             'drift': DRIFT + ' is reported (observed against allowed) before it is corrected'}]


# --- host side ----------------------------------------------------------------

class Host:
    """The installer host: systemctl and the public echo endpoint."""

    def __init__(self, run=install.run, opener=None, sleep=time.sleep, clock=time.monotonic):
        self.run, self.opener, self.sleep, self.clock = run, opener, sleep, clock

    def public_address(self, url):
        opener = self.opener or install_model_probe._opener()
        try:
            with opener.open(url, timeout=CURL_SECONDS) as response:
                body = response.read(64)
        except OSError as error:
            raise ValueError('Cannot read the installer host\'s public address from ' + url + ': '
                             + install_model_probe.sanitize(str(error))) from None
        address = parse_address(body.decode('ascii', 'replace'))
        if address is None:
            raise ValueError('The echo endpoint ' + url + ' did not answer with one IP address')
        return address

    def loaded(self, service):
        result = self.run(['systemctl', 'show', '--property=LoadState', '--value', service],
                          capture_output=True, check=False)
        return result.returncode == 0 and (result.stdout or '').strip() == 'loaded'

    def restart(self, service, seconds=SERVICE_SECONDS):
        result = self.run(['systemctl', 'restart', service], capture_output=True, check=False)
        if result.returncode != 0:
            detail = (result.stderr or '').strip().splitlines()[-1:] or ['exit %d' % result.returncode]
            raise ValueError('systemctl restart ' + service + ' failed: ' + detail[0])
        deadline = self.clock() + seconds
        while True:
            state = (self.run(['systemctl', 'is-active', service], capture_output=True, check=False).stdout or '').strip()
            if state == 'active':
                return
            if state == 'failed' or self.clock() >= deadline:
                raise ValueError('Unit ' + service + ' is ' + (state or 'unknown') + ' after the restart (journalctl -u '
                                 + service + '); the previous environment file is kept beside it (*' + BACKUP_SUFFIX + ')')
            self.sleep(1)


def parse_address(text):
    """One IP literal (the echo answer), else None."""
    text = (text or '').strip()
    if not text or len(text) > 45:
        return None
    try:
        return str(ipaddress.ip_address(text))
    except ValueError:
        return None


def host_network(address):
    return str(ipaddress.ip_network(address))  # /32 or /128


# --- environment file -----------------------------------------------------------

_ASSIGNMENT = re.compile(r'^(\s*)' + VARIABLE + r'=(.*?)\s*$')


def read_env(path):
    """(text, the CLUSTER_EGRESS networks or None when the line is absent).
    Only that line is interpreted; the file is never printed."""
    with open(path, 'rb') as source:
        raw = source.read(MAX_ENV_BYTES + 1)
    if len(raw) > MAX_ENV_BYTES:
        raise ValueError('The model bridge environment file exceeds 64 KiB: ' + str(path))
    text = raw.decode('utf-8')
    value = None
    for line in text.splitlines():
        match = _ASSIGNMENT.match(line)
        if match:
            value = match.group(2)
    if value is None:
        return text, None
    value = value.strip()
    if len(value) >= 2 and value[0] == value[-1] and value[0] in '"\'':
        value = value[1:-1]
    networks = []
    for word in value.split():
        try:
            networks.append(str(ipaddress.ip_network(word, strict=False)))
        except ValueError:
            raise ValueError(VARIABLE + ' in ' + str(path) + ' holds an entry that is not a network') from None
    return text, networks


def render_env(text, networks):
    """text with CLUSTER_EGRESS set to networks (appended when absent);
    every other line, and the line ending, unchanged."""
    value = ' '.join(networks)
    lines = text.splitlines(keepends=True)
    replaced = False
    for i, line in enumerate(lines):
        body = line.rstrip('\r\n')
        match = _ASSIGNMENT.match(body)
        if match:
            old = match.group(2).strip()
            quote = old[0] if len(old) >= 2 and old[0] == old[-1] and old[0] in '"\'' else ''
            lines[i] = match.group(1) + VARIABLE + '=' + quote + value + quote + line[len(body):]
            replaced = True
    if not replaced:
        if lines and not lines[-1].endswith('\n'):
            lines[-1] += '\n'
        lines.append(VARIABLE + '=' + value + '\n')
    return ''.join(lines)


def _atomic_write(path, data, like):
    """Replace path with data through a temporary file in its directory,
    with the mode and owner of the stat result like."""
    directory, name = os.path.split(path)
    fd, temporary = tempfile.mkstemp(dir=directory, prefix='.' + name + '.')
    try:
        os.fchmod(fd, stat.S_IMODE(like.st_mode))
        if (like.st_uid, like.st_gid) != (os.geteuid(), os.getegid()):
            os.fchown(fd, like.st_uid, like.st_gid)
        with os.fdopen(fd, 'wb') as target:
            fd = None
            target.write(data)
            target.flush()
            os.fsync(target.fileno())
        os.replace(temporary, path)
    except BaseException:
        if fd is not None:
            os.close(fd)
        if os.path.exists(temporary):
            os.unlink(temporary)
        raise


def write_env(path, networks):
    """Set CLUSTER_EGRESS to networks when the set differs. Returns the backup
    path when the file changed, else None."""
    real = os.path.realpath(path)
    text, current = read_env(real)
    if current is not None and set(current) == set(networks):
        return None
    like = os.stat(real)
    backup = real + BACKUP_SUFFIX
    _atomic_write(backup, text.encode('utf-8'), like)
    _atomic_write(real, render_env(text, networks).encode('utf-8'), like)
    return backup


# --- cluster side ----------------------------------------------------------------

def schedulable_nodes(cluster):
    """Names of the nodes a gateway can run on: not cordoned, no NoSchedule
    or NoExecute taint (a NotReady node carries one)."""
    names = []
    for item in cluster.get('nodes'):
        spec = item.get('spec') or {}
        if spec.get('unschedulable'):
            continue
        if any(t.get('effect') in ('NoSchedule', 'NoExecute') for t in spec.get('taints') or []):
            continue
        names.append(item['metadata']['name'])
    return sorted(names)


def namespace_object(name, cluster_uid, cluster_name):
    import openshift_up
    return openshift_up._owned({'apiVersion': 'v1', 'kind': 'Namespace',
                                'metadata': {'name': name, 'labels': {PROBE_LABEL: 'true'}}}, cluster_uid, cluster_name)


def probe_pod(namespace, name, node, run_id, image, echo_url, models, seconds):
    """A short-lived pod pinned to node, admitted by restricted-v2 unchanged.
    The admin identity that creates it may use every SCC, and a higher
    priority one (anyuid) would run the image as root, which runAsNonRoot then
    refuses: openshift.io/required-scc selects restricted-v2 (OpenShift 4.14+)."""
    return {'apiVersion': 'v1', 'kind': 'Pod',
            'metadata': {'name': name, 'namespace': namespace, 'labels': {RUN_LABEL: run_id},
                         'annotations': {NODE_ANNOTATION: node, REQUIRED_SCC_ANNOTATION: REQUIRED_SCC}},
            'spec': {'nodeName': node, 'restartPolicy': 'Never', 'automountServiceAccountToken': False,
                     # The image pull counts against it, so it follows the round's window.
                     'activeDeadlineSeconds': seconds, 'terminationGracePeriodSeconds': 0,
                     'enableServiceLinks': False,
                     'securityContext': {'runAsNonRoot': True, 'seccompProfile': {'type': 'RuntimeDefault'}},
                     'containers': [{'name': 'probe', 'image': image, 'imagePullPolicy': 'IfNotPresent',
                                     'command': ['/bin/sh', '-c', PROBE_SCRIPT, 'egress-probe', echo_url, models],
                                     'resources': {'requests': {'cpu': '10m', 'memory': '16Mi'},
                                                   'limits': {'cpu': '100m', 'memory': '64Mi'}},
                                     'securityContext': {'allowPrivilegeEscalation': False, 'readOnlyRootFilesystem': True,
                                                         'runAsNonRoot': True, 'capabilities': {'drop': ['ALL']}}}]}}


def _age_seconds(item, now):
    try:
        created = datetime.datetime.strptime(item['metadata']['creationTimestamp'], '%Y-%m-%dT%H:%M:%SZ')
    except (KeyError, TypeError, ValueError):
        return 0
    return (now - created.replace(tzinfo=datetime.timezone.utc)).total_seconds()


def remove_stale_namespaces(cluster, cluster_uid, cluster_name, now=None):
    """Owned probe namespaces an interrupted session left behind; a recent one
    may belong to a concurrent up or status and is left alone."""
    import openshift_up
    now = now or datetime.datetime.now(datetime.timezone.utc)
    removed = []
    for item in cluster.get('namespaces', selector=PROBE_LABEL + '=true'):
        meta = item.get('metadata') or {}
        if (openshift_up.is_up_owned(item, cluster_uid, cluster_name) and not meta.get('deletionTimestamp')
                and _age_seconds(item, now) > STALE_SECONDS):
            cluster.delete('namespace', meta['name'])
            removed.append(meta['name'])
    return removed


def probe_round(cluster, probe, bridge, models, seconds):
    """One pod per node; {node: (address or None, http code or None)}. A pod
    that does not finish within seconds counts as unanswered."""
    run_id = secrets.token_hex(4)
    names = {}
    nodes = probe.nodes
    for index, node in enumerate(nodes):
        name = 'egress-probe-%s-%d' % (run_id, index)
        names[name] = node
        cluster.create(probe_pod(probe.namespace, name, node, run_id, bridge['probeImage'], bridge['egressEchoURL'], models, seconds))
    results = {node: (None, None) for node in nodes}
    finished = set()
    deadline = cluster.clock() + seconds
    while True:
        for item in cluster.get('pods', namespace=probe.namespace, selector=RUN_LABEL + '=' + run_id):
            name = item['metadata']['name']
            phase = (item.get('status') or {}).get('phase')
            if name in names and name not in finished and phase in ('Succeeded', 'Failed'):
                finished.add(name)
                if phase == 'Succeeded':
                    logs = cluster.run(cluster.kubectl + ['logs', '-n', probe.namespace, name], capture_output=True, check=False)
                    lines = (logs.stdout or '').splitlines() if logs.returncode == 0 else []
                    address = parse_address(lines[0]) if lines else None
                    code = lines[1].strip() if len(lines) > 1 and re.fullmatch(r'[0-9]{3}', lines[1].strip()) else None
                    results[names[name]] = (address, code)
        if len(finished) == len(names) or cluster.clock() >= deadline:
            break
        cluster.sleep(POLL_SECONDS)
    for name in names:
        cluster.delete('pod', name, probe.namespace)
    return results


def refuse_egress_ip(cluster):
    if cluster.get(EGRESS_IP):
        raise ValueError('The cluster has an EgressIP: the gateways may leave through its addresses, which a per-node '
                         'probe does not measure. Put the EgressIP addresses in ' + VARIABLE + ' (or additionalCIDRs) '
                         'and remove modelBridge, or drop the EgressIP (' + DOCS + ')')


Probe = collections.namedtuple('Probe', 'namespace nodes')


@contextlib.contextmanager
def probe_namespace(cluster, config, cluster_uid):
    """A Probe (its own temporary namespace, the schedulable nodes); the
    namespace is deleted on exit, whatever happened."""
    refuse_egress_ip(cluster)
    nodes = schedulable_nodes(cluster)
    if not nodes:
        raise ValueError('No schedulable node to measure the egress from')
    remove_stale_namespaces(cluster, cluster_uid, config['cluster'])
    name = NAMESPACE + '-' + secrets.token_hex(4)
    cluster.create(namespace_object(name, cluster_uid, config['cluster']))
    try:
        yield Probe(name, nodes)
    finally:
        cluster.delete('namespace', name)


def measure(cluster, config, probe, models, require_complete=True):
    """{node: (address, code)} for every node. With require_complete, a node
    without an address raises: a partial measurement never becomes the
    allowlist."""
    bridge = settings(config)
    results = probe_round(cluster, probe, bridge, models, bridge['probeSeconds'])
    missing = sorted(node for node, (address, _) in results.items() if address is None)
    if missing and require_complete:
        raise ValueError(INCOMPLETE + ': no egress address measured from ' + ', '.join(missing) + ' within %d s (image '
                         '%s, echo %s); the allowlist is left unchanged. Rerun up, or check the nodes\' egress to the '
                         'echo endpoint (%s)' % (bridge['probeSeconds'], bridge['probeImage'], bridge['egressEchoURL'], DOCS))
    return results


def normalized(networks):
    return {str(ipaddress.ip_network(n, strict=False)) for n in networks}


def covered(address, networks):
    ip = ipaddress.ip_address(address)
    return any(ip in ipaddress.ip_network(n) for n in networks)


def drift(observed, allowed, expected_extra=()):
    """observed: node addresses; allowed: the current CLUSTER_EGRESS networks
    (None: no line). missing: node addresses the allowlist does not cover
    (refused with 403); stale: allowlisted networks no node, additionalCIDRs
    nor the admitted installer host accounts for."""
    allowed = list(allowed or [])
    nodes = sorted(set(observed))
    missing = [a for a in nodes if not covered(a, allowed)]
    accounted = {host_network(a) for a in nodes} | normalized(expected_extra)
    stale = sorted(n for n in allowed if n not in accounted)
    result = {'observed': [host_network(a) for a in nodes], 'allowed': allowed}
    if missing or stale:
        result.update(reason=DRIFT, **({'missing': [host_network(a) for a in missing]} if missing else {}),
                      **({'stale': stale} if stale else {}))
    return result


def verify(cluster, config, probe, models, host):
    """Every node's GET /v1/models answers 401 (no credential sent); a few
    rounds absorb Caddy's restart. Returns {node: code}; raises otherwise."""
    for attempt in range(VERIFY_ATTEMPTS):
        results = measure(cluster, config, probe, models, require_complete=False)
        codes = {node: code or '000' for node, (_, code) in results.items()}
        if all(code == ADMITTED_CODE for code in codes.values()):
            return codes
        if attempt + 1 < VERIFY_ATTEMPTS:
            host.sleep(POLL_SECONDS)
    refused = sorted(node for node, code in codes.items() if code == '403')
    raise ValueError(REFUSED + ': GET ' + models + ' from the cluster did not answer 401 on every node ('
                     + ', '.join('%s %s' % (n, c) for n, c in sorted(codes.items())) + ')'
                     + ('; 403 means Caddy still refuses those nodes\' egress' if refused else '')
                     + '. The previous environment file is kept as ' + settings(config)['envFile'] + BACKUP_SUFFIX)


class Bridge:
    """One up's handling of the bridge allowlist (prepare, admit, release)."""

    def __init__(self, config, host):
        self.config, self.host, self.bridge = config, host, settings(config)
        self.models = models_url(config['install']['modelUpstream'])
        self.host_address = None
        self.nodes = []

    def preflight(self):
        path = self.bridge['envFile']
        real = os.path.realpath(path)
        if not os.path.isfile(real):
            raise ValueError('modelBridge.envFile does not exist: ' + path + ' (' + DOCS + ')')
        if not (os.access(real, os.R_OK | os.W_OK) and os.access(os.path.dirname(real), os.W_OK)):
            raise ValueError('modelBridge needs write access to ' + path + ' and its directory, and systemctl restart '
                             + self.bridge['service'] + ': run up as root, or remove modelBridge and update '
                             + VARIABLE + ' by hand (' + DOCS + ')')
        read_env(real)
        if shutil.which('systemctl') is None or not self.host.loaded(self.bridge['service']):
            raise ValueError('modelBridge.service ' + self.bridge['service'] + ' is not a loaded systemd unit on this host')
        if self.bridge['admitInstallerHost']:
            self.host_address = self.host.public_address(self.bridge['egressEchoURL'])
        return self

    def desired(self, with_host):
        networks = {host_network(a) for a in self.nodes} | normalized(self.bridge['additionalCIDRs'])
        if with_host and self.host_address:
            networks.add(host_network(self.host_address))
        return sorted(networks, key=lambda n: (ipaddress.ip_network(n).version, ipaddress.ip_network(n)))

    def apply(self, cluster, probe, networks):
        """Write the allowlist when its set differs and restart the unit. A
        marker beside the file records an activation in progress: a run
        interrupted between the write and the restart leaves it, and the next
        run restarts the unit although the file already holds the set."""
        real = os.path.realpath(self.bridge['envFile'])
        marker = real + PENDING_SUFFIX
        _, current = read_env(real)
        changed = current is None or set(current) != set(networks)
        pending = os.path.exists(marker)
        report = {'changed': changed, 'allowed': networks}
        if changed or pending:
            _atomic_write(marker, b'', os.stat(real))
            if changed:
                report['backup'] = write_env(real, networks)
            self.host.restart(self.bridge['service'])
            os.unlink(marker)
            report['restarted'] = self.bridge['service']
            if pending and not changed:
                report['pendingActivation'] = 'restarted: an earlier run wrote the file but did not finish the restart'
        report['verification'] = verify(cluster, self.config, probe, self.models, self.host)
        return report

    def measure_nodes(self, cluster, probe):
        results = measure(cluster, self.config, probe, self.models)
        self.nodes = sorted({address for address, _ in results.values()})
        return {node: address for node, (address, _) in sorted(results.items())}

    def admit(self, cluster, cluster_uid):
        """Measure every node, rewrite the allowlist when it differs, restart,
        and check 401 from every node."""
        with probe_namespace(cluster, self.config, cluster_uid) as probe:
            report = {'envFile': self.bridge['envFile'], 'service': self.bridge['service'], 'upstream': self.models,
                      'nodes': self.measure_nodes(cluster, probe)}
            _, current = read_env(os.path.realpath(self.bridge['envFile']))
            extra = set(self.bridge['additionalCIDRs']) | ({host_network(self.host_address)} if self.host_address else set())
            report['before'] = drift(self.nodes, current, extra)
            if self.host_address:
                report['installerHost'] = {'address': host_network(self.host_address), 'admitted': True}
            report.update(self.apply(cluster, probe, self.desired(with_host=True)))
        return report

    def release(self, cluster, cluster_uid):
        """After a successful installer run: measure again (a node may have
        moved to the installer host's address meanwhile), then drop that
        address unless a node or additionalCIDRs needs it."""
        if not (self.host_address and self.bridge['releaseInstallerHost']):
            return None
        address = host_network(self.host_address)
        with probe_namespace(cluster, self.config, cluster_uid) as probe:
            nodes = self.measure_nodes(cluster, probe)
            networks = self.desired(with_host=False)
            if address in networks:
                return {'nodes': nodes, 'installerHost': {'address': address, 'released': False,
                                                          'note': 'kept: a node or additionalCIDRs uses the same address'}}
            report = dict(nodes=nodes, **self.apply(cluster, probe, networks))
        report['installerHost'] = {'address': address, 'released': True}
        return report


def prepare(config, host=None):
    """None without modelBridge; otherwise the checked Bridge, before any change."""
    if settings(config) is None:
        return None
    return Bridge(config, host or Host()).preflight()


def status(cluster, config, cluster_uid, host=None):
    """Read-only on the host: the observed node egress against CLUSTER_EGRESS,
    and the 401 check from every node, with the problems that keep the
    installation from being ready."""
    bridge = settings(config)
    if bridge is None:
        return None
    report = {'envFile': bridge['envFile'], 'service': bridge['service'], 'problems': []}
    try:
        models = models_url(config['install']['modelUpstream'])
        _, current = read_env(os.path.realpath(bridge['envFile']))
        with probe_namespace(cluster, config, cluster_uid) as probe:
            results = measure(cluster, config, probe, models, require_complete=False)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        report['problems'].append(install_model_probe.sanitize(str(error), limit=400))
        return report
    nodes = {node: address for node, (address, _) in sorted(results.items())}
    report['nodes'] = nodes
    unanswered = sorted(node for node, address in nodes.items() if address is None)
    if unanswered:
        report['problems'].append(INCOMPLETE + ': no address from ' + ', '.join(unanswered))
    found = drift([a for a in nodes.values() if a], current, bridge['additionalCIDRs'])
    report.update(found)
    if found.get('missing'):
        report['problems'].append(DRIFT + ': the allowlist does not admit ' + ', '.join(found['missing'])
                                  + '; rerun up (modelBridge rewrites ' + VARIABLE + ')')
    report['verification'] = {node: code or '000' for node, (_, code) in sorted(results.items())}
    refused = sorted(n for n, c in report['verification'].items() if c != ADMITTED_CODE)
    if refused:
        report['problems'].append(REFUSED + ': GET /v1/models did not answer 401 from ' + ', '.join(refused))
    if found.get('stale') and not found.get('missing'):
        report['note'] = ('stale entries (no node uses them; an installer host admitted by an interrupted up, or '
                          'old node addresses): the next up removes them')
    return report
