#!/usr/bin/env python3
"""Install the inventory-driven remediation demo stack with one command (#1572).

Entry point: deploy/inventory-remediation/install.sh, which resolves the pinned kubectl
(`./install.sh tools`) and runs this module. Standard library only.

Components, applied in this order:

- lightwell-sim: the SIMULATED Lightwell advisory service (examples/integrations/lightwell-sim)
  through deploy/inventory-remediation/lightwell-sim/<platform>. One bearer token is generated
  here for Secret lightwell-sim-token and the trigger's remediation-trigger-lightwell; it goes to
  the API server on stdin and is never printed, logged or written to disk.
- ortelius: Ortelius v12 (deploy/inventory-remediation/ortelius, rendered from the pinned chart),
  its generated credentials, the database preparation and admin rotation Jobs, the first OSV load,
  then the incremental loader.
- trigger: the remediation trigger CronJob through deploy/inventory-remediation/trigger (#1573),
  its code and configuration ConfigMaps and its parameters. GitHub credentials are the
  installer-managed Secrets, referenced by name and only checked for existence.
- seed: publishes the SBOM of what production runs to Ortelius (tools/inventory_publish.py)
  through a temporary port-forward, from a seed file the operator writes.

Every run first renders everything and checks, read-only, that no object it would write exists
without this installer's ownership label, that persistent credentials of an initialized stack
are present, and that the feed origin and the cluster networks are known. Only then does `apply`
write: namespaces are created exclusively, everything else is server-side applied, and generated
Secrets are created on stdin. `uninstall` deletes only objects carrying the ownership label and
retains the namespaces, Ortelius's data and the credentials it needs. It never deletes a
PersistentVolumeClaim: it prints the commands an operator may run to remove the data.
"""
import argparse
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import secrets
import socket
import subprocess
import sys
import tempfile
import time
import urllib.parse

from secret_ref import SecretRef

ROOT = Path(__file__).resolve().parents[1]
DEPLOY = ROOT / 'deploy' / 'inventory-remediation'
TRIGGER_EXAMPLE = ROOT / 'examples' / 'integrations' / 'remediation-trigger'
COMPONENTS = ('lightwell-sim', 'ortelius', 'trigger', 'seed')
PLATFORMS = ('kubernetes', 'openshift')
MODES = ('plan', 'dry-run', 'create')
OWNER_LABEL = 'ai-sdlc.io/installed-by'
OWNER = 'inventory-remediation'
COMPONENT_LABEL = 'ai-sdlc.io/inventory-remediation-component'
# Ortelius credentials that ArangoDB's data and the rotated admin account depend on: always kept by
# uninstall, like the data.
RETAIN_LABEL = 'ai-sdlc.io/retain-with-data'
TOKEN_GENERATION_LABEL = 'ai-sdlc.io/lightwell-token-generation'
LOG_PURGE_ANNOTATION = 'ai-sdlc.io/bootstrap-log-purged'
FIELD_MANAGER = 'ai-sdlc-inventory-remediation'
# The same manager as examples/integrations/remediation-trigger/create-configmaps.sh.
TRIGGER_CONFIG_MANAGER = 'ai-sdlc-remediation-trigger'
SIM_NAMESPACE = 'lightwell-sim'
# Secrets are referenced by name only (tools/secret_ref.py, #1827); their values are generated into local
# variables and sent on stdin.
SIM_SECRET = SecretRef('lightwell-sim-token')
TRIGGER_SECRET = SecretRef('remediation-trigger-lightwell')
ORTELIUS_NAMESPACE = 'ortelius'
ORTELIUS_URL = 'http://ortelius.ortelius.svc:8080'
# The namespaces that NetworkPolicy api-ingress (deploy/inventory-remediation/ortelius/base) admits to the API.
ORTELIUS_CLIENT_NAMESPACES = ('ai-sdlc-runtime', 'ai-sdlc-ci', 'ai-sdlc-vuln-intake')
ORTELIUS_SECRETS = (SecretRef('arangodb'), SecretRef('token-encryption'), SecretRef('ortelius-admin-bootstrap'),
                    SecretRef('ortelius-admin'))
ARANGO_PVC = 'arangodata-arangodb-0'
MODE_MARKER = 'remediation-trigger-mode'
PRIVATE_RANGES = [ipaddress.ip_network(c) for c in
                  ('10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16', '100.64.0.0/10', '169.254.0.0/16', '127.0.0.0/8')]
LOGIN = re.compile(r'[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})(?:\[bot\])?')
HOST = re.compile(r'(?=.{1,253}$)[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+')
NAMESPACE = re.compile(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?')
SEED_SCHEMA = 'ai-sdlc.inventory-remediation-seed/v1'
ROLLOUT_TIMEOUT = '900s'
OSV_POLL_SECONDS = 20
# Upper bound of one OSV-load status read; within --osv-wait-minutes the time left lowers it further.
OSV_QUERY_SECONDS = 60
# The smallest request timeout kubectl takes (--request-timeout in whole milliseconds): with less time left,
# no read can be bounded by the deadline, so the wait stops instead.
MIN_QUERY_SECONDS = 0.001
# Both terminal conditions of the initial OSV load in one snapshot: "<Failed status>|<Complete status>".
OSV_CONDITIONS = ('{.status.conditions[?(@.type=="Failed")].status}|'
                  '{.status.conditions[?(@.type=="Complete")].status}')
OWNED_KINDS = 'cronjob,job,deployment,statefulset,service,configmap,secret,networkpolicy'


class InstallError(Exception):
    pass


def excerpt(text, head=600, tail=800):
    """kubectl's diagnostics, shortened without losing their start (which names the resource) or their end."""
    text = (text or '').strip()
    return text if len(text) <= head + tail else text[:head] + ' [...] ' + text[-tail:]


class JobFailed(InstallError):
    """A Job reached its terminal Failed state."""


def log(message):
    print('inventory-remediation: ' + message, file=sys.stderr)


# ------------------------------------------------------------------ kubectl


class Kubectl:
    """Thin kubectl runner. Generated Secrets are sent on stdin only; argv never carries them."""

    def __init__(self, binary, run=subprocess.run, popen=subprocess.Popen):
        self.binary = binary
        self._run = run
        self._popen = popen

    def __call__(self, *args, stdin=None, check=True, timeout=None):
        try:
            done = self._run([self.binary, *args], input=stdin, capture_output=True, text=True, check=False,
                             timeout=timeout)
        except subprocess.TimeoutExpired:
            raise InstallError('kubectl %s did not return within %ss' % (' '.join(args[:3]), timeout)) from None
        if check and done.returncode != 0:
            raise InstallError('kubectl %s failed: %s' % (' '.join(args[:3]), excerpt(done.stderr)))
        return done

    def _get(self, kind, name, output, namespace=None, timeout=None):
        args = ['get', kind, name, '-o', output, '--ignore-not-found']
        if namespace:
            args += ['-n', namespace]
        if timeout is not None:
            # The API request and the process (credential plugins included) are both bounded by `timeout`
            # seconds; the request timeout is rounded down to whole milliseconds, so it never exceeds it.
            args.append('--request-timeout=%dms' % max(1, math.floor(timeout * 1000)))
            return self(*args, timeout=timeout).stdout.strip()
        return self(*args).stdout.strip()

    def exists(self, kind, name, namespace=None):
        return bool(self._get(kind, name, 'name', namespace))

    def jsonpath(self, kind, name, path, namespace=None, timeout=None):
        return self._get(kind, name, 'jsonpath=' + path, namespace, timeout)

    def owner(self, kind, name, namespace=None):
        """None when absent, else the value of the ownership label ('' when unlabelled)."""
        out = self.jsonpath(kind, name, '{.metadata.name}|{.metadata.labels.ai-sdlc\\.io/installed-by}', namespace)
        if not out:
            return None
        return out.split('|', 1)[1] if '|' in out else ''

    def label(self, kind, name, key, namespace=None):
        return self.jsonpath(kind, name, '{.metadata.labels.%s}' % key.replace('.', '\\.'), namespace)

    def secret_keys(self, name, namespace):
        """The key names of a Secret, never its values (a template that prints keys only)."""
        out = self._get('secret', name, 'go-template={{range $k, $v := .data}}{{$k}} {{end}}', namespace)
        return set(out.split())

    def apply(self, manifest, manager=FIELD_MANAGER):
        return self('apply', '--server-side', '--field-manager=' + manager, '-f', '-', stdin=manifest)

    def kustomize(self, directory):
        return self('kustomize', str(directory)).stdout

    def port_forward(self, namespace, target, local, remote):
        return self._popen([self.binary, '-n', namespace, 'port-forward', target, '%d:%d' % (local, remote)],
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, stdin=subprocess.DEVNULL)


# ------------------------------------------------------------------ inputs


def https_origin(value):
    parts = urllib.parse.urlsplit(value or '')
    try:
        port = parts.port
    except ValueError:
        port = -1
    host = parts.hostname or ''
    try:
        ipaddress.ip_address(host)
        host = ''  # a certificate for an address literal is not the supported shape
    except ValueError:
        pass
    netloc_port = parts.netloc.rpartition(':')[2] if ':' in parts.netloc else None
    if (parts.scheme != 'https' or not HOST.fullmatch(host) or parts.username or parts.password
            or parts.path not in ('', '/') or parts.query or parts.fragment
            or port == -1 or (port is not None and not 1 <= port <= 65535)
            or (netloc_port is not None and not re.fullmatch(r'[1-9][0-9]{0,4}', netloc_port))):
        raise InstallError('--feed-origin must be an https:// origin with a DNS host, an optional port 1-65535 '
                           'and no path')
    return 'https://' + host + ('' if port in (None, 443) else ':%d' % port)


def cidrs(values):
    result = []
    for value in values or []:
        try:
            result.append(ipaddress.ip_network(value, strict=True))
        except (ValueError, TypeError) as error:
            raise InstallError('invalid CIDR %r: %s' % (value, error)) from None
    return result


def uncovered(networks):
    """The networks that the loader's default private exceptions do not already cover. The loader's
    allow rule is IPv4 (0.0.0.0/0), so IPv6 networks need no exception."""
    return sorted({str(n) for n in networks if n.version == 4 and not any(n.subnet_of(p) for p in PRIVATE_RANGES)})


def trigger_config_files(mapping_path):
    """{ConfigMap key: path} for the mapping, every policy and every project manifest it names.
    Names must be plain file names (one ConfigMap directory in the cluster); each is looked up next to
    the mapping, then under examples/ (where the example's project manifest lives)."""
    mapping_path = Path(mapping_path)
    try:
        mapping = json.loads(mapping_path.read_text())
    except (OSError, ValueError) as error:
        raise InstallError('cannot read the trigger mapping %s: %s' % (mapping_path, error)) from None
    if mapping.get('schema') != 'ai-sdlc.remediation-trigger-mapping/v1':
        raise InstallError('the trigger mapping is not ai-sdlc.remediation-trigger-mapping/v1')
    names = [mapping.get('policy')] + [c.get(k) for c in mapping.get('components') or []
                                         for k in ('projectManifest', 'policy')]
    files = {'mapping.json': mapping_path}
    for name in [n for n in names if n]:
        if not isinstance(name, str) or Path(name).name != name or name in ('.', '..'):
            raise InstallError('mapping file reference %r must be a plain file name' % (name,))
        if name == 'mapping.json':
            raise InstallError('mapping file reference mapping.json is reserved for the mapping itself')
        for candidate in (mapping_path.parent / name, ROOT / 'examples' / name):
            if candidate.is_file():
                files[name] = candidate
                break
        else:
            raise InstallError('mapping file reference %s not found next to the mapping or in examples/' % name)
    return files


def trigger_code_files():
    """The reviewed tools the CronJob runs: exactly the list of create-configmaps.sh, which a test keeps
    equal to the modules remediation_trigger.py imports."""
    script = (TRIGGER_EXAMPLE / 'create-configmaps.sh').read_text()
    names = re.findall(r'--from-file=(tools/[a-z_]+\.py)', script)
    if not names:
        raise InstallError('no tool list in create-configmaps.sh')
    return {Path(n).name: ROOT / n for n in names}


def load_seed(path):
    path = Path(path)
    try:
        seed = json.loads(path.read_text())
    except (OSError, ValueError) as error:
        raise InstallError('cannot read the seed file %s: %s' % (path, error)) from None
    if not isinstance(seed, dict) or seed.get('schema') != SEED_SCHEMA:
        raise InstallError('the seed file is not ' + SEED_SCHEMA)
    releases = seed.get('releases')
    if not isinstance(releases, list) or not releases:
        raise InstallError('the seed file needs a non-empty "releases" list')
    required = ('name', 'version', 'commit', 'imageDigest', 'repository', 'endpoint', 'environment', 'sbom')
    result = []
    for index, release in enumerate(releases):
        if not isinstance(release, dict):
            raise InstallError('releases[%d] must be an object' % index)
        missing = [k for k in required if not isinstance(release.get(k), str) or not release.get(k)]
        if missing:
            raise InstallError('releases[%d] is missing %s' % (index, ', '.join(missing)))
        unknown = set(release) - set(required) - {'imageRepository'}
        if unknown:
            raise InstallError('releases[%d] has unknown fields %s' % (index, ', '.join(sorted(unknown))))
        if not re.fullmatch(r'[0-9a-f]{40}', release['commit']):
            raise InstallError('releases[%d].commit must be a 40-hex commit SHA' % index)
        if not re.fullmatch(r'sha256:[0-9a-f]{64}', release['imageDigest']):
            raise InstallError('releases[%d].imageDigest must be sha256:<64 hex>' % index)
        sbom = (path.parent / release['sbom']).resolve()
        if not sbom.is_file():
            raise InstallError('releases[%d].sbom %s does not exist' % (index, release['sbom']))
        result.append(dict(release, sbom=sbom))
    return result


# ------------------------------------------------------------------ rendering


def split_documents(text):
    """The documents of a `kubectl kustomize` rendering, as text."""
    return [d.strip('\n') + '\n' for d in re.split(r'^---\n', text, flags=re.M) if d.strip()]


def identity(document):
    """(kind, namespace, name) of a rendered document, from its top-level fields."""
    kind = re.search(r'^kind: (\S+)$', document, re.M)
    meta = re.search(r'^metadata:\n((?:  .*\n|\n)*)', document, re.M)
    if not kind or not meta:
        raise InstallError('cannot read the identity of a rendered document')
    fields = dict(re.findall(r'^  (name|namespace): (\S+)$', meta.group(1), re.M))
    if 'name' not in fields:
        raise InstallError('a rendered %s has no name' % kind.group(1))
    return kind.group(1), fields.get('namespace'), fields['name']


def labels_block(component):
    return ['labels:', '  - includeSelectors: false', '    pairs:',
            '      %s: %s' % (OWNER_LABEL, OWNER), '      %s: %s' % (COMPONENT_LABEL, component)]


def write_overlay(directory, resources, components=(), namespace=None, component='x', literals=None,
                  patches=()):
    """A generated kustomization in `directory` that references repository paths relatively (Kustomize
    refuses absolute ones). Parameters live here, never in an edited copy of a committed manifest."""
    directory = Path(directory)
    directory.mkdir(parents=True, exist_ok=True)

    def rel(path):
        return os.path.relpath(path, directory)

    lines = ['apiVersion: kustomize.config.k8s.io/v1beta1', 'kind: Kustomization']
    if namespace:
        lines.append('namespace: ' + namespace)
    lines += ['resources:'] + ['  - ' + rel(r) for r in resources]
    if components:
        lines += ['components:'] + ['  - ' + rel(c) for c in components]
    lines += labels_block(component)
    if literals:
        lines += ['configMapGenerator:', '  - name: remediation-trigger-params', '    behavior: merge',
                  '    literals:'] + ['      - ' + json.dumps('%s=%s' % item) for item in sorted(literals.items())]
    if patches:
        lines.append('patches:')
        for target, operations in patches:
            lines += ['  - target:'] + ['      %s: %s' % item for item in target.items()]
            lines += ['    patch: ' + json.dumps(json.dumps(operations))]
    (directory / 'kustomization.yaml').write_text('\n'.join(lines) + '\n')
    return directory


def in_cluster_ortelius(url, cluster_domain='cluster.local'):
    """Whether url names the in-cluster Ortelius Service in a form cluster DNS resolves from another namespace:
    ortelius.ortelius, ortelius.ortelius.svc or ortelius.ortelius.svc.<cluster domain>, in any case and with or
    without the trailing root dot. Other names under that prefix (ortelius.ortelius.svc.example.com) are external."""
    try:
        host = (urllib.parse.urlsplit(url.strip()).hostname or '').rstrip('.')
    except ValueError:
        return False
    service = 'ortelius.%s' % ORTELIUS_NAMESPACE
    return host in (service, service + '.svc', '%s.svc.%s' % (service, cluster_domain.lower().rstrip('.')))


class Installer:
    # Injected by tests; the initial OSV load is polled, not awaited with kubectl wait (see wait_osv_initial_load).
    clock = staticmethod(time.monotonic)
    sleep = staticmethod(time.sleep)

    def __init__(self, options, kubectl, workdir):
        self.o = options
        self.k = kubectl
        self.workdir = Path(workdir)
        self.steps = []
        self.rendered = {}
        self.origin = None
        self.ortelius_present = {}

    def selected(self, component):
        return component in self.o.components

    # -------------------------------------------------------------- read-only preparation

    def preflight(self):
        if self.o.platform == 'openshift' and not self.k('api-resources', '--api-group=route.openshift.io', '-o',
                                                          'name').stdout.strip():
            raise InstallError('--platform openshift but the cluster serves no route.openshift.io API')
        if self.o.rotate_token and not (self.selected('lightwell-sim') and self.selected('trigger')):
            raise InstallError('--rotate-token replaces the token of the service and the trigger together: select '
                               'both components (--components lightwell-sim,trigger,...)')
        if self.selected('trigger'):
            if not self.o.intake_login or not LOGIN.fullmatch(self.o.intake_login):
                raise InstallError('--intake-login must be the GitHub account of ai-sdlc-github-client (actorLogin)')
            if not NAMESPACE.fullmatch(self.o.trigger_namespace):
                raise InstallError('invalid --trigger-namespace')
            if (in_cluster_ortelius(self.o.ortelius_url, self.o.cluster_domain)
                    and self.o.trigger_namespace not in ORTELIUS_CLIENT_NAMESPACES):
                raise InstallError('--trigger-namespace %s cannot reach the in-cluster Ortelius API: its NetworkPolicy '
                                   'api-ingress admits only %s' % (self.o.trigger_namespace,
                                                                   ', '.join(ORTELIUS_CLIENT_NAMESPACES)))
            required = ['ai-sdlc-github-client']
            if self.o.trigger_mode == 'create':
                required.append('ai-sdlc-publication-client')
            if self.o.ortelius_login:
                required.append('remediation-trigger-ortelius')
            missing = [n for n in required if not self.k.exists('secret', n, self.o.trigger_namespace)]
            if missing:
                raise InstallError('missing Secrets in %s: %s (the AI-SDLC installer creates the ai-sdlc-* ones; '
                                   'see docs/operations/inventory-driven-remediation.md)'
                                   % (self.o.trigger_namespace, ', '.join(missing)))
            trigger_config_files(self.o.trigger_mapping)
        if self.selected('seed') and self.o.seed:
            load_seed(self.o.seed)

    def feed_origin(self):
        """The feed's https origin. On OpenShift it is the Route's: derived from the ingress domain when the
        service is installed in this run (and checked against the Route after apply), read from the existing
        Route otherwise, so the trigger is never scheduled against another host."""
        given = https_origin(self.o.feed_origin) if self.o.feed_origin else None
        if self.o.platform != 'openshift':
            if not given:
                raise InstallError('--feed-origin is required on kubernetes: front Service lightwell-sim/lightwell-sim '
                                   'with an Ingress or Gateway whose certificate the trigger image trusts')
            return given
        host = self.k.jsonpath('route', 'lightwell-sim', '{.spec.host}', SIM_NAMESPACE)
        if host:
            actual = https_origin('https://' + host)
            if given and given != actual:
                raise InstallError('Route lightwell-sim serves %s, not --feed-origin %s' % (actual, given))
            return actual
        if not self.selected('lightwell-sim'):
            raise InstallError('Route lightwell-sim/lightwell-sim does not exist: install lightwell-sim first')
        if given:
            return given
        domain = self.k.jsonpath('ingresses.config.openshift.io', 'cluster', '{.spec.domain}')
        if not HOST.fullmatch(domain or ''):
            raise InstallError('cannot read the cluster ingress domain; pass --feed-origin')
        return 'https://lightwell-sim-%s.%s' % (SIM_NAMESPACE, domain)

    def loader_exceptions(self):
        """Cluster networks the OSV loader must not reach. They must be known before any write: read from
        network.config.openshift.io on OpenShift (a failed or incomplete read stops the run), or supplied with
        --cluster-network."""
        networks = cidrs(self.o.cluster_network)
        if self.o.platform == 'openshift' and not networks:
            raw = self.k('get', 'network.config.openshift.io', 'cluster', '-o', 'json', check=False)
            status = {}
            if raw.returncode == 0:
                try:
                    status = json.loads(raw.stdout).get('status') or {}
                except ValueError:
                    status = {}
            service = status.get('serviceNetwork') or []
            pods = [n.get('cidr') for n in status.get('clusterNetwork') or [] if isinstance(n, dict)]
            if not service or not pods or not all(pods):
                raise InstallError('cannot read the cluster service and pod networks from network.config.openshift.io; '
                                   'pass them with --cluster-network (repeatable)')
            networks = cidrs(service) + cidrs(pods)
        if not networks:
            raise InstallError('pass the cluster service and pod networks with --cluster-network (repeatable): the '
                               'OSV loader may reach public HTTPS only, and they must be excluded when not private')
        return uncovered(networks + cidrs(self.o.exclude_cidr))

    def render_sim(self, origin):
        overlay = write_overlay(self.workdir / 'lightwell-sim', [DEPLOY / 'lightwell-sim' / self.o.platform],
                                component='lightwell-sim', patches=[
            ({'kind': 'Deployment', 'name': 'lightwell-sim'}, [
                {'op': 'test', 'path': '/spec/template/spec/containers/0/env/0/name',
                 'value': 'LIGHTWELL_SIM_PUBLIC_URL'},
                {'op': 'replace', 'path': '/spec/template/spec/containers/0/env/0/value', 'value': origin}])]
            + ([({'kind': 'NetworkPolicy', 'name': 'lightwell-sim'}, [
                {'op': 'replace', 'path': '/spec/ingress/0/from/0/namespaceSelector/matchLabels',
                 'value': {'kubernetes.io/metadata.name': self.o.ingress_namespace}}])]
               if self.o.platform == 'kubernetes' else []))
        return self.k.kustomize(overlay)

    def render_ortelius(self, part, exceptions=()):
        platform = DEPLOY / 'ortelius' / 'platform' / self.o.platform
        patches = []
        if part == 'base' and exceptions:
            patches.append(({'kind': 'NetworkPolicy', 'name': 'osv-loader-egress-https'},
                            [{'op': 'add', 'path': '/spec/egress/0/to/0/ipBlock/except/-', 'value': c}
                             for c in exceptions]))
        overlay = write_overlay(self.workdir / ('ortelius-' + part), [DEPLOY / 'ortelius' / part], [platform],
                                namespace=ORTELIUS_NAMESPACE, component='ortelius', patches=patches)
        return self.k.kustomize(overlay)

    def render_trigger(self, origin):
        components = []
        if self.o.trigger_mode != 'plan':
            components.append(DEPLOY / 'trigger' / 'components' / (self.o.trigger_mode + '-mode'))
        if self.o.ortelius_login:
            components.append(DEPLOY / 'trigger' / 'components' / 'ortelius-login')
        literals = {'feed-url': origin + '/csaf/v2/vex/feed.json', 'intake-login': self.o.intake_login,
                    'ortelius-url': self.o.ortelius_url}
        if self.o.ortelius_login:
            literals['ortelius-user'] = self.o.ortelius_user
        patches = [({'kind': 'CronJob', 'name': 'remediation-trigger'},
                    [{'op': 'replace', 'path': '/spec/suspend', 'value': not self.o.enable_schedule}])]
        port = urllib.parse.urlsplit(origin).port
        if port not in (None, 443):
            # The feed is served on another HTTPS port: add it to the HTTPS rule, nothing else.
            patches.append(({'kind': 'NetworkPolicy', 'name': 'remediation-trigger'}, [
                {'op': 'test', 'path': '/spec/egress/1', 'value': {'ports': [{'protocol': 'TCP', 'port': 443}]}},
                {'op': 'add', 'path': '/spec/egress/1/ports/-', 'value': {'protocol': 'TCP', 'port': port}}]))
        overlay = write_overlay(self.workdir / 'trigger', [DEPLOY / 'trigger' / self.o.platform], components,
                                namespace=self.o.trigger_namespace, component='trigger', literals=literals,
                                patches=patches)
        return self.k.kustomize(overlay)

    def trigger_configmaps(self):
        documents = []
        for name, files in (('remediation-trigger-code', trigger_code_files()),
                            ('remediation-trigger-config', trigger_config_files(self.o.trigger_mapping))):
            documents.append({'apiVersion': 'v1', 'kind': 'ConfigMap', 'metadata': {
                'name': name, 'namespace': self.o.trigger_namespace,
                'labels': {OWNER_LABEL: OWNER, COMPONENT_LABEL: 'trigger',
                           'app.kubernetes.io/name': 'remediation-trigger'}},
                'data': {key: Path(path).read_text() for key, path in sorted(files.items())}})
        return '\n---\n'.join(json.dumps(d, indent=1, sort_keys=True) for d in documents) + '\n'

    def prepare(self):
        """Render everything this run would write, before any write."""
        origin = None
        if self.selected('lightwell-sim') or self.selected('trigger'):
            origin = self.origin = self.feed_origin()
            self.steps.append('feed origin ' + origin)
        if self.selected('lightwell-sim'):
            self.rendered['lightwell-sim'] = self.render_sim(origin)
        if self.selected('ortelius'):
            exceptions = self.loader_exceptions()
            if exceptions:
                self.steps.append('exclude cluster networks from the OSV loader egress: ' + ', '.join(exceptions))
            self.rendered['ortelius'] = self.render_ortelius('base', exceptions)
            self.rendered['ortelius-osv-initial-load'] = self.render_ortelius('osv-initial-load')
            self.rendered['ortelius-osv-cronjob'] = self.render_ortelius('osv-cronjob')
        if self.selected('trigger'):
            self.rendered['trigger'] = self.render_trigger(origin)
            self.rendered['trigger-configmaps'] = self.trigger_configmaps()
        if self.o.output:
            out = Path(self.o.output)
            out.mkdir(parents=True, exist_ok=True)
            for name, text in self.rendered.items():
                (out / (name + '.yaml')).write_text(text)
        return origin

    def written_objects(self):
        """(kind, namespace, name) of every object this run may write."""
        objects = set()
        for name, text in self.rendered.items():
            if name == 'trigger-configmaps':
                for document in text.split('\n---\n'):
                    meta = json.loads(document)['metadata']
                    objects.add(('ConfigMap', meta['namespace'], meta['name']))
            else:
                objects.update(identity(d) for d in split_documents(text))
        if self.selected('lightwell-sim'):
            objects.add(('Secret', SIM_NAMESPACE, SIM_SECRET.name))
        if self.selected('trigger'):
            objects.add(('Secret', self.o.trigger_namespace, TRIGGER_SECRET.name))
            objects.add(('ConfigMap', self.o.trigger_namespace, MODE_MARKER))
        if self.selected('ortelius'):
            objects.update(('Secret', ORTELIUS_NAMESPACE, ref.name) for ref in ORTELIUS_SECRETS)
        return objects

    def check_ownership(self):
        """Refuse, before any write, an existing object this run would write that the installer did not create.
        Server-side apply would otherwise adopt it (and uninstall would later delete it)."""
        foreign = []
        for kind, namespace, name in sorted(self.written_objects(), key=lambda o: (o[0], o[1] or '', o[2])):
            owner = self.k.owner(kind.lower(), name, namespace)
            if owner is not None and owner != OWNER:
                foreign.append('%s %s%s' % (kind, namespace + '/' if namespace else '', name))
        if foreign:
            raise InstallError('these objects exist but were not created by this installer, so it will not change '
                               'or adopt them: %s. Remove or rename them, or install into a cluster without them'
                               % ', '.join(foreign))

    def ortelius_initialized(self):
        return (self.k.exists('pvc', ARANGO_PVC, ORTELIUS_NAMESPACE)
                or self.k.exists('statefulset', 'arangodb', ORTELIUS_NAMESPACE)
                or self.k.exists('job', 'ortelius-admin-rotate', ORTELIUS_NAMESPACE))

    def check_credentials(self):
        """Ortelius: an initialized stack must keep its credentials (ArangoDB stores the root password on its
        volume; the admin account was rotated to ortelius-admin). Generating new ones would report success with
        unusable access, so a missing one stops the run with a recovery path."""
        if not self.selected('ortelius'):
            return
        present = {ref.name: self.k.exists('secret', ref.name, ORTELIUS_NAMESPACE) for ref in ORTELIUS_SECRETS}
        if not all(present.values()) and self.ortelius_initialized():
            missing = [n for n, ok in present.items() if not ok]
            raise InstallError('Ortelius is initialized (its data volume, database or admin rotation exists) but these '
                               'Secrets are missing in %s: %s. Restore them from your backup, or start over: '
                               'uninstall, delete the retained data by hand (the commands uninstall prints), then '
                               'apply' % (ORTELIUS_NAMESPACE, ', '.join(missing)))
        if present['arangodb'] and 'arangosh.conf' not in self.k.secret_keys('arangodb', ORTELIUS_NAMESPACE):
            raise InstallError('Secret %s/arangodb has no arangosh.conf key (created by an older installer); restore '
                               'a complete one, or start over: uninstall, delete the retained data by hand (the '
                               'commands uninstall prints), then apply' % ORTELIUS_NAMESPACE)
        self.ortelius_present = present

    def token_plan(self):
        """What to do with the shared Lightwell token: 'keep', 'sim-only' or 'both'. Both Secrets carry the same
        non-secret generation label, so a partial write is detected and never kept."""
        if not (self.selected('lightwell-sim') or self.selected('trigger')):
            return None
        sim_gen = self.k.label('secret', SIM_SECRET.name, TOKEN_GENERATION_LABEL, SIM_NAMESPACE)
        sim = self.k.exists('secret', SIM_SECRET.name, SIM_NAMESPACE)
        if self.o.rotate_token:
            return 'both'
        if not self.selected('trigger'):
            return 'keep' if sim else 'sim-only'
        trigger = self.k.exists('secret', TRIGGER_SECRET.name, self.o.trigger_namespace)
        trigger_gen = self.k.label('secret', TRIGGER_SECRET.name, TOKEN_GENERATION_LABEL, self.o.trigger_namespace)
        if sim and trigger and sim_gen and sim_gen == trigger_gen:
            return 'keep'
        if not self.selected('lightwell-sim'):
            raise InstallError('the trigger and the simulated service do not hold the same token generation (missing '
                               'or partly written Secrets); run with --components lightwell-sim,trigger so both get '
                               'a new one')
        return 'both'

    # -------------------------------------------------------------- writes

    def put_secret(self, namespace, name, data, component, labels=None):
        """create (or replace an owned one) from stdin. `kubectl apply` would copy the values into the
        last-applied-configuration annotation, so it is never used for Secrets; kubectl's own diagnostics
        are not relayed because they may echo the submitted document."""
        verb = 'replace' if self.k.exists('secret', name, namespace) else 'create'
        document = json.dumps({'apiVersion': 'v1', 'kind': 'Secret', 'type': 'Opaque',
                               'metadata': {'name': name, 'namespace': namespace,
                                            'labels': dict({OWNER_LABEL: OWNER, COMPONENT_LABEL: component},
                                                           **(labels or {}))},
                               'stringData': data})
        done = self.k(verb, '-f', '-', stdin=document, check=False)
        if done.returncode != 0:
            raise InstallError('kubectl %s of Secret %s/%s failed (exit %d); its output is not shown because it may '
                               'echo the submitted values' % (verb, namespace, name, done.returncode))

    def write_tokens(self, plan):
        generation = secrets.token_hex(8)
        token = secrets.token_urlsafe(32)
        holders = [(SIM_NAMESPACE, SIM_SECRET.name, 'lightwell-sim')]
        if plan == 'both':
            holders.append((self.o.trigger_namespace, TRIGGER_SECRET.name, 'trigger'))
        for namespace, name, component in holders:
            self.put_secret(namespace, name, {'token': token}, component, {TOKEN_GENERATION_LABEL: generation})

    def ensure_namespaces(self, text, apply):
        """Create missing namespaces exclusively (`kubectl create`), so an existing one is never adopted; the
        ownership check already refused an existing namespace the installer did not create."""
        rest = []
        for document in split_documents(text):
            kind, _, name = identity(document)
            if kind != 'Namespace':
                rest.append(document)
                continue
            if self.k.exists('namespace', name):
                self.steps.append('namespace %s exists and is owned by this installer' % name)
                rest.append(document)
            else:
                self.steps.append('create namespace %s' % name)
                if apply:
                    self.k('create', '-f', '-', stdin=document)
        return '---\n'.join(rest)

    def run(self, apply):
        self.preflight()
        self.prepare()
        self.check_ownership()
        self.check_credentials()
        token = self.token_plan()
        if self.selected('lightwell-sim'):
            self.sim(apply, token)
        if self.selected('ortelius'):
            self.ortelius(apply)
        if self.selected('trigger'):
            self.trigger(apply, token)
        if self.selected('seed'):
            self.seed(apply)
        return self.steps

    def describe_token(self, token):
        if token == 'keep':
            self.steps.append('keep the Lightwell token Secrets (same generation)')
        elif token == 'sim-only':
            self.steps.append('generate a Lightwell token into %s/%s (never printed)' % (SIM_NAMESPACE, SIM_SECRET.name))
        elif token == 'both':
            self.steps.append('generate one Lightwell token into %s/%s and %s/%s (never printed)'
                              % (SIM_NAMESPACE, SIM_SECRET.name, self.o.trigger_namespace, TRIGGER_SECRET.name))

    def sim(self, apply, token):
        manifest = self.ensure_namespaces(self.rendered['lightwell-sim'], apply)
        self.steps.append('apply lightwell-sim (%s overlay) in namespace %s' % (self.o.platform, SIM_NAMESPACE))
        self.describe_token(token)
        if not apply:
            return
        self.k.apply(manifest)
        if token in ('sim-only', 'both'):
            self.write_tokens(token)
        self.k('-n', SIM_NAMESPACE, 'rollout', 'status', 'deployment/lightwell-sim', '--timeout=' + ROLLOUT_TIMEOUT)
        if self.o.platform == 'openshift':
            host = self.k.jsonpath('route', 'lightwell-sim', '{.spec.host}', SIM_NAMESPACE)
            if not host or https_origin('https://' + host) != self.origin:
                raise InstallError('Route lightwell-sim has host %s, not the expected %s; pass --feed-origin'
                                   % (host or '(none)', self.origin))

    def ortelius(self, apply):
        base = self.ensure_namespaces(self.rendered['ortelius'], apply)
        missing = [n for n, ok in self.ortelius_present.items() if not ok]
        for name in (ref.name for ref in ORTELIUS_SECRETS):
            self.steps.append(('generate Secret %s/%s (never printed)' if name in missing else
                               'keep Secret %s/%s') % (ORTELIUS_NAMESPACE, name))
        self.steps.append('apply Ortelius (ArangoDB, API, frontend, NetworkPolicies, db-init and admin-rotate Jobs); '
                          'an existing PVC %s/%s is reused as it is (StatefulSet volumeClaimTemplate)'
                          % (ORTELIUS_NAMESPACE, ARANGO_PVC))
        if apply:
            values = {}
            if 'arangodb' in missing:
                root = secrets.token_hex(20)
                values['arangodb'] = {
                    'DBPassword': root, 'DBUserName': 'root', 'DBPort': '8529', 'DBName': 'vulnmgt',
                    'DBHost': 'arangodb.%s.svc.cluster.local' % ORTELIUS_NAMESPACE,
                    # Read by the db-init Job from a mounted file, so the password never enters a process argv.
                    'arangosh.conf': '[server]\nendpoint = tcp://arangodb:8529\nusername = root\npassword = %s\n'
                                     'database = vulnmgt\n' % root}
            bootstrap, final = secrets.token_hex(20), secrets.token_hex(20)
            values['token-encryption'] = {'TokenEncryptionKey': secrets.token_hex(20)}
            values['ortelius-admin-bootstrap'] = {'password': bootstrap}
            values['ortelius-admin'] = {'username': 'admin', 'password': final}
            for name in missing:
                self.put_secret(ORTELIUS_NAMESPACE, name, values[name], 'ortelius', {RETAIN_LABEL: 'true'})
            # Each Job is applied on its own, after everything it uses, so an immutable-field error from that
            # apply is known to be about that Job: its pod template, set by an earlier revision.
            documents = split_documents(base)
            jobs = [d for d in documents if identity(d)[0] == 'Job']
            self.k.apply('---\n'.join(d for d in documents if d not in jobs))
            for job in jobs:
                name = identity(job)[2]
                try:
                    self.k.apply(job)
                except InstallError as error:
                    if 'field is immutable' not in str(error):
                        raise
                    raise InstallError('%s. Job %s/%s from an earlier revision has an immutable pod template: '
                                       'delete it with kubectl -n %s delete job %s (Secrets and the ArangoDB claim '
                                       'are kept) and run apply again'
                                       % (error, ORTELIUS_NAMESPACE, name, ORTELIUS_NAMESPACE, name)) from error
            for workload in ('statefulset/arangodb', 'deployment/ortelius', 'deployment/frontend'):
                self.k('-n', ORTELIUS_NAMESPACE, 'rollout', 'status', workload, '--timeout=' + ROLLOUT_TIMEOUT)
            for job in ('ortelius-db-init', 'ortelius-admin-rotate'):
                self.k('-n', ORTELIUS_NAMESPACE, 'wait', '--for=condition=complete', 'job/' + job, '--timeout=900s')
        self.steps.append('restart the Ortelius API once after the admin rotation, so the pod log that holds the '
                          'bootstrap password is discarded')
        if apply:
            self.purge_bootstrap_log()
        cronjob = self.k.exists('cronjob', 'osvdev-job', ORTELIUS_NAMESPACE)
        if cronjob:
            self.steps.append('re-apply the incremental OSV loader CronJob (initial load already done)')
            if apply:
                self.k.apply(self.rendered['ortelius-osv-cronjob'])
            return
        self.steps.append('apply the initial OSV load Job, then the incremental CronJob once it completes')
        if not apply:
            return
        self.k.apply(self.rendered['ortelius-osv-initial-load'])
        if self.wait_osv_initial_load():
            self.k.apply(self.rendered['ortelius-osv-cronjob'])
            self.steps.append('initial OSV load complete; incremental CronJob applied')
        else:
            self.steps.append('initial OSV load still running (about 45 minutes): run apply again after it '
                              'completes to add the incremental CronJob (status shows progress)')

    def osv_initial_load_complete(self, timeout):
        """True once the initial OSV load Job has condition Complete=True, False while it runs (or is absent); raises
        once it has Failed=True, which beats Complete. Both conditions come from ONE read, bounded by `timeout`
        seconds. status.succeeded is not enough: since Kubernetes 1.31 it can count a success while pods of the Job
        are still terminating, before the Complete condition is added."""
        failed, _, complete = self.k.jsonpath('job', 'osvdev-initial-load', OSV_CONDITIONS, ORTELIUS_NAMESPACE,
                                              timeout).partition('|')
        if failed == 'True':
            raise JobFailed('Job %s/osvdev-initial-load failed (no retries left): inspect it with kubectl -n %s '
                            'describe job osvdev-initial-load and kubectl -n %s logs job/osvdev-initial-load, '
                            'then delete the Job and run apply again to recreate it' % ((ORTELIUS_NAMESPACE,) * 3))
        return complete == 'True'

    def wait_osv_initial_load(self):
        """Watch both terminal states of the initial OSV load for up to --osv-wait-minutes: a failed Job is
        reported at once (kubectl wait --for=condition=complete would sit out the whole timeout on it), a
        Complete one observed before the deadline returns True, and anything else at the deadline returns False:
        no read starts after it, each read is bounded by the time left, and a success observed after it counts
        as the timeout. A kubectl error stops the run with that error. The incremental CronJob is applied only
        on True."""
        if not self.o.osv_wait_minutes:
            return self.osv_initial_load_complete(OSV_QUERY_SECONDS)
        deadline = self.clock() + 60 * self.o.osv_wait_minutes
        while True:
            remaining = deadline - self.clock()
            if remaining < MIN_QUERY_SECONDS:
                return False
            try:
                complete = self.osv_initial_load_complete(min(remaining, OSV_QUERY_SECONDS))
            except JobFailed:
                raise
            except InstallError as error:
                late = ' (the --osv-wait-minutes deadline passed)' if self.clock() >= deadline else ''
                raise InstallError('waiting for Job %s/osvdev-initial-load%s: %s. The incremental CronJob was not '
                                   'applied; check the Job with status, then run apply again once it completes'
                                   % (ORTELIUS_NAMESPACE, late, error)) from error
            remaining = deadline - self.clock()
            if remaining <= 0:
                return False
            if complete:
                return True
            self.sleep(min(OSV_POLL_SECONDS, remaining))

    def purge_bootstrap_log(self):
        """The backend prints the bootstrap password once, when it creates the admin user (upstream
        restapi/modules/auth/bootstrap.go, no option to silence it). After the rotation Job made that value
        useless, one restart replaces the pod, and the kubelet discards that pod's log."""
        uid = self.k.jsonpath('job', 'ortelius-admin-rotate', '{.metadata.uid}', ORTELIUS_NAMESPACE)
        done = self.k.jsonpath('deployment', 'ortelius',
                               '{.spec.template.metadata.annotations.ai-sdlc\\.io/bootstrap-log-purged}',
                               ORTELIUS_NAMESPACE)
        if not uid or done == uid:
            return
        patch = json.dumps({'spec': {'template': {'metadata': {'annotations': {LOG_PURGE_ANNOTATION: uid}}}}})
        self.k('-n', ORTELIUS_NAMESPACE, 'patch', 'deployment', 'ortelius', '--type=merge', '-p', patch)
        self.k('-n', ORTELIUS_NAMESPACE, 'rollout', 'status', 'deployment/ortelius', '--timeout=' + ROLLOUT_TIMEOUT)

    def trigger(self, apply, token):
        if not self.selected('lightwell-sim'):
            self.describe_token(token)
        self.steps.append('apply the trigger code and configuration ConfigMaps in %s (server-side, manager %s)'
                          % (self.o.trigger_namespace, TRIGGER_CONFIG_MANAGER))
        self.steps.append('apply the remediation trigger (%s overlay, mode %s, %s) in %s' % (
            self.o.platform, self.o.trigger_mode, 'scheduled' if self.o.enable_schedule else 'suspended',
            self.o.trigger_namespace))
        if not apply:
            return
        self.k.apply(self.rendered['trigger-configmaps'], manager=TRIGGER_CONFIG_MANAGER)
        self.k.apply(self.rendered['trigger'])
        if self.o.trigger_mode == 'plan':
            # A marker left by an earlier dry-run or create install would misreport the mode.
            # kubectl refuses a name together with a selector, so the name is a field selector.
            self.k('-n', self.o.trigger_namespace, 'delete', 'configmap', '-l', '%s=%s' % (OWNER_LABEL, OWNER),
                   '--field-selector=metadata.name=' + MODE_MARKER, '--ignore-not-found')

    def seed(self, apply):
        if not self.o.seed:
            self.steps.append('seed: no --seed file; nothing published (the OSV data still loads)')
            return
        releases = load_seed(self.o.seed)
        for release in releases:
            self.steps.append('publish %s@%s (%s) to Ortelius, synced to %s (%s)' % (
                release['name'], release['version'], release['imageDigest'][:19], release['endpoint'],
                release['environment']))
        if not apply:
            return
        self.k('-n', ORTELIUS_NAMESPACE, 'wait', '--for=condition=complete', 'job/ortelius-db-init', '--timeout=900s')
        with free_port() as port:
            forward = self.k.port_forward(ORTELIUS_NAMESPACE, 'svc/ortelius', port, 8080)
            try:
                wait_for_port(port)
                for release in releases:
                    publish(release, 'http://127.0.0.1:%d' % port)
            finally:
                forward.terminate()
                try:
                    forward.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    forward.kill()

    # -------------------------------------------------------------- status and uninstall

    def status(self):
        report = {}
        if self.selected('lightwell-sim'):
            report['lightwell-sim'] = {
                'ready': self.k.jsonpath('deployment', 'lightwell-sim', '{.status.readyReplicas}', SIM_NAMESPACE) or '0',
                'route': self.k.jsonpath('route', 'lightwell-sim', '{.spec.host}', SIM_NAMESPACE)
                if self.o.platform == 'openshift' else None}
        if self.selected('ortelius'):
            ready = {w: self.k.jsonpath(w.split('/')[0], w.split('/')[1], '{.status.readyReplicas}',
                                        ORTELIUS_NAMESPACE) or '0'
                     for w in ('statefulset/arangodb', 'deployment/ortelius', 'deployment/frontend')}
            jobs = {j: self.k.jsonpath('job', j, '{.status.succeeded}', ORTELIUS_NAMESPACE) == '1'
                    for j in ('ortelius-db-init', 'ortelius-admin-rotate', 'osvdev-initial-load')}
            report['ortelius'] = {'ready': ready, 'jobsSucceeded': jobs,
                                  'incrementalLoader': self.k.exists('cronjob', 'osvdev-job', ORTELIUS_NAMESPACE)}
        if self.selected('trigger'):
            params = self.k.jsonpath('configmap', 'remediation-trigger-params', '{.data}', self.o.trigger_namespace)
            report['trigger'] = {
                'suspend': self.k.jsonpath('cronjob', 'remediation-trigger', '{.spec.suspend}', self.o.trigger_namespace),
                'lastSchedule': self.k.jsonpath('cronjob', 'remediation-trigger', '{.status.lastScheduleTime}',
                                                self.o.trigger_namespace),
                'params': json.loads(params) if params else None}
        return report

    def uninstall(self, apply):
        """Delete only objects carrying the ownership label; namespaces are retained. PersistentVolumeClaims
        are never deleted: Ortelius's data volume and the credentials it depends on are always retained, and
        the commands to remove them are printed for the operator to run (or not)."""
        owner = '%s=%s' % (OWNER_LABEL, OWNER)
        plan = []
        if self.selected('trigger'):
            plan.append((self.o.trigger_namespace, 'trigger', OWNED_KINDS))
        if self.selected('ortelius'):
            plan.append((ORTELIUS_NAMESPACE, 'ortelius', OWNED_KINDS))
        if self.selected('lightwell-sim'):
            plan.append((SIM_NAMESPACE, 'lightwell-sim',
                         OWNED_KINDS + (',route' if self.o.platform == 'openshift' else '')))
        for namespace, component, kinds in plan:
            if not self.k.exists('namespace', namespace):
                self.steps.append('namespace %s does not exist' % namespace)
                continue
            selector = '%s,%s=%s' % (owner, COMPONENT_LABEL, component)
            if component == 'ortelius':
                selector += ',%s!=true' % RETAIN_LABEL
            self.steps.append('delete %s labelled %s in %s' % (kinds, selector, namespace))
            if apply:
                self.k('-n', namespace, 'delete', kinds, '-l', selector, '--ignore-not-found', '--wait=true')
            if component == 'ortelius':
                self.steps.append('retain PVC %s/%s and the Secrets labelled %s=true (the data and its credentials; '
                                  'a later apply reuses them)' % (ORTELIUS_NAMESPACE, ARANGO_PVC, RETAIN_LABEL))
                self.steps.append('to delete the Ortelius data yourself, first check that the claim is the one '
                                  'you mean (kubectl -n %s get pvc %s -o yaml), then run: %s'
                                  % (ORTELIUS_NAMESPACE, ARANGO_PVC, ' && '.join(manual_data_deletion())))
            self.steps.append('retain namespace %s' % namespace)
        return self.steps


def manual_data_deletion():
    """The commands an operator may run to remove the retained Ortelius data. Printed, never run."""
    return ['kubectl -n %s delete pvc %s' % (ORTELIUS_NAMESPACE, ARANGO_PVC),
            'kubectl -n %s delete secret -l %s=%s,%s=true' % (ORTELIUS_NAMESPACE, OWNER_LABEL, OWNER, RETAIN_LABEL)]


class free_port:
    def __enter__(self):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
            probe.bind(('127.0.0.1', 0))
            return probe.getsockname()[1]

    def __exit__(self, *exc):
        return False


def wait_for_port(port, timeout=30, sleep=time.sleep):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            with socket.create_connection(('127.0.0.1', port), timeout=2):
                return
        except OSError:
            sleep(0.5)
    raise InstallError('the port-forward to the Ortelius API did not open')


def publish(release, url, run=subprocess.run):
    """tools/inventory_publish.py, which checks the release before posting (an identical re-post would
    wipe its SBOM), so a repeated seed changes nothing."""
    argv = [sys.executable, '-B', '-s', '-E', str(ROOT / 'tools' / 'inventory_publish.py'), '--ortelius-url', url,
            '--sbom', str(release['sbom']), '--name', release['name'], '--version', release['version'],
            '--commit', release['commit'], '--image-digest', release['imageDigest'],
            '--repository', release['repository'], '--endpoint', release['endpoint'],
            '--environment', release['environment']]
    if release.get('imageRepository'):
        argv += ['--image-repository', release['imageRepository']]
    done = run(argv, capture_output=True, text=True, check=False)
    if done.returncode != 0:
        raise InstallError('publishing %s@%s failed (exit %d): %s' % (
            release['name'], release['version'], done.returncode, (done.stderr or '').strip()[-800:]))
    log('published %s@%s' % (release['name'], release['version']))


def parser():
    p = argparse.ArgumentParser(prog='deploy/inventory-remediation/install.sh', description=__doc__.split('\n\n')[0])
    p.add_argument('command', choices=('plan', 'apply', 'status', 'uninstall'))
    p.add_argument('--platform', choices=PLATFORMS, required=True)
    p.add_argument('--components', default=','.join(COMPONENTS),
                   help='comma-separated subset of %s (default: all)' % ', '.join(COMPONENTS))
    p.add_argument('--kubectl', default=os.environ.get('AI_SDLC_KUBECTL') or 'kubectl')
    p.add_argument('--feed-origin', help='https:// origin of the simulated feed (required on kubernetes; on '
                   'OpenShift the Route\'s, derived from the cluster ingress domain)')
    p.add_argument('--ingress-namespace', default='ingress-nginx',
                   help='kubernetes: namespace of the ingress controller that fronts lightwell-sim')
    p.add_argument('--rotate-token', action='store_true',
                   help='generate a new Lightwell token for the service and the trigger (select both components)')
    p.add_argument('--trigger-namespace', default='ai-sdlc-runtime',
                   help='namespace with the installer-managed GitHub Secrets (default ai-sdlc-runtime)')
    p.add_argument('--intake-login', help='GitHub account of ai-sdlc-github-client (its actorLogin)')
    p.add_argument('--trigger-mode', choices=MODES, default='plan')
    p.add_argument('--enable-schedule', action='store_true', help='unsuspend the trigger CronJob (every 5 minutes)')
    p.add_argument('--trigger-mapping', default=str(TRIGGER_EXAMPLE / 'mapping.json'),
                   help='reviewed mapping (default: the example); policy and project manifests are taken from '
                   'next to it, then from examples/')
    p.add_argument('--ortelius-url', default=ORTELIUS_URL)
    p.add_argument('--ortelius-login', action='store_true',
                   help='trigger logs in to Ortelius (needs Secret remediation-trigger-ortelius)')
    p.add_argument('--ortelius-user', default='remediation-trigger')
    p.add_argument('--cluster-network', action='append',
                   help='the cluster service and pod networks (repeatable): required on kubernetes, read from '
                   'network.config.openshift.io on OpenShift when not given')
    p.add_argument('--cluster-domain', default='cluster.local',
                   help='the cluster DNS domain (default cluster.local), to recognise the in-cluster Ortelius URL')
    p.add_argument('--exclude-cidr', action='append', help='any other network the OSV loader must not reach')
    p.add_argument('--osv-wait-minutes', type=int, default=0,
                   help='wait this long for the initial OSV load before returning (default 0: do not wait)')
    p.add_argument('--seed', help='seed file (%s): releases and SBOMs to publish' % SEED_SCHEMA)
    p.add_argument('--output', help='plan or apply: also write the rendered manifests to this directory')
    return p


def main(argv=None, kubectl_factory=Kubectl):
    options = parser().parse_args(argv)
    chosen = [c.strip() for c in options.components.split(',') if c.strip()]
    unknown = sorted(set(chosen) - set(COMPONENTS))
    if unknown or not chosen:
        print('inventory-remediation: unknown components: %s' % ', '.join(unknown or ['(none)']), file=sys.stderr)
        return 2
    options.components = [c for c in COMPONENTS if c in chosen]
    if not HOST.fullmatch(options.cluster_domain.lower().rstrip('.')):
        print('inventory-remediation: invalid --cluster-domain', file=sys.stderr)
        return 2
    if options.osv_wait_minutes < 0:
        print('inventory-remediation: --osv-wait-minutes must be >= 0', file=sys.stderr)
        return 2
    kubectl = kubectl_factory(options.kubectl)
    try:
        with tempfile.TemporaryDirectory(prefix='ai-sdlc-inventory-remediation-') as workdir:
            installer = Installer(options, kubectl, workdir)
            if options.command == 'status':
                print(json.dumps(installer.status(), indent=1, sort_keys=True))
                return 0
            if options.command == 'uninstall':
                steps = installer.uninstall(apply=True)
            else:
                steps = installer.run(apply=options.command == 'apply')
    except InstallError as error:
        log(str(error))
        return 1
    verb = 'would' if options.command == 'plan' else 'did'
    for step in steps:
        print('%s: %s' % (verb, step))
    return 0


if __name__ == '__main__':
    sys.exit(main())
