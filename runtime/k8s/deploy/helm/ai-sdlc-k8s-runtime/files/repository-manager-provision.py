"""Reconcile the in-cluster repository manager through its REST API.

Runs as the ``provisioner`` sidecar of the repository-manager pod
(docs/operations/repository-manager.md) and talks to Nexus Repository over
the pod's loopback interface only. Every step reads the current state and
writes only what differs, so a restart, a reinstall or a periodic pass
converges on the same configuration:

1. the admin password: the first boot's generated password (the
   ``admin.password`` file Nexus writes in its data directory) is replaced by
   the installer-owned Secret's password; neither is ever printed;
2. the Community Edition terms (EULA and the mandatory telemetry
   acknowledgement), only when the operator accepted them at install;
3. the ``default`` file blob store;
4. the ``maven-central`` proxy (release policy only, strict layout, the
   configured upstream and cache ages) and the ``maven-public`` group;
5. read-only anonymous access: the anonymous user holds one role that can
   browse and read ``maven-public`` and nothing else, so nobody can deploy,
   delete or administer without the admin credential.

A marker file is written after the first complete pass; the sidecar's
readiness probe checks it, so the pod (and its Service) is ready only once
the configuration is in place. Standard library only.
"""
import base64
import json
import os
import sys
import time
import urllib.error
import urllib.request

API = '/service/rest/v1'
CONSUMER_ROLE = 'ai-sdlc-consumer'
PROXY = 'maven-central'
GROUP = 'maven-public'
BLOB_STORE = 'default'


class ProvisionError(Exception):
    """A configuration step failed; the message never carries a credential."""


def urllib_transport(method, url, headers, data, timeout=30):
    """One HTTP exchange; returns (status, body bytes). Proxies from the
    environment are ignored: the API is on loopback."""
    request = urllib.request.Request(url, data=data, method=method, headers=headers)
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    try:
        with opener.open(request, timeout=timeout) as response:
            return response.status, response.read(1 << 20)
    except urllib.error.HTTPError as error:
        return error.code, error.read(1 << 20)


class Nexus:
    def __init__(self, base, transport=urllib_transport):
        self.base = base.rstrip('/')
        self.transport = transport
        self.password = None

    def call(self, method, path, body=None, password=None, text=False, expect=(200,), anonymous=False):
        headers = {'Accept': 'application/json'}
        secret = None if anonymous else (self.password if password is None else password)
        if secret is not None:
            token = base64.b64encode(('admin:' + secret).encode()).decode()
            headers['Authorization'] = 'Basic ' + token
        data = None
        if body is not None:
            data = body.encode() if text else json.dumps(body, sort_keys=True).encode()
            headers['Content-Type'] = 'text/plain' if text else 'application/json'
        status, raw = self.transport(method, self.base + API + path, headers, data)
        if status not in expect:
            # Method, path and status only: a response body can echo input.
            raise ProvisionError('%s %s returned HTTP %d' % (method, path, status))
        if not raw:
            return status, None
        try:
            return status, json.loads(raw)
        except ValueError:
            return status, None

    def get(self, path, missing=False):
        status, value = self.call('GET', path, expect=(200, 404) if missing else (200,))
        return None if status == 404 else value


def read_secret(path):
    try:
        with open(path, encoding='utf-8') as source:
            value = source.read().strip()
    except FileNotFoundError:
        return None
    return value or None


def authenticate(api, target, initial_path):
    """Leave api authenticated as admin with the target password, replacing
    the first boot's generated password when that is still the active one."""
    status, _ = api.call('GET', '/security/users?userId=admin', password=target, expect=(200, 401, 403))
    if status == 200:
        api.password = target
        return 'unchanged'
    initial = read_secret(initial_path)
    if initial is None:
        raise ProvisionError('The admin password Secret does not match the repository manager and no first-boot '
                             'password is left; restore the Secret, or delete the repository-manager-data claim '
                             'to start over (the cache is lost)')
    status, _ = api.call('GET', '/security/users?userId=admin', password=initial, expect=(200, 401, 403))
    if status != 200:
        raise ProvisionError('Neither the admin password Secret nor the first-boot password is accepted')
    api.call('PUT', '/security/users/admin/change-password', body=target, password=initial, text=True,
             expect=(204,))
    api.password = target
    api.call('GET', '/security/users?userId=admin', expect=(200,))
    return 'replaced'


def accept_terms(api, accepted):
    """The Community Edition EULA and mandatory telemetry acknowledgement.
    Absent endpoints (another edition) need nothing."""
    changed = []
    eula = api.get('/system/eula', missing=True)
    if eula is not None and not eula.get('accepted'):
        if not accepted:
            raise ProvisionError('The Nexus Community Edition EULA is not accepted; reinstall with '
                                 '--repository-manager-accept-terms after reviewing it')
        api.call('POST', '/system/eula', body={'accepted': True, 'disclaimer': eula.get('disclaimer', '')},
                 expect=(200, 204))
        changed.append('eula')
    telemetry = api.get('/system/mandatory-telemetry-acknowledgement', missing=True)
    if telemetry is not None and not telemetry.get('acknowledgement'):
        if not accepted:
            raise ProvisionError('The Nexus Community Edition mandatory telemetry notice is not acknowledged; '
                                 'reinstall with --repository-manager-accept-terms after reviewing it')
        api.call('POST', '/system/mandatory-telemetry-acknowledgement', body={'acknowledgement': True},
                 expect=(200, 204))
        changed.append('telemetry')
    return changed


def ensure_blob_store(api):
    stores = api.get('/blobstores') or []
    if any(store.get('name') == BLOB_STORE for store in stores):
        return False
    api.call('POST', '/blobstores/file', body={'name': BLOB_STORE, 'path': BLOB_STORE}, expect=(200, 201, 204))
    return True


def proxy_body(config):
    return {
        'name': PROXY, 'online': True,
        'storage': {'blobStoreName': BLOB_STORE, 'strictContentTypeValidation': True},
        'proxy': {'remoteUrl': config['upstreamURL'], 'contentMaxAge': config['contentMaxAgeMinutes'],
                  'metadataMaxAge': config['metadataMaxAgeMinutes']},
        'negativeCache': {'enabled': True, 'timeToLive': config['negativeCacheMinutes']},
        'httpClient': {'blocked': False, 'autoBlock': True},
        # Releases only: a SNAPSHOT request is refused, never fetched.
        'maven': {'versionPolicy': 'RELEASE', 'layoutPolicy': 'STRICT', 'contentDisposition': 'INLINE'},
    }


def group_body():
    return {'name': GROUP, 'online': True,
            'storage': {'blobStoreName': BLOB_STORE, 'strictContentTypeValidation': True},
            'group': {'memberNames': [PROXY]}}


def differs(desired, current):
    """True when a desired field is absent from, or different in, current."""
    if isinstance(desired, dict):
        return not isinstance(current, dict) or any(differs(v, current.get(k)) for k, v in desired.items())
    return desired != current


def ensure_repository(api, kind, name, body):
    path = '/repositories/maven/%s/%s' % (kind, name)
    current = api.get(path, missing=True)
    if current is None:
        api.call('POST', '/repositories/maven/' + kind, body=body, expect=(200, 201, 204))
        return 'created'
    # The read representation nests some fields differently by version;
    # compare only what is written.
    if differs({k: v for k, v in body.items() if k != 'name'}, current):
        api.call('PUT', path, body=body, expect=(200, 204))
        return 'updated'
    return 'unchanged'


def consumer_role():
    return {'id': CONSUMER_ROLE, 'name': CONSUMER_ROLE,
            'description': 'ai-sdlc dependency consumers: read the maven-public group only',
            'privileges': sorted(['nx-repository-view-maven2-%s-browse' % GROUP,
                                  'nx-repository-view-maven2-%s-read' % GROUP]),
            'roles': []}


def ensure_consumer_access(api):
    changed = []
    role = consumer_role()
    current = api.get('/security/roles/' + CONSUMER_ROLE, missing=True)
    if current is None:
        api.call('POST', '/security/roles', body=role, expect=(200, 201, 204))
        changed.append('role-created')
    elif sorted(current.get('privileges') or []) != role['privileges'] or (current.get('roles') or []) != []:
        api.call('PUT', '/security/roles/' + CONSUMER_ROLE, body=role, expect=(200, 204))
        changed.append('role-updated')
    users = [u for u in (api.get('/security/users?userId=anonymous') or []) if u.get('userId') == 'anonymous']
    if len(users) != 1:
        raise ProvisionError('The anonymous user is missing')
    user = users[0]
    if (user.get('roles') or []) != [CONSUMER_ROLE] or user.get('status') != 'active':
        api.call('PUT', '/security/users/anonymous', body=dict(user, roles=[CONSUMER_ROLE], status='active'),
                 expect=(200, 204))
        changed.append('anonymous-roles')
    desired = {'enabled': True, 'userId': 'anonymous', 'realmName': 'NexusAuthorizingRealm'}
    if differs(desired, api.get('/security/anonymous')):
        api.call('PUT', '/security/anonymous', body=desired, expect=(200, 204))
        changed.append('anonymous-access')
    return changed


def provision(api, config, target, initial_path):
    """One complete, idempotent pass; returns a report without secrets."""
    report = {'admin': authenticate(api, target, initial_path)}
    report['terms'] = accept_terms(api, config['acceptTerms'])
    report['blobStoreCreated'] = ensure_blob_store(api)
    report[PROXY] = ensure_repository(api, 'proxy', PROXY, proxy_body(config))
    report[GROUP] = ensure_repository(api, 'group', GROUP, group_body())
    report['access'] = ensure_consumer_access(api)
    return report


def load_config(path):
    with open(path, encoding='utf-8') as source:
        config = json.load(source)
    expected = {'upstreamURL', 'contentMaxAgeMinutes', 'metadataMaxAgeMinutes', 'negativeCacheMinutes', 'acceptTerms'}
    if not isinstance(config, dict) or set(config) != expected:
        raise ProvisionError('Unexpected provisioning configuration')
    if not isinstance(config['upstreamURL'], str) or not config['upstreamURL'].startswith('https://'):
        raise ProvisionError('The upstream must be an HTTPS URL')
    for key in ('contentMaxAgeMinutes', 'metadataMaxAgeMinutes', 'negativeCacheMinutes'):
        if type(config[key]) is not int or config[key] < -1:
            raise ProvisionError('Invalid ' + key)
    if type(config['acceptTerms']) is not bool:
        raise ProvisionError('Invalid acceptTerms')
    return config


def wait_writable(api, deadline, sleep=time.sleep, clock=time.monotonic):
    while True:
        try:
            status, _ = api.call('GET', '/status/writable', anonymous=True, expect=(200, 503))
            if status == 200:
                return
        except (OSError, ProvisionError):
            pass
        if clock() > deadline:
            raise ProvisionError('The repository manager did not become writable')
        sleep(5)


def main(environ=os.environ, transport=urllib_transport, sleep=time.sleep, passes=None):
    base = environ.get('NEXUS_URL', 'http://127.0.0.1:8081')
    config = load_config(environ.get('PROVISION_CONFIG', '/etc/ai-sdlc/repository-manager/config.json'))
    secret_path = environ.get('ADMIN_PASSWORD_FILE', '/var/run/ai-sdlc/repository-manager-admin/password')
    initial_path = environ.get('INITIAL_PASSWORD_FILE', '/nexus-data/admin.password')
    marker = environ.get('READY_FILE', '/tmp/ready/provisioned')
    interval = int(environ.get('RECONCILE_SECONDS', '600'))
    done = 0
    while passes is None or done < passes:
        done += 1
        api = Nexus(base, transport)
        try:
            target = read_secret(secret_path)
            if target is None:
                raise ProvisionError('The admin password Secret is not mounted')
            # Nexus restarts with the pod; allow its first boot (schema
            # creation) plenty of time.
            wait_writable(api, time.monotonic() + 900, sleep)
            report = provision(api, config, target, initial_path)
            with open(marker, 'w', encoding='utf-8') as out:
                out.write('ok\n')
            print(json.dumps({'provisioned': report}, sort_keys=True), flush=True)
            delay = interval
        except (OSError, ProvisionError) as error:
            # A failed pass keeps an earlier marker: consumers keep reading a
            # configuration that was complete; the log names the step.
            print(json.dumps({'provisionError': str(error)}), file=sys.stderr, flush=True)
            delay = 30
        if passes is None or done < passes:
            sleep(delay)
    return 0


if __name__ == '__main__':
    sys.exit(main())
