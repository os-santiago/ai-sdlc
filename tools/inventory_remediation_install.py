#!/usr/bin/env python3
"""Install the inventory-driven remediation demo stack with one command (#1572).

Entry point: deploy/inventory-remediation/install.sh, which resolves the pinned kubectl
(`./install.sh tools`) and runs this module. Standard library only.

Components, applied in this order and removed in the reverse order:

- lightwell-sim: the SIMULATED Lightwell advisory service (examples/integrations/lightwell-sim)
  through deploy/inventory-remediation/lightwell-sim/<platform>. The bearer token is generated
  here and goes to the API server on stdin, into Secret lightwell-sim-token and, for the trigger,
  remediation-trigger-lightwell. It is never printed, logged or written to disk.
- ortelius: Ortelius v12 (deploy/inventory-remediation/ortelius, rendered from the pinned chart),
  its generated credentials, the database preparation and admin rotation Jobs, the first OSV load,
  then the incremental loader.
- trigger: the remediation trigger CronJob through deploy/inventory-remediation/trigger (#1573),
  its code and configuration ConfigMaps and its parameters. GitHub credentials are the
  installer-managed Secrets, referenced by name and only checked for existence.
- seed: publishes the SBOM of what production runs to Ortelius (tools/inventory_publish.py)
  through a temporary port-forward, from a seed file the operator writes.

Commands: plan (read-only; prints the steps and can write the rendered manifests), apply
(idempotent: server-side apply, generated Secrets created only when absent), status and
uninstall (only objects this installer labelled, and namespaces it owns).
"""
import argparse
import ipaddress
import json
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

ROOT = Path(__file__).resolve().parents[1]
DEPLOY = ROOT / 'deploy' / 'inventory-remediation'
TRIGGER_EXAMPLE = ROOT / 'examples' / 'integrations' / 'remediation-trigger'
COMPONENTS = ('lightwell-sim', 'ortelius', 'trigger', 'seed')
PLATFORMS = ('kubernetes', 'openshift')
MODES = ('plan', 'dry-run', 'create')
OWNER_LABEL = 'ai-sdlc.io/installed-by'
OWNER = 'inventory-remediation'
COMPONENT_LABEL = 'ai-sdlc.io/inventory-remediation-component'
FIELD_MANAGER = 'ai-sdlc-inventory-remediation'
# The same manager as examples/integrations/remediation-trigger/create-configmaps.sh, so either
# path can update the trigger's ConfigMaps without a conflict.
TRIGGER_CONFIG_MANAGER = 'ai-sdlc-remediation-trigger'
SIM_NAMESPACE = 'lightwell-sim'
ORTELIUS_NAMESPACE = 'ortelius'
ORTELIUS_URL = 'http://ortelius.ortelius.svc:8080'
PRIVATE_RANGES = [ipaddress.ip_network(c) for c in
                  ('10.0.0.0/8', '172.16.0.0/12', '192.168.0.0/16', '100.64.0.0/10', '169.254.0.0/16', '127.0.0.0/8')]
LOGIN = re.compile(r'[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})(?:\[bot\])?')
HOST = re.compile(r'(?=.{1,253}$)[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+')
NAMESPACE = re.compile(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?')
SEED_SCHEMA = 'ai-sdlc.inventory-remediation-seed/v1'
ROLLOUT_TIMEOUT = '900s'


class InstallError(Exception):
    pass


def log(message):
    print('inventory-remediation: ' + message, file=sys.stderr)


# ------------------------------------------------------------------ kubectl


class Kubectl:
    """Thin kubectl runner. Generated Secrets are sent on stdin only; argv never carries them."""

    def __init__(self, binary, run=subprocess.run, popen=subprocess.Popen):
        self.binary = binary
        self._run = run
        self._popen = popen

    def __call__(self, *args, stdin=None, check=True):
        done = self._run([self.binary, *args], input=stdin, capture_output=True, text=True, check=False)
        if check and done.returncode != 0:
            raise InstallError('kubectl %s failed: %s' % (' '.join(args[:3]), (done.stderr or '').strip()[-800:]))
        return done

    def exists(self, kind, name, namespace=None):
        args = ['get', kind, name, '-o', 'name', '--ignore-not-found']
        if namespace:
            args += ['-n', namespace]
        return bool(self(*args).stdout.strip())

    def jsonpath(self, kind, name, path, namespace=None):
        args = ['get', kind, name, '-o', 'jsonpath=' + path, '--ignore-not-found']
        if namespace:
            args += ['-n', namespace]
        return self(*args).stdout.strip()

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
    host = (parts.hostname or '')
    try:
        ipaddress.ip_address(host)
        host = ''  # a certificate for an address literal is not the supported shape
    except ValueError:
        pass
    if (parts.scheme != 'https' or not HOST.fullmatch(host) or parts.username or parts.password
            or parts.path not in ('', '/') or parts.query or parts.fragment):
        raise InstallError('--feed-origin must be an https:// origin with a DNS host and no path')
    return 'https://' + parts.netloc.lower()


def cidrs(values):
    result = []
    for value in values or []:
        try:
            result.append(ipaddress.ip_network(value, strict=True))
        except ValueError as error:
            raise InstallError('invalid CIDR %r: %s' % (value, error)) from None
    return result


def uncovered(networks):
    """The IPv4 networks that the loader's default private exceptions do not already cover."""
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


class Installer:
    def __init__(self, options, kubectl, workdir):
        self.o = options
        self.k = kubectl
        self.workdir = Path(workdir)
        self.steps = []

    # -------------------------------------------------------------- derived values

    def feed_origin(self):
        if self.o.feed_origin:
            return https_origin(self.o.feed_origin)
        if self.o.platform != 'openshift':
            raise InstallError('--feed-origin is required on kubernetes: front Service lightwell-sim/lightwell-sim '
                               'with an Ingress or Gateway whose certificate the trigger image trusts')
        domain = self.k.jsonpath('ingresses.config.openshift.io', 'cluster', '{.spec.domain}')
        if not HOST.fullmatch(domain or ''):
            raise InstallError('cannot read the cluster ingress domain; pass --feed-origin')
        # The host OpenShift assigns to Route lightwell-sim in namespace lightwell-sim.
        return 'https://lightwell-sim-%s.%s' % (SIM_NAMESPACE, domain)

    def loader_exceptions(self):
        extra = cidrs(self.o.exclude_cidr)
        if self.o.platform == 'openshift':
            raw = self.k('get', 'network.config.openshift.io', 'cluster', '-o', 'json', check=False)
            if raw.returncode == 0:
                status = json.loads(raw.stdout).get('status') or {}
                extra += cidrs(status.get('serviceNetwork') or [])
                extra += cidrs([n.get('cidr') for n in status.get('clusterNetwork') or [] if n.get('cidr')])
        return uncovered(extra)

    # -------------------------------------------------------------- renderings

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

    def render_ortelius(self, part):
        platform = DEPLOY / 'ortelius' / 'platform' / self.o.platform
        patches = []
        if part == 'base':
            exceptions = self.loader_exceptions()
            if exceptions:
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

    # -------------------------------------------------------------- secrets

    def secret_document(self, namespace, name, data, component):
        return json.dumps({'apiVersion': 'v1', 'kind': 'Secret', 'type': 'Opaque',
                           'metadata': {'name': name, 'namespace': namespace,
                                        'labels': {OWNER_LABEL: OWNER, COMPONENT_LABEL: component}},
                           'stringData': data})

    def put_secret(self, namespace, name, data, component, replace=False):
        """create (or replace) from stdin. `kubectl apply` would copy the values into the
        last-applied-configuration annotation, so it is never used for Secrets."""
        self.k('replace' if replace else 'create', '-f', '-',
               stdin=self.secret_document(namespace, name, data, component))

    def lightwell_token(self, apply):
        """One token for the service and the trigger. Kept when every Secret that needs it exists."""
        holders = [(SIM_NAMESPACE, 'lightwell-sim-token')] if 'lightwell-sim' in self.o.components else []
        if 'trigger' in self.o.components:
            holders.append((self.o.trigger_namespace, 'remediation-trigger-lightwell'))
        present = {h: self.k.exists('secret', h[1], h[0]) for h in holders}
        if present and all(present.values()) and not self.o.rotate_token:
            self.steps.append('keep the existing Lightwell token Secrets (%s)' % ', '.join('%s/%s' % h for h in holders))
            return
        if set(holders) == {(self.o.trigger_namespace, 'remediation-trigger-lightwell')} and not present[holders[0]]:
            raise InstallError('the trigger needs Secret remediation-trigger-lightwell; install it together with '
                               'lightwell-sim (--components lightwell-sim,trigger) so both get the same token')
        self.steps.append('generate one Lightwell token into %s (never printed)' % ', '.join('%s/%s' % h for h in holders))
        if apply:
            token = secrets.token_urlsafe(32)
            for namespace, name in holders:
                component = 'lightwell-sim' if namespace == SIM_NAMESPACE else 'trigger'
                self.put_secret(namespace, name, {'token': token}, component, replace=present[(namespace, name)])

    def ortelius_secrets(self, apply):
        wanted = {
            'arangodb': lambda: {'DBPassword': secrets.token_hex(20), 'DBUserName': 'root',
                                 'DBHost': 'arangodb.%s.svc.cluster.local' % ORTELIUS_NAMESPACE, 'DBPort': '8529',
                                 'DBName': 'vulnmgt'},
            'token-encryption': lambda: {'TokenEncryptionKey': secrets.token_hex(20)},
            'ortelius-admin-bootstrap': lambda: {'password': secrets.token_hex(20)},
            'ortelius-admin': lambda: {'username': 'admin', 'password': secrets.token_hex(20)},
        }
        for name, generate in wanted.items():
            if self.k.exists('secret', name, ORTELIUS_NAMESPACE):
                self.steps.append('keep Secret %s/%s' % (ORTELIUS_NAMESPACE, name))
                continue
            self.steps.append('generate Secret %s/%s (never printed)' % (ORTELIUS_NAMESPACE, name))
            if apply:
                self.put_secret(ORTELIUS_NAMESPACE, name, generate(), 'ortelius')

    # -------------------------------------------------------------- preflight

    def preflight(self):
        if self.o.platform == 'openshift' and not self.k('api-resources', '--api-group=route.openshift.io', '-o',
                                                          'name').stdout.strip():
            raise InstallError('--platform openshift but the cluster serves no route.openshift.io API')
        if 'trigger' in self.o.components:
            if not self.o.intake_login or not LOGIN.fullmatch(self.o.intake_login):
                raise InstallError('--intake-login must be the GitHub account of ai-sdlc-github-client (actorLogin)')
            if not NAMESPACE.fullmatch(self.o.trigger_namespace):
                raise InstallError('invalid --trigger-namespace')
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
        if 'seed' in self.o.components and self.o.seed:
            load_seed(self.o.seed)

    # -------------------------------------------------------------- run

    def run(self, apply):
        self.preflight()
        origin = None
        if 'lightwell-sim' in self.o.components or 'trigger' in self.o.components:
            origin = self.feed_origin()
            self.steps.append('feed origin ' + origin)
        if 'lightwell-sim' in self.o.components:
            self.sim(origin, apply)
        if 'ortelius' in self.o.components:
            self.ortelius(apply)
        if 'trigger' in self.o.components:
            self.trigger(origin, apply)
        if 'seed' in self.o.components:
            self.seed(apply)
        return self.steps

    def save(self, name, manifest):
        if self.o.output:
            out = Path(self.o.output)
            out.mkdir(parents=True, exist_ok=True)
            (out / name).write_text(manifest)

    def sim(self, origin, apply):
        manifest = self.render_sim(origin)
        self.save('lightwell-sim.yaml', manifest)
        self.steps.append('apply lightwell-sim (%s overlay) in namespace %s' % (self.o.platform, SIM_NAMESPACE))
        if apply:
            self.k.apply(manifest)
        self.lightwell_token(apply)
        if apply:
            self.k('-n', SIM_NAMESPACE, 'rollout', 'status', 'deployment/lightwell-sim', '--timeout=' + ROLLOUT_TIMEOUT)
            if self.o.platform == 'openshift':
                host = self.k.jsonpath('route', 'lightwell-sim', '{.spec.host}', SIM_NAMESPACE)
                if 'https://' + host != origin:
                    raise InstallError('Route lightwell-sim has host %s, not the expected %s; pass --feed-origin'
                                       % (host, origin))

    def ortelius(self, apply):
        base = self.render_ortelius('base')
        self.save('ortelius.yaml', base)
        # The namespace first, so the generated Secrets can be created before the workloads start.
        self.steps.append('apply namespace %s' % ORTELIUS_NAMESPACE)
        if apply:
            namespace = [d for d in base.split('\n---\n') if re.search(r'^kind: Namespace$', d, re.M)]
            self.k.apply(namespace[0] if namespace else '')
        self.ortelius_secrets(apply)
        self.steps.append('apply Ortelius (ArangoDB, API, frontend, NetworkPolicies, db-init and admin-rotate Jobs)')
        if apply:
            self.k.apply(base)
            for workload in ('statefulset/arangodb', 'deployment/ortelius', 'deployment/frontend'):
                self.k('-n', ORTELIUS_NAMESPACE, 'rollout', 'status', workload, '--timeout=' + ROLLOUT_TIMEOUT)
            for job in ('ortelius-db-init', 'ortelius-admin-rotate'):
                self.k('-n', ORTELIUS_NAMESPACE, 'wait', '--for=condition=complete', 'job/' + job, '--timeout=900s')
        cronjob = self.k.exists('cronjob', 'osvdev-job', ORTELIUS_NAMESPACE)
        if cronjob:
            self.steps.append('re-apply the incremental OSV loader CronJob (initial load already done)')
            if apply:
                self.k.apply(self.render_ortelius('osv-cronjob'))
            return
        self.steps.append('apply the initial OSV load Job, then the incremental CronJob once it completes')
        if not apply:
            self.save('ortelius-osv-initial-load.yaml', self.render_ortelius('osv-initial-load'))
            self.save('ortelius-osv-cronjob.yaml', self.render_ortelius('osv-cronjob'))
            return
        self.k.apply(self.render_ortelius('osv-initial-load'))
        if self.o.osv_wait_minutes:
            self.k('-n', ORTELIUS_NAMESPACE, 'wait', '--for=condition=complete', 'job/osvdev-initial-load',
                   '--timeout=%ds' % (60 * self.o.osv_wait_minutes))
        if self.k.jsonpath('job', 'osvdev-initial-load', '{.status.succeeded}', ORTELIUS_NAMESPACE) == '1':
            self.k.apply(self.render_ortelius('osv-cronjob'))
            self.steps.append('initial OSV load complete; incremental CronJob applied')
        else:
            self.steps.append('initial OSV load still running (about 45 minutes): run apply again after it '
                              'completes to add the incremental CronJob (status shows progress)')

    def trigger(self, origin, apply):
        if 'lightwell-sim' not in self.o.components:
            self.lightwell_token(apply)
        manifest = self.render_trigger(origin)
        configmaps = self.trigger_configmaps()
        self.save('trigger.yaml', manifest)
        self.save('trigger-configmaps.yaml', configmaps)
        self.steps.append('apply the trigger code and configuration ConfigMaps in %s (server-side, manager %s)'
                          % (self.o.trigger_namespace, TRIGGER_CONFIG_MANAGER))
        self.steps.append('apply the remediation trigger (%s overlay, mode %s, %s) in %s' % (
            self.o.platform, self.o.trigger_mode, 'scheduled' if self.o.enable_schedule else 'suspended',
            self.o.trigger_namespace))
        if apply:
            self.k.apply(configmaps, manager=TRIGGER_CONFIG_MANAGER)
            self.k.apply(manifest)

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
        if 'lightwell-sim' in self.o.components:
            report['lightwell-sim'] = {
                'ready': self.k.jsonpath('deployment', 'lightwell-sim', '{.status.readyReplicas}', SIM_NAMESPACE) or '0',
                'route': self.k.jsonpath('route', 'lightwell-sim', '{.spec.host}', SIM_NAMESPACE)
                if self.o.platform == 'openshift' else None}
        if 'ortelius' in self.o.components:
            ready = {w: self.k.jsonpath(w.split('/')[0], w.split('/')[1], '{.status.readyReplicas}',
                                        ORTELIUS_NAMESPACE) or '0'
                     for w in ('statefulset/arangodb', 'deployment/ortelius', 'deployment/frontend')}
            jobs = {j: self.k.jsonpath('job', j, '{.status.succeeded}', ORTELIUS_NAMESPACE) == '1'
                    for j in ('ortelius-db-init', 'ortelius-admin-rotate', 'osvdev-initial-load')}
            report['ortelius'] = {'ready': ready, 'jobsSucceeded': jobs,
                                  'incrementalLoader': self.k.exists('cronjob', 'osvdev-job', ORTELIUS_NAMESPACE)}
        if 'trigger' in self.o.components:
            params = self.k.jsonpath('configmap', 'remediation-trigger-params', '{.data}', self.o.trigger_namespace)
            report['trigger'] = {
                'suspend': self.k.jsonpath('cronjob', 'remediation-trigger', '{.spec.suspend}', self.o.trigger_namespace),
                'lastSchedule': self.k.jsonpath('cronjob', 'remediation-trigger', '{.status.lastScheduleTime}',
                                                self.o.trigger_namespace),
                'params': json.loads(params) if params else None}
        return report

    def uninstall(self, apply):
        if 'trigger' in self.o.components:
            selector = '%s=%s,%s=trigger' % (OWNER_LABEL, OWNER, COMPONENT_LABEL)
            self.steps.append('delete the trigger objects labelled %s in %s' % (selector, self.o.trigger_namespace))
            if apply:
                self.k('-n', self.o.trigger_namespace, 'delete', 'cronjob,networkpolicy,configmap,secret',
                       '-l', selector, '--ignore-not-found', '--wait=true')
        for component, namespace in (('ortelius', ORTELIUS_NAMESPACE), ('lightwell-sim', SIM_NAMESPACE)):
            if component not in self.o.components:
                continue
            owner = self.k.jsonpath('namespace', namespace, '{.metadata.labels.ai-sdlc\\.io/installed-by}')
            if not self.k.exists('namespace', namespace):
                self.steps.append('namespace %s is already gone' % namespace)
            elif owner != OWNER:
                self.steps.append('keep namespace %s: this installer did not create it' % namespace)
            else:
                self.steps.append('delete namespace %s (with its data)' % namespace)
                if apply:
                    self.k('delete', 'namespace', namespace, '--ignore-not-found', '--wait=true', '--timeout=600s')
        return self.steps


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
                   'OpenShift derived from the cluster ingress domain)')
    p.add_argument('--ingress-namespace', default='ingress-nginx',
                   help='kubernetes: namespace of the ingress controller that fronts lightwell-sim')
    p.add_argument('--rotate-token', action='store_true', help='generate a new Lightwell token even if one exists')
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
    p.add_argument('--exclude-cidr', action='append', help='extra network the OSV loader must not reach '
                   '(the cluster service and pod networks; read automatically on OpenShift)')
    p.add_argument('--osv-wait-minutes', type=int, default=0,
                   help='wait this long for the initial OSV load before returning (default 0: do not wait)')
    p.add_argument('--seed', help='seed file (%s): releases and SBOMs to publish' % SEED_SCHEMA)
    p.add_argument('--output', help='plan: also write the rendered manifests to this directory')
    return p


def main(argv=None, kubectl_factory=Kubectl):
    options = parser().parse_args(argv)
    chosen = [c.strip() for c in options.components.split(',') if c.strip()]
    unknown = sorted(set(chosen) - set(COMPONENTS))
    if unknown or not chosen:
        print('inventory-remediation: unknown components: %s' % ', '.join(unknown or ['(none)']), file=sys.stderr)
        return 2
    options.components = [c for c in COMPONENTS if c in chosen]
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
