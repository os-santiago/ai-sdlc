"""Model upstream presets (epic #1113, Q4).

Generate the reviewed model upstream document that `./install.sh local
--model-upstream` accepts, and (when the preset needs one) the bearer
credential file for `--model-credential-file`, without the user writing
either by hand:

- `anthropic`: the Anthropic API through its OpenAI-compatible Chat
  Completions endpoint (`https://api.anthropic.com/v1/chat/completions`) with
  an API key. The chart's native `anthropic` adapter is not selectable at
  installation: the installer's upstream document accepts only the `openai`
  adapter (model_upstream_runtime_upgrade.validate_upstream).
- `openai-compatible`: any OpenAI-compatible endpoint (HTTPS to a DNS name on
  443, or plain HTTP to a literal private address), with an optional key.
- `local-bridge`: the development model service of
  tools/local_model_service/README.md (an agent CLI such as Claude Code with
  Vertex or a subscription, used only as a completion model) listening on the
  kind bridge. The preset also writes that service's configuration and, by
  default, a random local bearer token shared by the service (`tokenFile`)
  and the gateways (`--model-credential-file`); it is not a provider key.
- `remote-bridge`: the same development model service on the operator's
  workstation, reached by a remote cluster (for example a disposable
  OpenShift cluster, epic #1141; issue #1142) through a TLS front end: a reverse
  proxy or a tunnel on a public DNS name on 443
  (tools/local_model_service/deploy/, docs/operations/remote-model-bridge.md).
  The upstream is `https://NAME/v1/chat/completions` with a bearer token that
  is required: the operator's --token-file or a new random one. The preset
  writes the credential (`remote-model-service.token`, 0600) and the service
  configuration (`remote-model-service.json`), which listens only on
  127.0.0.1:18091 and uses the same file as its `tokenFile`. Its names and
  port differ from local-bridge's, so both services can run side by side.

Every document is validated with the installer's own validator, and every
credential file is read back with the installer's own reader
(candidate_install.read_upstream_credential). Keys come from an environment
variable, a file or a no-echo prompt; they are never printed, logged, placed
on a command line or included in an error message. Credential files are
created with mode 0600 and never overwritten unless asked.

Functions for the quickstart wizard (Q1):

    build_upstream(preset, **settings) -> dict
    read_key(env=None, file=None, prompt=None) -> str | None
    write_credential(path, value, force=False) -> Path
    write_document(path, document, mode=0o644, force=False) -> Path
    bridge_service_config(**settings) -> dict
    generate(preset, output_dir, key=None, force=False, **settings) -> dict
    write_preset(preset, output_dir, force=False, **settings) -> dict   (quickstart seam)
"""
import argparse
import getpass
import ipaddress
import json
import os
from pathlib import Path
import secrets
import sys
from urllib.parse import urlsplit

import candidate_install

PRESETS = ('anthropic', 'openai-compatible', 'local-bridge', 'remote-bridge')
# The presets that also write the local model service configuration.
SERVICE_PRESETS = ('local-bridge', 'remote-bridge')
COMPLETIONS = '/v1/chat/completions'
ANTHROPIC_URL = 'https://api.anthropic.com' + COMPLETIONS
ANTHROPIC_MODEL = 'claude-opus-5-5'
ANTHROPIC_KEY_ENV = 'ANTHROPIC_API_KEY'
OPENAI_KEY_ENV = 'OPENAI_API_KEY'
BRIDGE_ADDRESS = '10.89.0.1'
BRIDGE_PORT = 18090
BRIDGE_ALIAS = 'claude-sonnet'
BRIDGE_CLI_MODEL = 'sonnet'
CREDENTIAL_SECRET = candidate_install.UPSTREAM_CREDENTIAL_SECRET
UPSTREAM_FILE = 'model-upstream.json'
CREDENTIAL_FILE = 'model-credential'
BRIDGE_CONFIG_FILE = 'local-model-service.json'
BRIDGE_TOKEN_FILE = 'local-model-service.token'
# remote-bridge: the service listens only on loopback, behind the TLS front
# end, and admits callers by token only (the service's exposure rule).
REMOTE_SERVICE_ADDRESS = '127.0.0.1'
# Its own port and file names, distinct from the kind bridge service
# (local-bridge, 18090), so both can run side by side and share a directory.
REMOTE_PORT = 18091
REMOTE_CONFIG_FILE = 'remote-model-service.json'
REMOTE_TOKEN_FILE = 'remote-model-service.token'
REMOTE_RATE_LIMIT = 60
# The service refuses shorter tokens.
MIN_SERVICE_TOKEN = 32
REMOTE_GUIDE = 'docs/operations/remote-model-bridge.md'
# The local model service bounds a whole completion, its invalid-turn retry
# included, below the gateway's per-call budget (issue #1054): it must never
# plan a retry past the deadline the gateway enforces.
BRIDGE_MARGIN_SECONDS = 10

# Windows per preset. They satisfy the installer's bounds (seconds 30-570,
# callSeconds >= max(60, seconds + 20) and <= 600, reviewCallSeconds 60-180)
# and the gateway's benchmark rule T + 20 <= window: hosted services start
# from docs/adoption.md, the bridge from the measured evaluation upstream.
WINDOWS = {
    'anthropic': {'seconds': 300, 'callSeconds': 330, 'reviewCallSeconds': 170, 'directAnswers': False},
    'openai-compatible': {'seconds': 300, 'callSeconds': 330, 'reviewCallSeconds': 170, 'directAnswers': False},
    'local-bridge': {'seconds': 250, 'callSeconds': 300, 'reviewCallSeconds': 170, 'directAnswers': True},
    'remote-bridge': {'seconds': 250, 'callSeconds': 300, 'reviewCallSeconds': 170, 'directAnswers': True},
}


def _validator():
    # Imported lazily: the runtime-upgrade module pulls in the installer.
    import model_upstream_runtime_upgrade
    return model_upstream_runtime_upgrade.validate_upstream


def _windows(preset, settings):
    windows = dict(WINDOWS[preset])
    for name in ('seconds', 'callSeconds', 'reviewCallSeconds', 'directAnswers'):
        if settings.get(name) is not None:
            windows[name] = settings[name]
    # A larger per-call ceiling needs a matching executor window.
    if settings.get('seconds') is not None and settings.get('callSeconds') is None:
        windows['callSeconds'] = max(windows['callSeconds'], windows['seconds'] + 20)
    return windows


def _endpoint(url, cidr=None):
    """url, cidr and port of an OpenAI-compatible endpoint in one of the two
    reviewed forms. The validator decides; this only derives the defaults."""
    if not isinstance(url, str) or not url:
        raise ValueError('The openai-compatible preset needs --url')
    parts = urlsplit(url)
    if parts.scheme == 'https':
        return url, '' if cidr is None else cidr, 443
    if parts.scheme == 'http':
        try:
            host = ipaddress.ip_address(parts.hostname or '')
            port = parts.port
        except ValueError:
            raise ValueError('Plain HTTP model upstreams must name a literal private address; use https for a DNS name') from None
        if port is None:
            raise ValueError('A plain HTTP model upstream URL must state its port')
        return url, cidr if cidr is not None else '%s/%d' % (host, host.max_prefixlen), port
    raise ValueError('Model upstream URL must use https or http')


def credential_name(preset):
    """The credential file name a preset writes under its output directory."""
    return {'local-bridge': BRIDGE_TOKEN_FILE, 'remote-bridge': REMOTE_TOKEN_FILE}.get(preset, CREDENTIAL_FILE)


def config_name(preset):
    """The service configuration file name of a service preset."""
    return REMOTE_CONFIG_FILE if preset == 'remote-bridge' else BRIDGE_CONFIG_FILE


def _remote_endpoint(url):
    """The remote-bridge URL: HTTPS only, egress on the chart's public 443
    rule (no cidr). The validator checks the DNS name and port."""
    if not isinstance(url, str) or not url or urlsplit(url).scheme != 'https':
        raise ValueError('The remote-bridge preset needs --url https://NAME/v1/chat/completions: one public DNS name '
                         'on port 443 with a publicly trusted certificate (see ' + REMOTE_GUIDE + ')')
    return url, '', 443


def build_upstream(preset, *, url=None, model=None, cidr=None, bridge_address=BRIDGE_ADDRESS, port=BRIDGE_PORT,
                   credential=False, seconds=None, callSeconds=None, reviewCallSeconds=None, directAnswers=None,
                   maxRequestBytes=None, omitSamplingParameters=None):
    """The validated upstream document of one preset.

    credential: whether the gateways send a bearer token. It names the
    installer-owned Secret, so later runs without --model-credential-file
    keep the installed token. Required for `anthropic`. maxRequestBytes
    declares the upstream's largest request body (for example a proxy in
    front of it that accepts less than the gateways' 144 KiB); omitted when
    None, so the document stays as before. cidr is one address, or a list
    of the private addresses an HTTPS name resolves to (#1603);
    omitSamplingParameters (True) never sends temperature, for models that
    refuse it, and is omitted otherwise."""
    if preset not in PRESETS:
        raise ValueError('Unknown model preset; choose one of ' + ', '.join(PRESETS))
    settings = {'seconds': seconds, 'callSeconds': callSeconds, 'reviewCallSeconds': reviewCallSeconds,
                'directAnswers': directAnswers}
    if preset == 'anthropic':
        if not credential:
            raise ValueError('The anthropic preset needs an API key')
        url, cidr, endpoint_port = ANTHROPIC_URL, '', 443
        model = model or ANTHROPIC_MODEL
    elif preset == 'openai-compatible':
        url, cidr, endpoint_port = _endpoint(url, cidr)
        if not model:
            raise ValueError('The openai-compatible preset needs --model')
    elif preset == 'remote-bridge':
        if not credential:
            raise ValueError('The remote-bridge preset needs a bearer token: the service is reachable from the internet')
        url, cidr, endpoint_port = _remote_endpoint(url)
        model = model or BRIDGE_ALIAS
    else:
        address = ipaddress.ip_address(bridge_address)
        host = '[%s]' % address if address.version == 6 else str(address)
        if type(port) is not int:
            raise ValueError('The local bridge port must be an integer')
        url = 'http://%s:%d%s' % (host, port, COMPLETIONS)
        cidr, endpoint_port = '%s/%d' % (address, address.max_prefixlen), port
        model = model or BRIDGE_ALIAS
    document = {'adapter': 'openai', 'url': url, 'model': model, 'cidr': cidr, 'port': endpoint_port}
    document.update(_windows(preset, settings))
    document['credentialSecret'] = CREDENTIAL_SECRET if credential else ''
    if maxRequestBytes is not None:
        document['maxRequestBytes'] = maxRequestBytes
    if omitSamplingParameters:
        document['omitSamplingParameters'] = True
    return _validator()(document)


def read_key(env=None, file=None, prompt=None, environ=None, stdin=None):
    """One credential from exactly one source: an environment variable name,
    a file, or a no-echo prompt (only on a terminal). None when no source is
    given or the variable is unset. The value is validated by the installer's
    reader and never appears in an error."""
    environ = os.environ if environ is None else environ
    stdin = sys.stdin if stdin is None else stdin
    if file is not None:
        return candidate_install.read_upstream_credential(file)
    value = None
    if env and environ.get(env):
        value = environ[env]
    elif prompt:
        if not stdin.isatty():
            raise ValueError('No terminal to prompt for the key; set the environment variable or pass a key file')
        # An empty answer means no key (an endpoint that needs none).
        value = getpass.getpass(prompt) or None
    if value is None:
        return None
    return _checked(value)


def _checked(value):
    raw = value.encode('utf-8', 'replace') if isinstance(value, str) else bytes(value)
    if raw.endswith(b'\n'):
        raw = raw[:-1]
    if (not 0 < len(raw) <= candidate_install.MAX_UPSTREAM_CREDENTIAL_BYTES
            or any(not 0x21 <= byte <= 0x7e for byte in raw)):
        raise ValueError('Invalid model service credential: one printable ASCII token of at most 4096 bytes required')
    return raw.decode('ascii')


def _refuse_existing(path, force):
    if path.is_symlink():
        raise ValueError('Refusing to write through a symbolic link: ' + str(path))
    if path.exists() and not force:
        raise ValueError('Refusing to overwrite ' + str(path) + '; add --force')


def _write(path, data, mode, force):
    """Write a new file created with mode (never wider), atomically replacing
    an existing one only with force. The temporary file is created with the
    final mode, so the value is never readable by others, even briefly."""
    path = Path(path)
    _refuse_existing(path, force)
    path.parent.mkdir(parents=True, mode=0o700, exist_ok=True)
    temporary = path.with_name('.%s.%s.tmp' % (path.name, secrets.token_hex(4)))
    descriptor = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, 'O_NOFOLLOW', 0), mode)
    try:
        with os.fdopen(descriptor, 'wb') as stream:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        os.chmod(temporary, mode)
        if force:
            _refuse_existing(path, force)
            os.replace(temporary, path)
        else:
            # Publish without replacement: link() fails if another writer
            # created the destination after the check above.
            try:
                os.link(temporary, path)
            except FileExistsError:
                raise ValueError('Refusing to overwrite ' + str(path) + '; add --force') from None
            temporary.unlink()
    except BaseException:
        temporary.unlink(missing_ok=True)
        raise
    return path


def write_credential(path, value, force=False):
    """Write one credential file (mode 0600) and read it back with the
    installer's reader, so `--model-credential-file` accepts it."""
    path = _write(path, (_checked(value) + '\n').encode('ascii'), 0o600, force)
    candidate_install.read_upstream_credential(path)
    return path


def write_document(path, document, mode=0o644, force=False):
    """Write one JSON document (sorted keys, trailing newline)."""
    return _write(path, (json.dumps(document, indent=2, sort_keys=True) + '\n').encode(), mode, force)


def bridge_service_config(*, address=BRIDGE_ADDRESS, port=BRIDGE_PORT, upstream_seconds=WINDOWS['local-bridge']['seconds'],
                          alias=BRIDGE_ALIAS, cli_model=BRIDGE_CLI_MODEL, binary='claude', token_file=None,
                          allowed_clients=(), concurrency=2, environment=(), environment_values=None, rate_limit=None):
    """The local model service configuration
    (tools/local_model_service/README.md) behind the local-bridge preset.

    It listens only on the bridge address, accepts the gateways by token
    and/or client address, and bounds a completion below the gateway budget.
    environment names host variables to pass (for example
    CLAUDE_CODE_USE_VERTEX); environment_values are literal values. Neither
    may hold a credential: the service config is not a secret store."""
    address = str(ipaddress.ip_address(address))
    clients = [str(ipaddress.ip_address(c)) for c in allowed_clients]
    if token_file is None and not clients:
        raise ValueError('The local model service needs a token file or allowed client addresses')
    if type(upstream_seconds) is not int or upstream_seconds - BRIDGE_MARGIN_SECONDS < 30:
        raise ValueError('The local bridge upstream window is too short')
    config = {'address': address, 'port': port, 'binary': binary,
              'seconds': upstream_seconds - BRIDGE_MARGIN_SECONDS, 'concurrency': concurrency,
              'models': {alias: cli_model}, 'structuredOutput': True}
    if token_file is not None:
        config['tokenFile'] = str(Path(token_file).resolve())
    if clients:
        config['allowedClients'] = clients
    if environment:
        config['environment'] = list(environment)
    if environment_values:
        config['environmentValues'] = dict(environment_values)
    if rate_limit is not None:
        config['rateLimitPerMinute'] = rate_limit
    return config


def _check_bridge_config(path):
    """Validate the written service config with the service's own loader."""
    sys.path.insert(0, str(Path(__file__).resolve().parent / 'local_model_service'))
    try:
        import agent_cli_openai_service as service
    finally:
        sys.path.pop(0)
    try:
        service.load_config(path)
    except RuntimeError as error:
        # The service's own messages name a rule, never the token.
        raise ValueError(str(error)) from None
    except (ValueError, KeyError, OSError) as error:
        raise ValueError('Invalid local model service configuration: ' + type(error).__name__) from None


def generate(preset, output_dir, key=None, force=False, *, bridge_token=True, bridge_clients=(), binary='claude',
             cli_model=BRIDGE_CLI_MODEL, environment=(), environment_values=None, service_port=REMOTE_PORT, **settings):
    """Write the preset's files under output_dir and return a public summary:

        {'preset', 'upstream': path, 'credential': path | None,
         'bridgeConfig': path | None, 'document': upstream document,
         'installArgs': [...flags for ./install.sh local/plan...],
         'notes': [...]}

    key is the provider key (anthropic: required; openai-compatible:
    optional). For local-bridge, bridge_token generates a random local token
    (never a provider key) shared by the service and the gateways. For
    remote-bridge, key is the service token (at least 32 characters; a
    random one when None), and service_port is the service's loopback port
    behind the TLS front end. The summary never contains a key or token."""
    output = Path(output_dir)
    # Refuse before writing anything, so a partial set of files never remains.
    names = [UPSTREAM_FILE] + {'anthropic': [CREDENTIAL_FILE], 'openai-compatible': [CREDENTIAL_FILE],
                               'local-bridge': [BRIDGE_TOKEN_FILE, BRIDGE_CONFIG_FILE],
                               'remote-bridge': [REMOTE_TOKEN_FILE, REMOTE_CONFIG_FILE]}.get(preset, [])
    for name in names:
        _refuse_existing(output / name, force)
    if preset == 'local-bridge':
        if key is not None:
            raise ValueError('The local-bridge preset takes no provider key: the agent CLI keeps its own credentials')
        key = secrets.token_urlsafe(32) if bridge_token else None
    if preset == 'remote-bridge':
        if type(service_port) is not int or not 1 <= service_port <= 65535:
            raise ValueError('The remote-bridge service port must be an integer from 1 to 65535')
        key = secrets.token_urlsafe(32) if key is None else _checked(key)
        if len(key) < MIN_SERVICE_TOKEN:
            raise ValueError('The remote-bridge token must be at least %d characters (for example: python3 -c '
                             '"import secrets; print(secrets.token_urlsafe(32))")' % MIN_SERVICE_TOKEN)
    document = build_upstream(preset, credential=key is not None, **settings)
    credential_path = output / credential_name(preset)
    config = credential = bridge = None
    if preset == 'local-bridge':
        # Composed (and so refused) before any file is written.
        parts = urlsplit(document['url'])
        config = bridge_service_config(address=parts.hostname, port=document['port'],
                                       upstream_seconds=document['seconds'], alias=document['model'],
                                       cli_model=cli_model, binary=binary,
                                       token_file=credential_path if key is not None else None,
                                       allowed_clients=bridge_clients, environment=environment,
                                       environment_values=environment_values)
    elif preset == 'remote-bridge':
        config = bridge_service_config(address=REMOTE_SERVICE_ADDRESS, port=service_port,
                                       upstream_seconds=document['seconds'], alias=document['model'],
                                       cli_model=cli_model, binary=binary, token_file=credential_path,
                                       environment=environment, environment_values=environment_values,
                                       rate_limit=REMOTE_RATE_LIMIT)
    if key is not None:
        credential = write_credential(credential_path, key, force)
    upstream = write_document(output / UPSTREAM_FILE, document, force=force)
    if config is not None:
        bridge = write_document(output / config_name(preset), config, mode=0o600, force=force)
        _check_bridge_config(bridge)
    notes = preset_notes(preset, document, bridge, environment)
    args = ['--model-upstream', str(upstream)]
    if credential is not None:
        args += ['--model-credential-file', str(credential)]
    return {'preset': preset, 'upstream': str(upstream), 'credential': str(credential) if credential else None,
            'bridgeConfig': str(bridge) if bridge else None, 'document': document, 'installArgs': args,
            'notes': notes}


def write_preset(preset, output_dir, force=False, environ=None, stdin=None, **settings):
    """The quickstart seam (Q1): the preset's files under output_dir, as
    {'modelUpstream': Path, 'modelCredentialFile': Path | None, 'bridgeConfig': Path | None, 'notes': [...]}.

    The key comes from ANTHROPIC_API_KEY / OPENAI_API_KEY or a no-echo prompt
    on a terminal. A rerun reuses what an earlier run wrote: a complete set is
    returned as is, and an interrupted set is completed with its existing
    credential (never replaced). Files written for another selection (another
    preset, endpoint or model) are refused, unchanged, unless force.
    openai-compatible needs url= and model= (or the model-upstream command).
    remote-bridge needs url= and takes token_file= (the operator's service
    token); without it, a random token is generated once and reused."""
    output = Path(output_dir)
    if preset == 'remote-bridge':
        return _write_remote_preset(output, force, **settings)
    if preset == 'openai-compatible' and not (settings.get('url') and settings.get('model')):
        raise ValueError('The openai-compatible preset needs an endpoint and model: run ./install.sh model-upstream '
                         'openai-compatible --url URL --model MODEL and pass --model-upstream')
    upstream = output / UPSTREAM_FILE
    credential_path = output / (BRIDGE_TOKEN_FILE if preset == 'local-bridge' else CREDENTIAL_FILE)
    bridge_path = output / BRIDGE_CONFIG_FILE
    key = None
    if credential_path.is_symlink():
        # Checked with lstat before anything reads the credential.
        raise ValueError('Refusing to read a credential through a symbolic link: ' + str(credential_path))
    if not force and credential_path.is_file():
        key = candidate_install.read_upstream_credential(credential_path)
    if not force and upstream.is_file():
        try:
            existing = _validator()(json.loads(upstream.read_text()))
        except (ValueError, json.JSONDecodeError):
            raise ValueError('The existing ' + str(upstream) + ' is not a valid upstream document; '
                             'remove it or pass force') from None
        expected = build_upstream(preset, credential=bool(existing['credentialSecret']) or preset == 'anthropic',
                                  **settings)
        if existing != expected or bool(existing['credentialSecret']) != (key is not None):
            raise ValueError('The files in ' + str(output) + ' were generated for another model selection; '
                             'remove them or choose another directory')
        if preset != 'local-bridge' or bridge_path.is_file():
            if preset == 'local-bridge':
                _check_bridge_config(bridge_path)
            report = public_report(output, preset)
            return {'modelUpstream': upstream, 'modelCredentialFile': credential_path if key is not None else None,
                    'bridgeConfig': bridge_path if preset == 'local-bridge' else None, 'notes': report['notes']}
    if key is None and preset in ('anthropic', 'openai-compatible'):
        name = ANTHROPIC_KEY_ENV if preset == 'anthropic' else OPENAI_KEY_ENV
        stdin = sys.stdin if stdin is None else stdin
        key = read_key(env=name, environ=environ, stdin=stdin,
                       prompt='API key for the model service (not echoed): ' if stdin.isatty() else None)
        if key is None and preset == 'anthropic':
            raise ValueError('The anthropic preset needs a key: set %s or run on a terminal' % name)
    # An interrupted earlier run: complete the set around its existing
    # credential (rewritten with the same value) without asking again.
    resume = not force and any(p.exists() for p in (upstream, credential_path, bridge_path))
    if preset == 'local-bridge':
        bridge_settings = {k: settings.pop(k) for k in ('bridge_clients', 'binary', 'cli_model', 'environment',
                                                         'environment_values') if k in settings}
        if key is not None and resume:
            summary = _generate_with_token(output, key, bridge_settings, settings)
        else:
            summary = generate(preset, output, force=force or resume, **bridge_settings, **settings)
    else:
        summary = generate(preset, output, key=key, force=force or resume, **settings)
    return {'modelUpstream': Path(summary['upstream']),
            'modelCredentialFile': Path(summary['credential']) if summary['credential'] else None,
            'bridgeConfig': Path(summary['bridgeConfig']) if summary['bridgeConfig'] else None,
            'notes': summary['notes']}


def _remote_token(token_file):
    """The operator's service token from token_file, refused (without its
    value) when shorter than the service accepts."""
    key = candidate_install.read_upstream_credential(token_file)
    if len(key) < MIN_SERVICE_TOKEN:
        raise ValueError('The remote-bridge token must be at least %d characters (for example: python3 -c '
                         '"import secrets; print(secrets.token_urlsafe(32))")' % MIN_SERVICE_TOKEN)
    return key


# Service settings a rerun keeps from the existing configuration, with the
# command-line flag that sets each one.
REMOTE_SERVICE_FLAGS = {'service_port': '--bridge-port', 'binary': '--binary', 'cli_model': '--cli-model',
                        'environment': '--pass-env', 'environment_values': 'environmentValues'}


def ignored_service_settings(config, alias, bridge_settings):
    """The flags of bridge_settings whose value differs from the existing
    service configuration (so a rerun that keeps it ignores them), as sorted
    flag names. Values are never returned: environment_values may be
    sensitive enough not to print."""
    current = {'service_port': config.get('port'), 'binary': config.get('binary'),
               'cli_model': (config.get('models') or {}).get(alias),
               'environment': list(config.get('environment') or ()),
               'environment_values': dict(config.get('environmentValues') or {})}
    ignored = set()
    for name, value in bridge_settings.items():
        if name not in REMOTE_SERVICE_FLAGS or value is None:
            continue
        if name == 'environment':
            value = list(value)
        elif name == 'environment_values':
            value = dict(value)
        if value != current[name]:
            ignored.add(REMOTE_SERVICE_FLAGS[name])
    return sorted(ignored)


def _load_json_object(path):
    try:
        value = json.loads(Path(path).read_text())
    except (ValueError, OSError):
        raise ValueError('Invalid local model service configuration: ' + str(path)) from None
    if not isinstance(value, dict):
        raise ValueError('Invalid local model service configuration: ' + str(path))
    return value


def _replace_service_config(config_path, document, credential_path, bridge_settings):
    """Rewrite the remote service configuration from bridge_settings (the
    defaults for the others), keeping the set's token. The new document is
    validated beside the old one before it replaces it."""
    port = bridge_settings.get('service_port', REMOTE_PORT)
    if type(port) is not int or not 1 <= port <= 65535:
        raise ValueError('The remote-bridge service port must be an integer from 1 to 65535')
    config = bridge_service_config(address=REMOTE_SERVICE_ADDRESS, port=port, upstream_seconds=document['seconds'],
                                   alias=document['model'],
                                   cli_model=bridge_settings.get('cli_model') or BRIDGE_CLI_MODEL,
                                   binary=bridge_settings.get('binary') or 'claude', token_file=credential_path,
                                   environment=bridge_settings.get('environment') or (),
                                   environment_values=bridge_settings.get('environment_values'),
                                   rate_limit=REMOTE_RATE_LIMIT)
    candidate = config_path.with_name('.%s.%s.new' % (config_path.name, secrets.token_hex(4)))
    try:
        write_document(candidate, config, mode=0o600)
        _check_bridge_config(candidate)
        _refuse_existing(config_path, True)
        os.replace(candidate, config_path)
    finally:
        candidate.unlink(missing_ok=True)
    return config_path


def _write_remote_preset(output, force=False, *, url=None, token_file=None, regenerate_service_config=False,
                         **settings):
    """The quickstart seam for remote-bridge. The token comes from
    token_file (the operator's, re-read on every run, so a rotated token is
    picked up), else from an earlier run's credential, else a new random one.
    Files written for another URL or model are refused unless force. A
    complete earlier set is reused as is: the service configuration (and any
    edit to it, such as provider variables) is kept, a note names every
    service setting passed now that differs from it (and so is ignored), and
    only a token_file whose value changed is copied into the set, after the
    kept configuration validates. regenerate_service_config rewrites the
    service configuration from the settings passed now (edits are lost),
    keeping the set's token unless token_file is given."""
    if not url:
        raise ValueError('The remote-bridge preset needs the public endpoint: pass --model-url '
                         'https://NAME/v1/chat/completions (see ' + REMOTE_GUIDE + ')')
    bridge_settings = {k: settings.pop(k) for k in ('binary', 'cli_model', 'environment', 'environment_values',
                                                     'service_port') if k in settings}
    upstream, credential_path = output / UPSTREAM_FILE, output / REMOTE_TOKEN_FILE
    if credential_path.is_symlink():
        raise ValueError('Refusing to read a credential through a symbolic link: ' + str(credential_path))
    key = _remote_token(token_file) if token_file is not None else None
    if not force and upstream.is_file():
        try:
            existing = _validator()(json.loads(upstream.read_text()))
        except (ValueError, json.JSONDecodeError):
            raise ValueError('The existing ' + str(upstream) + ' is not a valid upstream document; '
                             'remove it or pass force') from None
        if existing != build_upstream('remote-bridge', url=url, credential=True, **settings):
            raise ValueError('The files in ' + str(output) + ' were generated for another model selection; '
                             'remove them or choose another directory')
    config_path = output / REMOTE_CONFIG_FILE
    if config_path.is_symlink():
        raise ValueError('Refusing to read a service configuration through a symbolic link: ' + str(config_path))
    if not force and upstream.is_file() and credential_path.is_file() and config_path.is_file():
        document = _validator()(json.loads(upstream.read_text()))
        if regenerate_service_config:
            _replace_service_config(config_path, document, credential_path, bridge_settings)
            notes = ['Regenerated ' + str(config_path) + ' from the settings of this run; earlier edits to it '
                     'are replaced. Restart the service to apply it.']
        else:
            # Validate the kept configuration before anything in the set changes.
            _check_bridge_config(config_path)
            ignored = ignored_service_settings(_load_json_object(config_path), document['model'], bridge_settings)
            notes = []
            if ignored:
                notes.append('Kept the existing service configuration ' + str(config_path) + ' (including your '
                             'edits); these settings differ from it and were ignored: ' + ', '.join(ignored)
                             + '. Edit the file, or rewrite it from the flags with: ./install.sh model-upstream '
                             'remote-bridge --output-dir ' + str(output) + ' --url ' + url
                             + ' --regenerate-service-config [flags].')
        if key is not None and key != candidate_install.read_upstream_credential(credential_path):
            write_credential(credential_path, key, force=True)
            notes.append('Copied the token of ' + str(token_file) + ' into ' + str(credential_path)
                         + ': restart the service so it uses it, then refresh the cluster credential with '
                         '--refresh-model-credential (quickstart never replaces it; ' + REMOTE_GUIDE
                         + '#token-rotation).')
        return {'modelUpstream': upstream, 'modelCredentialFile': credential_path, 'bridgeConfig': None,
                'serviceConfig': config_path,
                'notes': notes + preset_notes('remote-bridge', document, config_path)}
    if regenerate_service_config and not force:
        raise ValueError('--regenerate-service-config needs a complete earlier set in ' + str(output)
                         + ' (model-upstream.json, ' + REMOTE_TOKEN_FILE + ' and ' + REMOTE_CONFIG_FILE + ')')
    if key is None and not force and credential_path.is_file():
        key = candidate_install.read_upstream_credential(credential_path)
    resume = not force and any(p.exists() for p in (upstream, credential_path, config_path))
    summary = generate('remote-bridge', output, key=key, force=force or resume, url=url, **bridge_settings, **settings)
    return {'modelUpstream': Path(summary['upstream']), 'modelCredentialFile': Path(summary['credential']),
            'bridgeConfig': None, 'serviceConfig': Path(summary['bridgeConfig']), 'notes': summary['notes']}


def _generate_with_token(output, token, bridge_settings, settings):
    """Complete an interrupted local-bridge set around its existing token."""
    document = build_upstream('local-bridge', credential=True, **settings)
    parts = urlsplit(document['url'])
    credential = output / BRIDGE_TOKEN_FILE
    config = bridge_service_config(address=parts.hostname, port=document['port'], upstream_seconds=document['seconds'],
                                   alias=document['model'], cli_model=bridge_settings.get('cli_model', BRIDGE_CLI_MODEL),
                                   binary=bridge_settings.get('binary', 'claude'), token_file=credential,
                                   allowed_clients=bridge_settings.get('bridge_clients', ()),
                                   environment=bridge_settings.get('environment', ()),
                                   environment_values=bridge_settings.get('environment_values'))
    write_credential(credential, token, force=True)
    upstream = write_document(output / UPSTREAM_FILE, document, force=True)
    bridge = write_document(output / BRIDGE_CONFIG_FILE, config, mode=0o600, force=True)
    _check_bridge_config(bridge)
    return {'upstream': str(upstream), 'credential': str(credential), 'bridgeConfig': str(bridge),
            'notes': preset_notes('local-bridge', document, bridge, bridge_settings.get('environment', ()))}


def preset_notes(preset, document, bridge=None, environment=()):
    """Next steps for a generated preset (no credential value)."""
    notes = []
    if preset == 'local-bridge':
        notes.append('Start the local model service before installing: python3 '
                     'tools/local_model_service/agent_cli_openai_service.py --config ' + str(bridge))
        notes.append('The service listens only on the kind bridge ' + document['url'].split('/v1/')[0]
                     + ', which exists only with the container network "kind": create it first (for example '
                     '"podman network create kind --subnet 10.89.0.0/24") or pass --bridge-address with the gateway '
                     'of the existing kind network. The installer probes the service before it creates the cluster.')
        if 'CLAUDE_CODE_USE_VERTEX' not in (environment or ()):
            notes.append('The service gives the CLI a minimal environment: for Vertex, pass --pass-env '
                         'CLAUDE_CODE_USE_VERTEX, ANTHROPIC_VERTEX_PROJECT_ID, CLOUD_ML_REGION and '
                         'GOOGLE_APPLICATION_CREDENTIALS.')
    if preset == 'remote-bridge':
        notes.append('Start the local model service on loopback before installing: python3 '
                     'tools/local_model_service/agent_cli_openai_service.py --config ' + str(bridge)
                     + ' (it uses the credential file as its tokenFile; never pass it to anyone else)')
        notes.append('Publish it as ' + document['url'].split('/v1/')[0] + ' with TLS on 443 (Caddy with ACME or a '
                     'tunnel; tools/local_model_service/deploy/) and restrict the callers to the cluster egress '
                     'addresses: ' + REMOTE_GUIDE)
        notes.append('Every completion is billed to the provider account of the agent CLI on this host: keep the '
                     'rate limit, rotate the token after the evaluation and tear the exposure down when done.')
        if 'CLAUDE_CODE_USE_VERTEX' not in (environment or ()):
            notes.append('The service gives the CLI a minimal environment: for Vertex, pass --pass-env '
                         'CLAUDE_CODE_USE_VERTEX, ANTHROPIC_VERTEX_PROJECT_ID, CLOUD_ML_REGION and '
                         'GOOGLE_APPLICATION_CREDENTIALS.')
    if preset == 'anthropic':
        notes.append('Uses the Anthropic OpenAI-compatible endpoint; the gateway benchmark must fit '
                     'T + 20 <= reviewCallSeconds (' + str(document['reviewCallSeconds'])
                     + ' s). If the model is too slow to be reviewed, choose a faster model with --model.')
    return notes


def main(argv=None):
    parser = argparse.ArgumentParser(prog='install.sh model-upstream',
                                     description='Generate a reviewed model upstream document and credential file.')
    parser.add_argument('preset', choices=PRESETS)
    parser.add_argument('--output-dir', type=Path, default=Path('.'),
                        help='Directory for model-upstream.json and the credential file (default: current directory)')
    parser.add_argument('--model', help='Model sent upstream (anthropic default %s; local-bridge alias default %s)'
                        % (ANTHROPIC_MODEL, BRIDGE_ALIAS))
    parser.add_argument('--url', help='openai-compatible: https://HOST/v1/chat/completions (or under a provider '
                        'prefix, such as https://HOST/oai/v1/chat/completions) or '
                        'http://PRIVATE-ADDRESS:PORT/v1/chat/completions; remote-bridge: the public '
                        'https://NAME/v1/chat/completions of the TLS front end')
    parser.add_argument('--token-file', type=Path,
                        help='remote-bridge: the service bearer token (one line, at least %d characters); default: '
                        'a new random token' % MIN_SERVICE_TOKEN)
    parser.add_argument('--cidr', action='append',
                        help='openai-compatible HTTPS: a private address/32 the name resolves to (repeatable, up to '
                        '8: list every address of a load-balanced name)')
    parser.add_argument('--omit-sampling-parameters', action='store_true', default=None,
                        help='Never send temperature upstream (for models that refuse it); recorded as '
                        'omitSamplingParameters')
    parser.add_argument('--key-env', help='Environment variable holding the key (default %s for anthropic, %s for '
                        'openai-compatible)' % (ANTHROPIC_KEY_ENV, OPENAI_KEY_ENV))
    parser.add_argument('--key-file', type=Path, help='File holding the key (one token)')
    parser.add_argument('--no-key', action='store_true', help='openai-compatible: the endpoint needs no key')
    parser.add_argument('--bridge-address', default=BRIDGE_ADDRESS)
    parser.add_argument('--bridge-port', type=int,
                        help='local-bridge: the bridge port (default %d); remote-bridge: the service loopback port '
                        '(default %d, beside a kind bridge service on %d)' % (BRIDGE_PORT, REMOTE_PORT, BRIDGE_PORT))
    parser.add_argument('--bridge-client', action='append', default=[],
                        help='local-bridge: also admit this client address (for example the kind node)')
    parser.add_argument('--no-bridge-token', action='store_true',
                        help='local-bridge: admit clients by address only (requires --bridge-client)')
    parser.add_argument('--binary', default='claude', help='local-bridge, remote-bridge: agent CLI binary')
    parser.add_argument('--cli-model', default=BRIDGE_CLI_MODEL,
                        help='local-bridge, remote-bridge: CLI model the alias maps to')
    parser.add_argument('--pass-env', action='append', default=[],
                        help='local-bridge, remote-bridge: host variable the service passes to the CLI (for example CLAUDE_CODE_USE_VERTEX)')
    parser.add_argument('--seconds', type=int)
    parser.add_argument('--call-seconds', type=int)
    parser.add_argument('--review-call-seconds', type=int)
    parser.add_argument('--max-request-bytes', type=int,
                        help='The upstream\'s largest request body in bytes (32768-16777216), when a proxy in front '
                        'of it accepts less than the gateways\' 144 KiB; recorded as maxRequestBytes')
    parser.add_argument('--direct-answers', action=argparse.BooleanOptionalAction, default=None,
                        help='Send chat_template_kwargs.enable_thinking=false (llama.cpp, vLLM)')
    parser.add_argument('--force', action='store_true', help='Replace existing files')
    parser.add_argument('--regenerate-service-config', action='store_true',
                        help='remote-bridge: rewrite only the existing remote-model-service.json from --bridge-port, '
                        '--binary, --cli-model and --pass-env (edits to it are replaced), keeping the upstream and the '
                        'token (or copying --token-file)')
    args = parser.parse_args(argv)
    windows = {'seconds': args.seconds, 'callSeconds': args.call_seconds,
               'reviewCallSeconds': args.review_call_seconds, 'directAnswers': args.direct_answers}
    if args.max_request_bytes is not None:
        windows['maxRequestBytes'] = args.max_request_bytes
    if args.omit_sampling_parameters:
        windows['omitSamplingParameters'] = True
    # One --cidr keeps the single-string form; several become a list.
    cidr = args.cidr[0] if args.cidr and len(args.cidr) == 1 else args.cidr
    key = None
    extra_notes = None
    if args.regenerate_service_config and (args.preset != 'remote-bridge' or args.force):
        raise ValueError('--regenerate-service-config applies only to the remote-bridge preset, without --force')
    if args.token_file is not None and args.preset != 'remote-bridge':
        raise ValueError('--token-file applies only to the remote-bridge preset')
    if args.preset == 'remote-bridge' and (args.key_file or args.key_env or args.no_key or args.cidr
                                           or args.bridge_client or args.no_bridge_token
                                           or args.bridge_address != BRIDGE_ADDRESS):
        raise ValueError('The remote-bridge preset takes --url, --token-file and --bridge-port: it always sends a '
                         'token and its service listens only on loopback')
    if args.preset == 'anthropic' and args.no_key:
        raise ValueError('The anthropic preset needs an API key')
    if args.preset in ('anthropic', 'openai-compatible') and not args.no_key:
        name = args.key_env or (ANTHROPIC_KEY_ENV if args.preset == 'anthropic' else OPENAI_KEY_ENV)
        # Prompt only on a terminal; an unattended run takes the variable or the file.
        prompt = 'API key for the model service (not echoed): ' if sys.stdin.isatty() else None
        key = read_key(env=name, file=args.key_file, prompt=prompt)
        if key is None and args.preset == 'anthropic':
            raise ValueError('The anthropic preset needs a key: set %s, pass --key-file or run on a terminal' % name)
    if args.preset == 'local-bridge':
        summary = generate(args.preset, args.output_dir, force=args.force, bridge_token=not args.no_bridge_token,
                           bridge_clients=args.bridge_client, binary=args.binary, cli_model=args.cli_model,
                           environment=args.pass_env, model=args.model, bridge_address=args.bridge_address,
                           port=args.bridge_port if args.bridge_port is not None else BRIDGE_PORT, **windows)
    elif args.preset == 'remote-bridge' and args.regenerate_service_config:
        summary = _write_remote_preset(args.output_dir, url=args.url, token_file=args.token_file,
                                       regenerate_service_config=True, binary=args.binary, cli_model=args.cli_model,
                                       environment=args.pass_env,
                                       service_port=args.bridge_port if args.bridge_port is not None else REMOTE_PORT,
                                       model=args.model, **windows)
        extra_notes = list(summary['notes'])
    elif args.preset == 'remote-bridge':
        if not args.force and (args.output_dir / REMOTE_CONFIG_FILE).exists():
            raise ValueError('Refusing to overwrite the set in ' + str(args.output_dir) + ': rerun with '
                             '--regenerate-service-config to rewrite only ' + REMOTE_CONFIG_FILE + ' from the flags '
                             '(keeping the token), or --force to replace every file (a new token without '
                             '--token-file)')
        token = _remote_token(args.token_file) if args.token_file is not None else None
        summary = generate(args.preset, args.output_dir, key=token, force=args.force, binary=args.binary,
                           cli_model=args.cli_model, environment=args.pass_env,
                           service_port=args.bridge_port if args.bridge_port is not None else REMOTE_PORT,
                           model=args.model, url=args.url, **windows)
    else:
        summary = generate(args.preset, args.output_dir, key=key, force=args.force, model=args.model, url=args.url,
                           cidr=cidr, **windows)
    # Report only what is on disk under public names: the credential's value
    # never reaches standard output, and the report is rebuilt from the
    # written (public) upstream document rather than from in-memory values.
    del summary
    report = public_report(args.output_dir, args.preset)
    if extra_notes is not None:
        report['notes'] = extra_notes
    print(json.dumps(report, indent=2, sort_keys=True))
    if args.preset == 'local-bridge':
        # The validated document's URL (an IPv6 address is bracketed there).
        warning = bridge_warning(report['document']['url'])
        if warning:
            print(warning, file=sys.stderr)
    return 0


def bridge_warning(url, provider=None, run=None, down=None):
    """A warning (with the remedy) when the bridge address is not up now, so
    the service could not listen there (#1125); None otherwise. Read-only."""
    import shutil
    import subprocess
    import install_model_bridge
    provider = provider or next((p for p in ('docker', 'podman') if shutil.which(p)), None)
    report = (down or install_model_bridge.bridge_down)(
        url, provider, run or (lambda argv, **kwargs: subprocess.run(argv, text=True, **kwargs)))
    if report is None:
        return None
    return 'WARNING: ' + install_model_bridge.describe_down(report)


def public_report(output_dir, preset):
    """The installer flags and the written upstream document of a generated
    preset, read back from output_dir. No credential value is included."""
    output = Path(output_dir)
    upstream = output / UPSTREAM_FILE
    credential = output / credential_name(preset)
    document = _validator()(json.loads(upstream.read_text()))
    args = ['--model-upstream', str(upstream)]
    if document['credentialSecret']:
        args += ['--model-credential-file', str(credential)]
    bridge = output / config_name(preset)
    return {'preset': preset, 'upstream': str(upstream), 'document': document, 'installArgs': args,
            'credential': str(credential) if document['credentialSecret'] else None,
            'bridgeConfig': str(bridge) if preset in SERVICE_PRESETS else None,
            'notes': preset_notes(preset, document, bridge)}


if __name__ == '__main__':
    try:
        sys.exit(main())
    except (ValueError, OSError) as error:
        print('Model upstream preset failed: ' + str(error), file=sys.stderr)
        sys.exit(1)
