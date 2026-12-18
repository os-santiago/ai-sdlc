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
   nodeName in a temporary namespace up owns (ai-sdlc-egress-probe-<run id>,
   used once its default ServiceAccount and SCC UID range exist; a pod refused
   by admission meanwhile is created again), reads the node's public egress
   address from egressEchoURL. Every node must answer: a partial measurement
   never becomes the allowlist. Under a lock beside the environment file,
   this cluster's entries in CLUSTER_EGRESS become the measured addresses,
   the last measured address of each cordoned, tainted or NotReady node,
   additionalCIDRs and (while up installs) the installer host. With
   allowlist: merge (the default) entries up did not add (another cluster's,
   an operator's) are kept, which a comment line of the file records per
   cluster; exact makes the value exactly this cluster's entries. The file is
   rewritten atomically only when it changes (other lines, mode, owner and
   SELinux label kept, the previous file kept as a backup), the unit
   restarted and waited for when the set changed, and the same pods then
   check from every node that GET <upstream>/v1/models answers 401
   (admitted, token required): 403 is refused, another code means the model
   service is unavailable;
3. after a successful installer run (release, best effort): the installer
   host address is removed again when up added it and nothing else needs it
   (releaseInstallerHost), and the 401 check repeated; a failure keeps the
   host admitted and becomes a warning, never a failed up.

./install.sh openshift bridge-sync (#1264) runs only step 2 for an
installation this workstation recorded, for example after a cluster restart
changed the node addresses: the installer host is admitted only when up
would keep it (admitInstallerHost without releaseInstallerHost), so the
allowlist ends as a successful up leaves it.

status measures the same way (not read-only on the cluster: the temporary
namespace and its pods are created and deleted as the configured admin; the
environment file is only read, before and after, and a change meanwhile is
measured again) and reports model-bridge-egress-drift with the observed and
allowed addresses. No credential is read, sent or printed:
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
# ubi9/ubi-minimal 9.9 (multi-architecture index; it ships /bin/sh and curl),
# pinned so every node runs the same reviewed image.
PROBE_IMAGE = ('registry.access.redhat.com/ubi9/ubi-minimal@sha256:'
               '969c614c9128a36df6652a1b2a4e8cd20f3bb8ee0e95b4a2942389d374e82d74')
DEFAULTS = {'envFile': '/etc/ai-sdlc-remote-caddy/caddy.env', 'service': 'ai-sdlc-remote-caddy',
            'admitInstallerHost': True, 'releaseInstallerHost': True, 'additionalCIDRs': [],
            'allowlist': 'merge', 'egressEchoURL': 'https://api.ipify.org',
            'probeImage': PROBE_IMAGE, 'probeSeconds': 180}
ALLOWLIST_MODES = ('merge', 'exact')
FIELDS = ('mode',) + tuple(DEFAULTS)
VARIABLE = 'CLUSTER_EGRESS'
# One namespace per probe session (prefix + run id), so a concurrent up and
# status never delete each other's pods; leftovers of an interrupted session
# (owned, older than STALE_SECONDS) are removed by the next one, and by down.
# STALE_SECONDS stays above the longest session (max_session_seconds), so an
# age-based cleanup never removes the namespace of a session still running.
NAMESPACE = 'ai-sdlc-egress-probe'
PROBE_LABEL = 'ai-sdlc.io/egress-probe'
STALE_SECONDS = 6 * 3600
PENDING_SUFFIX = '.ai-sdlc-up.pending'
RUN_LABEL = 'ai-sdlc.io/egress-probe-run'
NODE_ANNOTATION = 'ai-sdlc.io/egress-probe-node'
REQUIRED_SCC_ANNOTATION = 'openshift.io/required-scc'
REQUIRED_SCC = 'restricted-v2'
BACKUP_SUFFIX = '.ai-sdlc-up.bak'
LOCK_SUFFIX = '.ai-sdlc-up.lock'
# The comment line of the environment file that records, per cluster, the
# CLUSTER_EGRESS entries up added (and each node's last measured address).
# It sits in the same file as the allowlist, so both change in one atomic
# replace and can never disagree.
STATE_STEM = '# ai-sdlc-up managed CLUSTER_EGRESS '
STATE_PREFIX = STATE_STEM + 'entries (do not edit): '
# A comment that, ignoring whitespace, case and separators, still carries any
# distinctive part of the header is treated as a candidate managed-state
# header, so a damaged header is refused instead of being read as absent. Only
# the exact STATE_PREFIX is then accepted. An operator's own comment that just
# names CLUSTER_EGRESS stays an ordinary comment.
_ASSIGNMENT_LINE = re.compile(r'\s*(?:#\s*)?(?:export\s+)?[A-Za-z_][A-Za-z0-9_]*=')
_STATE_MARKER_WORDS = ('aisdlcup', 'managedclusteregress', 'clusteregressentries', 'donotedit')


def _is_state_marker(line):
    # No leading '#' requirement: a BOM or another invisible prefix must not
    # hide the header. Ordinary NAME=value assignments are never the header.
    if _ASSIGNMENT_LINE.match(line):
        return False
    folded = re.sub(r'[^0-9a-z]', '', line.casefold())
    return any(word in folded for word in _STATE_MARKER_WORDS)


UID_RANGE_ANNOTATION = 'openshift.io/sa.scc.uid-range'
DRIFT = 'model-bridge-egress-drift'
INCOMPLETE = 'model-bridge-egress-incomplete'
REFUSED = 'model-bridge-egress-refused'
UNAVAILABLE = 'model-bridge-upstream-unavailable'
RELEASE_INCOMPLETE = 'model-bridge-release-incomplete'
PROBE_CLEANUP = 'model-bridge-probe-cleanup-incomplete'
INCONSISTENT = 'model-bridge-egress-inconsistent'
ADMITTED_CODE = '401'
REFUSED_CODES = ('403',)
CURL_SECONDS = 15
SERVICE_SECONDS = 60
VERIFY_ATTEMPTS = 4
POLL_SECONDS = 5
# A fresh namespace gets its default ServiceAccount and its SCC UID range from
# controllers, moments after it is created; a pod created before then is
# refused by admission.
NAMESPACE_SECONDS = 60
NAMESPACE_POLL_SECONDS = 2
CREATE_ATTEMPTS = 5
CREATE_BACKOFF_SECONDS = 2
TRANSIENT_ADMISSION = ('serviceaccount "default" not found', 'error looking up service account',
                       'unable to validate against any security context constraint',
                       'no api token found for service account',
                       # API and admission webhooks still settling right after operator installs.
                       'failed calling webhook', 'internal error occurred',
                       'the server is currently unable to handle the request',
                       'etcdserver: request timed out', 'connection refused',
                       install.REFUSED)  # matched lower-cased
LOCK_SECONDS = 900
MAX_ADDITIONAL = 32
MAX_ENV_BYTES = 65536
MAX_PROBE_SECONDS = 900
STATUS_ATTEMPTS = 2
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
    if block.get('allowlist', 'merge') not in ALLOWLIST_MODES:
        raise ValueError('modelBridge.allowlist must be merge or exact')
    seconds = block.get('probeSeconds', DEFAULTS['probeSeconds'])
    if type(seconds) is not int or not 30 <= seconds <= MAX_PROBE_SECONDS:
        raise ValueError('modelBridge.probeSeconds must be an integer from 30 to %d' % MAX_PROBE_SECONDS)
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
                        + ' when up added it and no node, additionalCIDRs, other cluster or foreign entry needs it, '
                        'restart ' + bridge['service'] + ', then repeat the 401 check from every node',
                 'note': 'best effort: a failure here keeps the host admitted, is reported as ' + RELEASE_INCOMPLETE
                         + ' and does not fail up; a failed up keeps the host admitted; the next successful up removes it'}]
    return [{'step': 'model-bridge-egress', 'identity': 'admin',
             'preflight': 'before any change: ' + bridge['envFile'] + ' readable and writable (root), unit '
                          + bridge['service'] + ' loaded, install.modelUpstream HTTPS'
                          + (', the installer host\'s public address from ' + bridge['egressEchoURL']
                             if bridge['admitInstallerHost'] else ''),
             'measure': {'namespace': NAMESPACE + '-RUN_ID', 'note': 'one per probe session (labelled '
                         'ai-sdlc.io/openshift-up), deleted afterwards; owned leftovers older than %d s (above the '
                         'longest session, %d s) are removed' % (STALE_SECONDS, max_session_seconds()), 'pods': 'one per schedulable node (nodeName; restricted-v2: non-root, '
                         'no fixed UID, every capability dropped, RuntimeDefault seccomp, read-only root)',
                         'image': bridge['probeImage'], 'echo': bridge['egressEchoURL'],
                         'timeoutSeconds': bridge['probeSeconds'],
                         'timeoutCovers': 'each round from its first pod creation (retries included) to the last '
                                          'answer; deleting the pods afterwards is cleanup, outside it',
                         'refusedWhen': 'any node gives no address (a partial measurement never becomes the '
                                        'allowlist), or an EgressIP exists (measure its addresses instead)'},
             'allowlist': {'file': bridge['envFile'], 'variable': VARIABLE, 'mode': bridge['allowlist'],
                           'value': 'the measured node addresses (/32), additionalCIDRs'
                                    + (' and the installer host (while up installs)' if bridge['admitInstallerHost'] else '')
                                    + ('; entries up did not add (another cluster, an operator) are kept'
                                       if bridge['allowlist'] == 'merge' else '; every other entry is removed'),
                           'skippedNodes': 'cordoned, tainted or NotReady nodes keep their last measured address',
                           'rewriteWhen': 'the set differs (atomic, under a lock; other lines, mode, owner and SELinux '
                                          'label kept; previous file kept beside the resolved file as *'
                                          + BACKUP_SUFFIX + ')',
                           'then': 'systemctl restart ' + bridge['service'] + ', waited until active'},
             'verify': 'from every node, GET MODEL_UPSTREAM/v1/models with no credential answers 401 (403: '
                       + REFUSED + '; another code: ' + UNAVAILABLE + ')',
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
    Only that line (and up's own state comment) is interpreted; the file is
    never printed."""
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


def _network_list(value):
    if not isinstance(value, list):
        return []
    found = []
    for entry in value:
        try:
            found.append(str(ipaddress.ip_network(entry, strict=False)))
        except (TypeError, ValueError):
            continue
    return sorted(set(found))


def _host_network(value):
    """A node's kept address from the state comment, normalised; only a
    single-host network (/32 or /128) counts, anything else reads as absent."""
    networks = _network_list([value]) if isinstance(value, str) else []
    if len(networks) != 1:
        return None
    network = ipaddress.ip_network(networks[0])
    return networks[0] if network.num_addresses == 1 else None


def read_state(text):
    """{cluster uid: {'cluster', 'entries', 'nodes'}} from up's state comment.
    A missing or damaged line reads as empty: every entry then counts as one
    up did not add, which only ever keeps entries, never removes them."""
    owners = {}
    for line in text.splitlines():
        if not line.startswith(STATE_PREFIX):
            continue
        try:
            document = json.loads(line[len(STATE_PREFIX):])
        except ValueError:
            return {}
        if not isinstance(document, dict) or not isinstance(document.get('owners'), dict):
            return {}
        for uid, owner in document['owners'].items():
            if not (isinstance(uid, str) and isinstance(owner, dict)):
                continue
            nodes = owner.get('nodes') if isinstance(owner.get('nodes'), dict) else {}
            owners[uid] = {'cluster': str(owner.get('cluster', ''))[:253], 'entries': _network_list(owner.get('entries')),
                           'nodes': {str(n)[:253]: _host_network(a) for n, a in nodes.items() if _host_network(a)}}
    return owners


def _unique_fields(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError('duplicate field')
    return result


def managed_owners(text):
    """Mutation requires a complete ownership map. Never salvage a partial one."""
    lines = [line for line in text.splitlines() if _is_state_marker(line)]
    if not lines:
        return {}
    try:
        if len(lines) != 1 or not lines[0].startswith(STATE_PREFIX):
            raise ValueError
        doc = json.loads(lines[0][len(STATE_PREFIX):], object_pairs_hook=_unique_fields)
        if not isinstance(doc, dict) or not isinstance(doc.get('owners'), dict):
            raise ValueError
        version = doc.get('version')
        if type(version) is not int or version != 1:
            raise ValueError
        for uid, owner in doc['owners'].items():
            if not uid.strip() or not isinstance(owner, dict) or not isinstance(owner.get('cluster'), str):
                raise ValueError
            entries, nodes = owner.get('entries'), owner.get('nodes', {})
            if not isinstance(entries, list) or not isinstance(nodes, dict):
                raise ValueError
            for entry in entries:
                if not isinstance(entry, str):
                    raise ValueError
                ipaddress.ip_network(entry)
            if any(not _host_network(address) for address in nodes.values()):
                raise ValueError
        return doc['owners']
    except (ValueError, RecursionError):
        raise ValueError('The managed CLUSTER_EGRESS state is unreadable; repair it before retrying') from None


def prune_owner(config, uid, *, plan):
    """Retire only this UID, even in exact mode. Retry interrupted activation
    before the caller discards the local record needed to identify the owner."""
    bridge = settings(config)
    real = os.path.realpath(bridge['envFile'])
    marker = real + PENDING_SUFFIX
    with contextlib.nullcontext() if plan else env_lock(real):
        text, current = read_env(real)
        owners = managed_owners(text)
        mine = owners.pop(uid, None)
        removed = set()
        if mine is not None:
            if mine['cluster'] != config['cluster']:
                raise ValueError('Bridge owner name differs from the installer record; refusing')
            protected = normalized(bridge['additionalCIDRs'])
            for owner in owners.values():
                protected.update(normalized(owner['entries']))
            removed = normalized(mine['entries']).intersection(current or []) - protected
        restart = mine is not None or os.path.exists(marker)
        report = {'clusterUID': uid, 'removed': _sort_networks(removed), 'restart': restart}
        if plan or not restart:
            return report
        if mine is not None:
            rendered = render_env(text, [entry for entry in current or [] if entry not in removed], owners)
            check_size(rendered, real)
            _atomic_write(marker, b'', os.stat(real))
            write_env(real, text, rendered)
        Host().restart(bridge['service'])
        os.unlink(marker)
        return report


def _sort_networks(networks):
    return sorted(set(networks), key=lambda n: (ipaddress.ip_network(n).version, ipaddress.ip_network(n)))


def render_env(text, networks, owners=None):
    """text with CLUSTER_EGRESS set to networks (appended when absent) and,
    unless owners is None, up's state comment just above it (removed when no
    owner is left); every other line, and the line ending, unchanged."""
    value = ' '.join(networks)
    lines = [line for line in text.splitlines(keepends=True)
             if owners is None or not line.startswith(STATE_PREFIX)]
    state = None
    if owners:
        state = STATE_PREFIX + json.dumps({'version': 1, 'owners': owners}, sort_keys=True, separators=(',', ':'))
    replaced = False
    rendered = []
    for line in lines:
        body = line.rstrip('\r\n')
        match = _ASSIGNMENT.match(body)
        if match:
            old = match.group(2).strip()
            quote = old[0] if len(old) >= 2 and old[0] == old[-1] and old[0] in '"\'' else ''
            ending = line[len(body):] or '\n'
            if state is not None and not replaced:
                rendered.append(state + ending)
            line = match.group(1) + VARIABLE + '=' + quote + value + quote + line[len(body):]
            replaced = True
        rendered.append(line)
    if not replaced:
        if rendered and not rendered[-1].endswith('\n'):
            rendered[-1] += '\n'
        if state is not None:
            rendered.append(state + '\n')
        rendered.append(VARIABLE + '=' + value + '\n')
    return ''.join(rendered)


def plan_allowlist(current, owners, cluster_uid, cluster_name, desired, nodes, exact):
    """The new CLUSTER_EGRESS and state for this cluster's desired entries.

    merge (default): only the entries this cluster's up added earlier are
    replaced; another cluster's entries (recorded under its own uid) and
    foreign ones (an operator's, another consumer's) are kept. exact: the
    value becomes exactly desired and the other records are dropped.
    Returns (networks, owners, summary)."""
    current = set(current or [])
    owners = {uid: dict(owner) for uid, owner in owners.items()}
    previous = normalized(owners.get(cluster_uid, {}).get('entries', []))
    others = set()
    for uid, owner in owners.items():
        if uid != cluster_uid:
            # An entry removed by hand stays removed.
            others |= normalized(owner['entries']) & current
    foreign = current - previous - others
    desired = set(desired)
    if exact:
        final, mine, owners = desired, desired, {}
    else:
        # An entry already present before up needed it stays foreign, so a
        # later run never removes what up did not add.
        mine = desired - foreign
        final = desired | others | foreign
    owners[cluster_uid] = {'cluster': cluster_name, 'entries': _sort_networks(mine), 'nodes': dict(sorted(nodes.items()))}
    summary = {'mode': 'exact' if exact else 'merge'}
    if current - final:
        summary['removed'] = _sort_networks(current - final)
    if final - current:
        summary['added'] = _sort_networks(final - current)
    kept = (others | foreign) - desired
    if kept and not exact:
        summary['keptForeign'] = _sort_networks(kept)
    return _sort_networks(final), owners, summary


def _copy_label(source, target_fd):
    """Give the new file the SELinux label of the one it replaces, so a
    confined reader keeps access. Best effort: without SELinux (or without
    the permission to relabel) the new file keeps its directory's default
    label, which is what a file created there by hand gets as well."""
    try:
        os.setxattr(target_fd, 'security.selinux', os.getxattr(source, 'security.selinux'))
    except OSError:
        pass


def _fsync_directory(directory):
    fd = os.open(directory, os.O_RDONLY | getattr(os, 'O_DIRECTORY', 0))
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def _atomic_write(path, data, like, label_from=None):
    """Replace path with data through a temporary file in its directory,
    with the mode and owner of the stat result like and the SELinux label of
    label_from; the directory is synced so the rename survives a crash.
    A replace (rather than an in-place write) means a reader never sees a
    half-written file."""
    directory, name = os.path.split(path)
    fd, temporary = tempfile.mkstemp(dir=directory, prefix='.' + name + '.')
    try:
        os.fchmod(fd, stat.S_IMODE(like.st_mode))
        if (like.st_uid, like.st_gid) != (os.geteuid(), os.getegid()):
            os.fchown(fd, like.st_uid, like.st_gid)
        if label_from:
            _copy_label(label_from, fd)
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
    _fsync_directory(directory or '.')


def check_size(rendered, path):
    """read_env refuses a file above MAX_ENV_BYTES: refuse to write one."""
    if len(rendered.encode('utf-8')) > MAX_ENV_BYTES:
        raise ValueError('The model bridge environment file would exceed 64 KiB (%d bytes) with the new %s: %s is left '
                         'unchanged; shorten the file (comments, unused entries) and rerun' % (MAX_ENV_BYTES, VARIABLE, path))


def write_env(real, text, rendered):
    """Replace real (the resolved environment file) with rendered when it
    differs from text, keeping text as the backup beside it. Returns the
    backup path when the file changed, else None. A result above
    MAX_ENV_BYTES is refused before anything is written."""
    if rendered == text:
        return None
    check_size(rendered, real)
    like = os.stat(real)
    backup = real + BACKUP_SUFFIX
    _atomic_write(backup, text.encode('utf-8'), like, label_from=real)
    _atomic_write(real, rendered.encode('utf-8'), like, label_from=real)
    return backup


@contextlib.contextmanager
def env_lock(real, clock=time.monotonic, sleep=time.sleep, seconds=LOCK_SECONDS):
    """An exclusive lock on a stable sibling of the resolved environment file
    (never the file itself, whose inode the atomic replace changes), so two
    concurrent ups never lose each other's entries. Waits up to seconds."""
    import fcntl
    directory, name = os.path.split(real)
    path = os.path.join(directory, '.' + name + LOCK_SUFFIX)
    try:
        fd = os.open(path, os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    except OSError:
        raise ValueError('Cannot lock ' + path + ' (it must not be a link, and its directory must be writable)') from None
    try:
        deadline = clock() + seconds
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if clock() >= deadline:
                    raise ValueError('Another run holds ' + path + ' for more than %d s; rerun when it ends' % seconds) from None
                sleep(1)
        yield
    finally:
        os.close(fd)


# --- cluster side ----------------------------------------------------------------

def node_sets(cluster):
    """(schedulable, skipped): the nodes a gateway can run on (not cordoned,
    no NoSchedule or NoExecute taint, which a NotReady node carries), and the
    others, which a probe pod cannot be measured from now."""
    names, skipped = [], []
    for item in cluster.get('nodes'):
        spec = item.get('spec') or {}
        blocked = spec.get('unschedulable') or any(t.get('effect') in ('NoSchedule', 'NoExecute')
                                                   for t in spec.get('taints') or [])
        (skipped if blocked else names).append(item['metadata']['name'])
    return sorted(names), sorted(skipped)


def schedulable_nodes(cluster):
    return node_sets(cluster)[0]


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


# Slack per probe round beyond probeSeconds: the log reads and the pod
# deletions after the window (each one kubectl call).
ROUND_SLACK_SECONDS = 120


def max_session_seconds(probe_seconds=MAX_PROBE_SECONDS):
    """The longest a probe namespace can be in use (admit or release: the
    namespace wait, the measurement and every verification round, the lock,
    a restart and a restoring restart); STALE_SECONDS must stay above it."""
    rounds = 1 + VERIFY_ATTEMPTS
    return (NAMESPACE_SECONDS + rounds * (probe_seconds + ROUND_SLACK_SECONDS) + LOCK_SECONDS + 2 * SERVICE_SECONDS
            + sum(POLL_SECONDS * (attempt + 1) for attempt in range(VERIFY_ATTEMPTS - 1)))


def stale_namespaces(cluster, cluster_uid, cluster_name, now=None):
    """Owned probe namespaces an interrupted session left behind: older than
    STALE_SECONDS, which no running session reaches; a recent one may belong
    to a concurrent up or status and is left alone."""
    import openshift_up
    now = now or datetime.datetime.now(datetime.timezone.utc)
    found = []
    for item in cluster.get('namespaces', selector=PROBE_LABEL + '=true'):
        meta = item.get('metadata') or {}
        if (openshift_up.is_up_owned(item, cluster_uid, cluster_name) and not meta.get('deletionTimestamp')
                and _age_seconds(item, now) > STALE_SECONDS):
            found.append(meta['name'])
    return sorted(found)


def remove_stale_namespaces(cluster, cluster_uid, cluster_name, now=None):
    removed = stale_namespaces(cluster, cluster_uid, cluster_name, now)
    for name in removed:
        cluster.delete('namespace', name)
    return removed


def wait_namespace_ready(cluster, name, seconds=NAMESPACE_SECONDS):
    """Until the fresh namespace has its default ServiceAccount and its SCC
    UID range (both set by controllers just after creation): a pod created
    earlier is refused by admission."""
    deadline = cluster.clock() + seconds
    while True:
        namespace = cluster.get('namespace', name) or {}
        annotations = (namespace.get('metadata') or {}).get('annotations') or {}
        ranged = bool(annotations.get(UID_RANGE_ANNOTATION))
        account = ranged and cluster.get('serviceaccount', 'default', namespace=name) is not None
        if account:
            return
        if cluster.clock() >= deadline:
            raise ValueError('The probe namespace ' + name + ' has no ' + ('default ServiceAccount' if ranged else
                             UID_RANGE_ANNOTATION + ' annotation') + ' after %d s (the cluster\'s namespace controllers '
                             'are slow or down); rerun up (%s)' % (seconds, DOCS))
        cluster.sleep(NAMESPACE_POLL_SECONDS)


def create_pod(cluster, item, deadline=None):
    """kubectl create, retried with backoff while admission refuses the pod
    for a reason that clears by itself (a namespace still being set up), and
    never retried past deadline (the round's window)."""
    command = cluster.kubectl + ['create', '-f', '-']
    for attempt in range(CREATE_ATTEMPTS):
        # An unsent request's retry (Cluster.bounded_run) stays inside the round's window.
        pushed = deadline is not None and isinstance(getattr(cluster, 'deadlines', None), list)
        if pushed:
            cluster.deadlines.append(deadline)
        try:
            result = cluster.run(command, input=json.dumps(item, sort_keys=True), capture_output=True, check=False)
        finally:
            if pushed:
                cluster.deadlines.pop()
        error = (result.stderr or '').strip()
        if result.returncode == 0 or (attempt and 'AlreadyExists' in error):
            return
        transient = any(reason in error.lower() for reason in TRANSIENT_ADMISSION)
        backoff = CREATE_BACKOFF_SECONDS * 2 ** attempt
        late = deadline is not None and cluster.clock() + backoff >= deadline
        if not transient or attempt + 1 == CREATE_ATTEMPTS or late:
            detail = install_model_probe.sanitize(error.splitlines()[-1] if error else 'exit %d' % result.returncode)
            raise ValueError('Cannot create the probe pod ' + item['metadata']['name'] + ' in ' + item['metadata']['namespace']
                             + (' after %d attempts' % (attempt + 1) if transient else '') + ': ' + detail)
        cluster.sleep(backoff)


def probe_round(cluster, probe, bridge, models, seconds):
    """One pod per node; {node: (address or None, http code or None)}. The
    window of seconds starts before the first pod is created and covers the
    creations (with their retries), the image pulls and the answers: a node
    whose pod is not created or does not finish within it counts as
    unanswered. Deleting the pods afterwards is cleanup, outside the window."""
    run_id = secrets.token_hex(4)
    names = {}
    nodes = probe.nodes
    deadline = cluster.clock() + seconds
    for index, node in enumerate(nodes):
        remaining = int(deadline - cluster.clock())
        if remaining < 1:
            break
        name = 'egress-probe-%s-%d' % (run_id, index)
        names[name] = node
        create_pod(cluster, probe_pod(probe.namespace, name, node, run_id, bridge['probeImage'], bridge['egressEchoURL'],
                                      models, remaining), deadline)
    results = {node: (None, None) for node in nodes}
    finished = set()
    while names:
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


Probe = collections.namedtuple('Probe', 'namespace nodes skipped')


def cleanup_warning(name, error):
    return {'warning': PROBE_CLEANUP, 'namespace': name,
            'detail': install_model_probe.sanitize(str(error), limit=400),
            'remedy': 'the probe namespace ' + name + ' is left behind (its pods stop by their own deadline); the next '
                      'up or status removes it once older than %d s, and down removes it as well, or delete it by hand '
                      '(oc delete namespace %s)' % (STALE_SECONDS, name)}


@contextlib.contextmanager
def probe_namespace(cluster, config, cluster_uid, cleanup=None):
    """A Probe (its own temporary namespace, ready for pods; the schedulable
    nodes; the skipped ones); the namespace is deleted on exit, whatever
    happened. A failed deletion never hides the failure of the body; after a
    successful body it raises, unless cleanup (a list) is given, which then
    receives a cleanup_warning instead: the work itself is done."""
    refuse_egress_ip(cluster)
    nodes, skipped = node_sets(cluster)
    if not nodes:
        raise ValueError('No schedulable node to measure the egress from')
    remove_stale_namespaces(cluster, cluster_uid, config['cluster'])
    name = NAMESPACE + '-' + secrets.token_hex(4)
    cluster.create(namespace_object(name, cluster_uid, config['cluster']))
    try:
        wait_namespace_ready(cluster, name)
        yield Probe(name, nodes, skipped)
    except BaseException:
        try:
            cluster.delete('namespace', name)
        except Exception:
            pass  # the original failure is what matters; the stale cleanup removes the namespace later
        raise
    try:
        cluster.delete('namespace', name)
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        if cleanup is None:
            raise
        cleanup.append(cleanup_warning(name, error))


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


def removable_entries(owners, cluster_uid, current, exact):
    """What up may remove for this cluster, by plan_allowlist's own rule:
    None (everything not desired) in exact mode; otherwise the entries this
    cluster added that no other cluster's record still holds."""
    if exact:
        return None
    current = set(current or [])
    others = set()
    for uid, owner in owners.items():
        if uid != cluster_uid:
            others |= set(owner.get('entries', [])) & current
    return set(owners.get(cluster_uid, {}).get('entries', [])) - others


def drift(observed, allowed, expected_extra=(), removable=None):
    """observed: node addresses; allowed: the current CLUSTER_EGRESS networks
    (None: no line). missing: node addresses the allowlist does not cover
    (refused with 403); stale: allowlisted networks no node, additionalCIDRs,
    skipped node nor the admitted installer host accounts for, and that up
    would remove (removable: the entries up added; None: every entry, the
    exact mode); keptForeign: the other unaccounted entries, which up keeps."""
    allowed = list(allowed or [])
    nodes = sorted(set(observed))
    missing = [a for a in nodes if not covered(a, allowed)]
    accounted = {host_network(a) for a in nodes} | normalized(expected_extra)
    unaccounted = [n for n in allowed if n not in accounted]
    stale = sorted(n for n in unaccounted if removable is None or n in removable)
    foreign = sorted(n for n in unaccounted if n not in stale)
    result = {'observed': [host_network(a) for a in nodes], 'allowed': allowed}
    if foreign:
        result['keptForeign'] = foreign
    if missing or stale:
        result.update(reason=DRIFT, **({'missing': [host_network(a) for a in missing]} if missing else {}),
                      **({'stale': stale} if stale else {}))
    return result


def classify(codes):
    """(refused nodes, unavailable nodes) of {node: code}: 403 means Caddy
    refuses the address; any other code but 401 (000 unreachable, 502 the
    model service down behind Caddy) is not an allowlist matter."""
    refused = sorted(n for n, c in codes.items() if c in REFUSED_CODES)
    unavailable = sorted(n for n, c in codes.items() if c != ADMITTED_CODE and c not in REFUSED_CODES)
    return refused, unavailable


def unavailable_detail(codes, unavailable):
    """Why the nodes in unavailable did not answer 401: 000 is no HTTP answer
    at all (TLS, DNS or connection failure), so Caddy's admission could not
    be checked; any other code came from Caddy, which admitted the node, and
    points at the model service behind it."""
    silent = [n for n in unavailable if codes[n] == '000']
    answered = [n for n in unavailable if codes[n] != '000']
    parts = []
    if silent:
        parts.append('no HTTP answer from ' + ', '.join(silent) + ' (000: TLS, DNS or connection failure between the '
                     'nodes and the bridge), so whether Caddy admits them could not be checked')
    if answered:
        parts.append('Caddy admits ' + ', '.join(answered) + ' (no 403), but the model service behind it is not '
                     'answering (' + ', '.join(sorted({codes[n] for n in answered})) + ')')
    return '; '.join(parts)


def verify(cluster, config, probe, models, host):
    """Every node's GET /v1/models answers 401 (no credential sent); a few
    rounds, further apart each time, absorb Caddy's restart. Returns
    {node: code}; raises otherwise."""
    for attempt in range(VERIFY_ATTEMPTS):
        results = measure(cluster, config, probe, models, require_complete=False)
        codes = {node: code or '000' for node, (_, code) in results.items()}
        if all(code == ADMITTED_CODE for code in codes.values()):
            return codes
        if attempt + 1 < VERIFY_ATTEMPTS:
            host.sleep(POLL_SECONDS * (attempt + 1))
    refused, unavailable = classify(codes)
    listed = ', '.join('%s %s' % (n, c) for n, c in sorted(codes.items()))
    if refused:
        raise ValueError(REFUSED + ': GET ' + models + ' from the cluster did not answer 401 on every node (' + listed
                         + '); 403 means Caddy still refuses those nodes\' egress. The previous environment file is kept '
                         'beside it as *' + BACKUP_SUFFIX + ' (' + DOCS + ')')
    silent = all(codes[n] == '000' for n in unavailable)
    raise ValueError(UNAVAILABLE + ': GET ' + models + ' from the cluster did not answer 401 on every node (' + listed
                     + '): ' + unavailable_detail(codes, unavailable) + '. '
                     + ('Check that the nodes reach the bridge (its address, port 443 and certificate)' if silent else
                        'Check the bridge and the model service on this host') + ', then rerun up')


class Bridge:
    """One up's handling of the bridge allowlist (prepare, admit, release)."""

    def __init__(self, config, host):
        self.config, self.host, self.bridge = config, host, settings(config)
        self.models = models_url(config['install']['modelUpstream'])
        # The resolved file: the atomic replace writes the target of a link,
        # never the link; the backup, the pending marker and the lock sit
        # beside it.
        self.real = os.path.realpath(self.bridge['envFile'])
        self.exact = self.bridge['allowlist'] == 'exact'
        self.host_address = None
        self.nodes = {}
        self.restored = None

    def preflight(self, with_host=True):
        path, real = self.bridge['envFile'], self.real
        if not os.path.isfile(real):
            raise ValueError('modelBridge.envFile does not exist: ' + path + ' (' + DOCS + ')')
        if not (os.access(real, os.R_OK | os.W_OK) and os.access(os.path.dirname(real), os.W_OK)):
            raise ValueError('modelBridge needs write access to ' + path + ' and its directory, and systemctl restart '
                             + self.bridge['service'] + ': run up as root, or remove modelBridge and update '
                             + VARIABLE + ' by hand (' + DOCS + ')')
        self.owners = managed_owners(read_env(real)[0])
        if shutil.which('systemctl') is None or not self.host.loaded(self.bridge['service']):
            raise ValueError('modelBridge.service ' + self.bridge['service'] + ' is not a loaded systemd unit on this host')
        if with_host and self.bridge['admitInstallerHost']:
            self.host_address = self.host.public_address(self.bridge['egressEchoURL'])
        return self

    def _entries(self, owners, cluster_uid, skipped, with_host):
        """(desired networks, {node: network} to record, skipped-node report).
        A skipped node keeps the address recorded when it was last measured."""
        recorded = owners.get(cluster_uid, {}).get('nodes', {})
        nodes = {node: host_network(address) for node, address in self.nodes.items()}
        report = {}
        for node in skipped:
            if node in recorded:
                nodes[node] = _host_network(recorded[node])
                report[node] = {'kept': recorded[node], 'note': 'cordoned, tainted or NotReady: its last measured '
                                                                'address is kept until it can be measured again'}
            else:
                report[node] = {'kept': None, 'note': 'cordoned, tainted or NotReady and never measured: a gateway '
                                                      'scheduled there later may get 403; rerun up once it is schedulable'}
        desired = set(nodes.values()) | normalized(self.bridge['additionalCIDRs'])
        if with_host and self.host_address:
            desired.add(host_network(self.host_address))
        return desired, nodes, report

    def apply(self, cluster, cluster_uid, probe, with_host, always_verify=True, restore=False):
        """Under the lock: plan the allowlist, write the file when its text
        differs, restart the unit when the CLUSTER_EGRESS set changed, then
        check 401 from every node. A marker beside the file records an
        activation in progress: a run interrupted between the write and the
        restart leaves it, and the next run restarts the unit although the
        file already holds the set. With restore, a failure after the write
        puts the previous file back (best effort)."""
        marker = self.real + PENDING_SUFFIX
        with env_lock(self.real, self.host.clock, self.host.sleep):
            text, current = read_env(self.real)
            owners = managed_owners(text)
            if self.exact and owners.keys() - {cluster_uid}:
                raise ValueError('Exact allowlist would remove other owners; use merge or prune explicitly')
            desired, nodes, skipped = self._entries(owners, cluster_uid, probe.skipped, with_host)
            removable = removable_entries(owners, cluster_uid, current, self.exact)
            before = drift(self.nodes.values(), current, desired, removable)
            networks, owners, summary = plan_allowlist(current, owners, cluster_uid, self.config['cluster'], desired,
                                                       nodes, self.exact)
            rendered = render_env(text, networks, owners)
            changed = current is None or set(current) != set(networks)
            pending = os.path.exists(marker)
            report = {'before': before, 'changed': changed, 'allowed': networks, 'allowlist': summary}
            if skipped:
                report['skippedNodes'] = skipped
            self.desired_networks = desired
            self.restored = None
            if rendered != text:
                check_size(rendered, self.bridge['envFile'])  # before the marker, the backup or the file
            written = False
            try:
                if changed:
                    _atomic_write(marker, b'', os.stat(self.real))
                if rendered != text:
                    report['backup'] = write_env(self.real, text, rendered)
                    written = True
                if changed or pending:
                    self.host.restart(self.bridge['service'])
                    if os.path.exists(marker):
                        os.unlink(marker)
                    report['restarted'] = self.bridge['service']
                    if pending and not changed:
                        report['pendingActivation'] = 'restarted: an earlier run wrote the file but did not finish the restart'
                if always_verify or 'restarted' in report:
                    report['verification'] = verify(cluster, self.config, probe, self.models, self.host)
            except Exception:
                # A failure after the replace (the directory sync) still
                # leaves the new list on disk: what counts is the file.
                written = written or (rendered != text and self._holds(rendered))
                if restore and written:
                    self.restored = self._restore(text, marker)
                raise
        return report

    def _holds(self, rendered):
        try:
            return read_env(self.real)[0] == rendered
        except (OSError, ValueError):
            return False

    def _restore(self, text, marker):
        """Put text back as the environment file and restart (best effort).
        True when the previous file is back and the unit restarted with it,
        False when that could not be confirmed."""
        try:
            write_env(self.real, read_env(self.real)[0], text)
            _atomic_write(marker, b'', os.stat(self.real))
            self.host.restart(self.bridge['service'])
            os.unlink(marker)
            return True
        except (OSError, ValueError, subprocess.SubprocessError):
            return False

    def measure_nodes(self, cluster, probe):
        results = measure(cluster, self.config, probe, self.models)
        self.nodes = {node: address for node, (address, _) in sorted(results.items())}
        return dict(self.nodes)

    def admit(self, cluster, cluster_uid, with_host=True):
        """Measure every node, rewrite the allowlist when it differs, restart,
        and check 401 from every node. Without with_host (bridge-sync, #1264)
        the installer host is not admitted, and an entry up added for it is
        removed like any other entry this cluster no longer needs."""
        cleanup = []
        with probe_namespace(cluster, self.config, cluster_uid, cleanup) as probe:
            report = {'envFile': self.bridge['envFile'], 'service': self.bridge['service'], 'upstream': self.models,
                      'nodes': self.measure_nodes(cluster, probe)}
            if with_host and self.host_address:
                report['installerHost'] = {'address': host_network(self.host_address), 'admitted': True}
            report.update(self.apply(cluster, cluster_uid, probe, with_host=with_host))
        if cleanup:
            # The allowlist is in place: a namespace left behind does not stop up.
            report['probeCleanup'] = cleanup[0]
        return report

    def release(self, cluster, cluster_uid):
        """After a successful installer run, best effort: measure again (a
        node may have moved to the installer host's address meanwhile), then
        drop that address when up added it and nothing else needs it. A
        failure keeps the host admitted and becomes a warning, never a failed
        up: the installation itself is complete."""
        if not (self.host_address and self.bridge['releaseInstallerHost']):
            return None
        address = host_network(self.host_address)
        self.restored = None
        cleanup = []
        try:
            with probe_namespace(cluster, self.config, cluster_uid, cleanup) as probe:
                nodes = self.measure_nodes(cluster, probe)
                report = dict(nodes=nodes, **self.apply(cluster, cluster_uid, probe, with_host=False,
                                                        always_verify=False, restore=True))
        except Exception as error:  # best effort: the installation already succeeded
            fix = ('rerun ./install.sh openshift up to remove it, or remove ' + address + ' from ' + VARIABLE + ' in '
                   + self.bridge['envFile'] + ' and systemctl restart ' + self.bridge['service'])
            if self.restored is False:
                remedy = ('the installation is complete, but restoring the previous ' + VARIABLE + ' failed, so whether '
                          'the installer host and the nodes are still admitted is not confirmed: compare '
                          + self.bridge['envFile'] + ' with its *' + BACKUP_SUFFIX + ' copy, restore it if needed, '
                          'systemctl restart ' + self.bridge['service'] + ', then ./install.sh openshift status')
            else:
                remedy = 'the installation is complete and the installer host stays admitted; ' + fix
            result = {'warning': RELEASE_INCOMPLETE, 'installerHost': {'address': address, 'released': False},
                      'detail': install_model_probe.sanitize(str(error), limit=400), 'remedy': remedy}
            if self.restored is not None:
                result['restored'] = self.restored
            return result
        allowed = report['allowed']
        # Released means Caddy no longer admits the address: a wider network
        # (additionalCIDRs, a foreign entry) may still cover it.
        covering = [n for n in allowed if covered(self.host_address, [n])]
        released = not covering
        report['installerHost'] = {'address': address, 'released': released, 'entryRemoved': address not in allowed}
        if not released:
            if address in allowed:
                note = ('kept: a node or additionalCIDRs uses the same address' if address in self.desired_networks
                        else 'kept: up did not add it (another cluster or an operator did)')
            else:
                note = ('its own entry is removed, but ' + ', '.join(covering) + ' in ' + VARIABLE + ' still admits it')
            report['installerHost']['note'] = note
        if cleanup:
            # The release itself is done; the namespace left behind is reported apart.
            report.update(cleanup[0])
        return report


def prepare(config, host=None, with_host=True):
    """None without modelBridge; otherwise the checked Bridge, before any change.
    Without with_host (bridge-sync) the host's public address is not looked up."""
    if settings(config) is None:
        return None
    return Bridge(config, host or Host()).preflight(with_host)


def _activation(real):
    """What a concurrent up changes while status measures: the file's text
    and its pending-activation marker (a restart in progress)."""
    text, networks = read_env(real)
    return text, networks, os.path.exists(real + PENDING_SUFFIX)


def status(cluster, config, cluster_uid, host=None):
    """Read-only on the host (the environment file is only read): the
    observed node egress against CLUSTER_EGRESS, and the 401 check from every
    node, with the problems that keep the installation from being ready. On
    the cluster it is not read-only: like up, it creates a temporary probe
    namespace and one pod per node, then deletes them (and owned probe
    namespaces older than STALE_SECONDS). The file is read before and after
    the measurement; when a concurrent up changed it (or its activation)
    meanwhile, the measurement is repeated once, then reported as
    inconsistent rather than compared against the wrong list."""
    bridge = settings(config)
    if bridge is None:
        return None
    report = {'envFile': bridge['envFile'], 'service': bridge['service'], 'allowlist': bridge['allowlist'], 'problems': []}
    real = os.path.realpath(bridge['envFile'])
    cleanup = []
    try:
        models = models_url(config['install']['modelUpstream'])
        for attempt in range(STATUS_ATTEMPTS):
            before = _activation(real)
            with probe_namespace(cluster, config, cluster_uid, cleanup) as probe:
                results = measure(cluster, config, probe, models, require_complete=False)
                skipped = probe.skipped
            if _activation(real) == before:
                break
        else:
            report['problems'].append(INCONSISTENT + ': ' + bridge['envFile'] + ' (or the activation of its '
                                      + VARIABLE + ') changed while status measured, %d times; a concurrent up is '
                                      'probably rewriting it: rerun status once it ends' % STATUS_ATTEMPTS)
            return report
    except (OSError, ValueError, subprocess.SubprocessError) as error:
        report['problems'].append(install_model_probe.sanitize(str(error), limit=400))
        return report
    if cleanup:
        report['probeCleanup'] = cleanup[0]
    text, current, pending = before
    if pending:
        report['problems'].append(INCONSISTENT + ': an earlier up wrote ' + bridge['envFile'] + ' but did not finish '
                                  'restarting ' + bridge['service'] + ', so Caddy may still hold the previous '
                                  + VARIABLE + '; rerun up')
    owners = read_state(text)
    mine = owners.get(cluster_uid, {})
    recorded = mine.get('nodes', {})
    nodes = {node: address for node, (address, _) in sorted(results.items())}
    report['nodes'] = nodes
    if skipped:
        report['skippedNodes'] = {node: {'kept': recorded.get(node)} for node in skipped}
    unanswered = sorted(node for node, address in nodes.items() if address is None)
    if unanswered:
        report['problems'].append(INCOMPLETE + ': no address from ' + ', '.join(unanswered))
    extra = set(bridge['additionalCIDRs']) | {recorded[n] for n in skipped if n in recorded}
    removable = removable_entries(owners, cluster_uid, current, bridge['allowlist'] == 'exact')
    found = drift([a for a in nodes.values() if a], current, extra, removable)
    report.update(found)
    if found.get('missing'):
        report['problems'].append(DRIFT + ': the allowlist does not admit ' + ', '.join(found['missing'])
                                  + '; run ./install.sh openshift bridge-sync (or rerun up), which rewrites '
                                  + VARIABLE)
    report['verification'] = {node: code or '000' for node, (_, code) in sorted(results.items())}
    refused, unavailable = classify(report['verification'])
    if refused:
        report['problems'].append(REFUSED + ': GET /v1/models answered 403 from ' + ', '.join(refused))
    if unavailable:
        report['problems'].append(UNAVAILABLE + ': GET /v1/models did not answer 401 from '
                                  + ', '.join('%s (%s)' % (n, report['verification'][n]) for n in unavailable)
                                  + ': ' + unavailable_detail(report['verification'], unavailable))
    if found.get('stale') and not found.get('missing'):
        report['note'] = ('stale entries (no node uses them; an installer host admitted by an interrupted up, or '
                          'old node addresses): the next up removes them')
    return report
