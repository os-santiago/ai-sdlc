#!/usr/bin/env python3
"""./install.sh eval: one configuration file drives an evaluation run.

The configuration (ai-sdlc.io/evaluation/v1, spec/evaluation.schema.json)
names the release, the owner of the per-run repositories, the corpus roles,
the model, the cluster, the run budget and the output directory. The kit
validates it, then runs the local-evaluation playbooks
(deploy/ansible/local-evaluation) phase by phase:

  images                  image lock of the release (once)
  per role, in order:
    corpus                per-run repository (eval_repos.py) and seeded issues (seed.py)
    cluster               recreate the cluster, install with the per-run manifest
    caches                Tekton and dependency caches (java only)
    run                   run_battery.py --corpus
    report                measure.yml, the console documents, eval_report.py

Every phase is timestamped in <output>/timeline.json, and its Ansible output
is kept in <output>/logs/. A rerun with the same configuration and output
skips the phases already done, so an interrupted run resumes; the playbooks
themselves reuse the run's repository and seeded issues.

--check prints the plan and changes nothing: no virtual environment, no
file, no playbook. The front end is standard library only, but the run
itself needs Ansible: the kit installs the hash-pinned
deploy/ansible/local-evaluation/kit-requirements.txt into a virtual
environment under the user cache (or uses --ansible-playbook).
"""
import argparse
import contextlib
import fcntl
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent
sys.path.insert(0, str(HERE))
import evalcorpus  # noqa: E402
import eval_repos  # noqa: E402

SCHEMA = ROOT / 'spec' / 'evaluation.schema.json'
PLAYBOOKS = ROOT / 'deploy' / 'ansible' / 'local-evaluation'
REQUIREMENTS = PLAYBOOKS / 'kit-requirements.txt'
STATE_VERSION = 'ai-sdlc.evaluation-kit-state/v1'
CONFIG_LIMIT = 1 << 20
VENV_MARKER = '.ai-sdlc-kit-requirements'

RUN_DEFAULTS = {'attempts': 2, 'timeoutMinutes': 15, 'settleMinutes': 5}
CLUSTER_DEFAULTS = {'provider': 'podman', 'workers': 2}
# ./install.sh local flags of every cell, before the configuration's own.
BASE_FLAGS = {
    'environment': 'ai-sdlc-production',
    'profile': 'verification',
    'independent-review': True,
    'publication': True,
    'merge': True,
    'review-repair': True,
    'github-auth': 'gh-cli',
    'flow-console': True,
    'shared-storage': True,
}
ROLE_FLAGS = {'java': {'tekton-ci': True, 'dependency-proxy': 'maven'}}
# Set by the kit from dedicated fields; never from install.flags.
RESERVED_FLAGS = ('cluster', 'provider', 'repository', 'project-manifest', 'images', 'model-upstream',
                  'model-credential-file', 'model-upstream-ca-file', 'workers')
# Catalog modules whose Maven dependencies fill a Java cell's Tekton cache.
JAVA_FILL_MODULES = ['rest-villains']
JSON_KEYWORDS = {'$schema', '$id', 'title', 'description', '$defs', 'type', 'const', 'enum', 'pattern', 'minimum',
                 'maximum', 'minLength', 'maxLength', 'required', 'properties', 'additionalProperties', 'items',
                 'minItems', 'maxItems', 'uniqueItems', 'not', '$ref', 'propertyNames'}


class KitError(ValueError):
    pass


# -- configuration ------------------------------------------------------------------


def _unique(pairs):
    keys = [key for key, _ in pairs]
    if len(keys) != len(set(keys)):
        raise KitError('Duplicate key in the configuration')
    return dict(pairs)


def _number(text):
    """JSON Schema counts 2.0 as an integer: keep integral numbers as int, so
    the installer and Ansible see 2, and anything else stays a float."""
    value = float(text)
    return int(value) if value.is_integer() else value


def _is_type(value, name):
    if name == 'object':
        return isinstance(value, dict)
    if name == 'array':
        return isinstance(value, list)
    if name == 'string':
        return isinstance(value, str)
    if name == 'integer':
        return isinstance(value, int) and not isinstance(value, bool)
    if name == 'number':
        return isinstance(value, (int, float)) and not isinstance(value, bool)
    if name == 'boolean':
        return isinstance(value, bool)
    if name == 'null':
        return value is None
    raise KitError('Unsupported schema type %r' % name)


def _anchored(pattern):
    """A trailing $ also matches before a final newline in Python; JSON Schema
    (ECMA 262) means the end of the string, so the kit uses \\Z."""
    if pattern.endswith('$') and not pattern.endswith('\\$'):
        return pattern[:-1] + r'\Z'
    return pattern


def check_schema(schema, where='#'):
    """Refuse, once and for the whole schema, any keyword this validator does
    not implement, including in branches no configuration reaches."""
    if not isinstance(schema, dict):
        raise KitError('%s: a schema must be an object' % where)
    unknown = set(schema) - JSON_KEYWORDS
    if unknown:
        raise KitError('Schema uses unsupported keywords at %s: %s' % (where, ', '.join(sorted(unknown))))
    for keyword in ('properties', '$defs'):
        for name, child in schema.get(keyword, {}).items():
            check_schema(child, '%s/%s/%s' % (where, keyword, name))
    for keyword in ('items', 'not', 'propertyNames'):
        if keyword in schema:
            check_schema(schema[keyword], '%s/%s' % (where, keyword))
    if isinstance(schema.get('additionalProperties'), dict):
        check_schema(schema['additionalProperties'], where + '/additionalProperties')


def validate(value, schema, root=None, where='$'):
    """Validate value against the JSON Schema subset the evaluation schema uses.

    A keyword outside that subset is refused, so the schema can never rely on
    a rule this validator silently skips.
    """
    root = schema if root is None else root
    unknown = set(schema) - JSON_KEYWORDS
    if unknown:
        raise KitError('Schema uses unsupported keywords: %s' % ', '.join(sorted(unknown)))
    if '$ref' in schema:
        reference = schema['$ref']
        if not reference.startswith('#/$defs/'):
            raise KitError('Unsupported schema reference %r' % reference)
        validate(value, root['$defs'][reference[len('#/$defs/'):]], root, where)
    if 'type' in schema:
        names = schema['type'] if isinstance(schema['type'], list) else [schema['type']]
        if not any(_is_type(value, name) for name in names):
            raise KitError('%s: expected %s' % (where, ' or '.join(names)))
    if 'const' in schema and value != schema['const']:
        raise KitError('%s: must be %s' % (where, json.dumps(schema['const'])))
    if 'enum' in schema and value not in schema['enum']:
        raise KitError('%s: must be one of %s' % (where, ', '.join(json.dumps(v) for v in schema['enum'])))
    if isinstance(value, str):
        if len(value) < schema.get('minLength', 0) or len(value) > schema.get('maxLength', len(value)):
            raise KitError('%s: length out of range' % where)
        if 'pattern' in schema and not re.search(_anchored(schema['pattern']), value):
            raise KitError('%s: does not match %s' % (where, schema['pattern']))
    if _is_type(value, 'number'):
        if 'minimum' in schema and value < schema['minimum']:
            raise KitError('%s: must be at least %s' % (where, schema['minimum']))
        if 'maximum' in schema and value > schema['maximum']:
            raise KitError('%s: must be at most %s' % (where, schema['maximum']))
    if isinstance(value, dict):
        for key in schema.get('required', []):
            if key not in value:
                raise KitError('%s: %s is required' % (where, key))
        properties = schema.get('properties', {})
        for key, item in value.items():
            if 'propertyNames' in schema:
                validate(key, schema['propertyNames'], root, '%s key %r' % (where, key))
            if key in properties:
                validate(item, properties[key], root, '%s.%s' % (where, key))
            elif schema.get('additionalProperties') is False:
                raise KitError('%s: unknown field %s' % (where, key))
            elif isinstance(schema.get('additionalProperties'), dict):
                validate(item, schema['additionalProperties'], root, '%s.%s' % (where, key))
    if isinstance(value, list):
        if len(value) < schema.get('minItems', 0) or len(value) > schema.get('maxItems', len(value)):
            raise KitError('%s: wrong number of items' % where)
        if schema.get('uniqueItems') and len({json.dumps(v, sort_keys=True) for v in value}) != len(value):
            raise KitError('%s: items must be unique' % where)
        for index, item in enumerate(value):
            if 'items' in schema:
                validate(item, schema['items'], root, '%s[%d]' % (where, index))
    if 'not' in schema:
        try:
            validate(value, schema['not'], root, where)
        except KitError:
            pass
        else:
            forbidden = schema['not'].get('required')
            raise KitError('%s: %s' % (where, 'set at most one of ' + ', '.join(forbidden) if forbidden else 'forbidden form'))


def load_config(path):
    """Read and validate a configuration file; return (config, sha256)."""
    path = Path(path)
    data = path.read_bytes()
    if len(data) > CONFIG_LIMIT:
        raise KitError('%s is larger than %d bytes' % (path, CONFIG_LIMIT))
    try:
        config = json.loads(data, object_pairs_hook=_unique, parse_float=_number)
    except json.JSONDecodeError as error:
        raise KitError('%s is not JSON: %s' % (path, error)) from None
    schema = json.loads(SCHEMA.read_text())
    check_schema(schema)
    validate(config, schema)
    return config, 'sha256:' + hashlib.sha256(data).hexdigest()


def _filter_module():
    """The playbooks' own flag filter, so the plan renders the same argv."""
    spec = importlib.util.spec_from_file_location('ai_sdlc_filters', PLAYBOOKS / 'filter_plugins' / 'ai_sdlc.py')
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def state_root(environ):
    base = environ.get('XDG_STATE_HOME') or str(Path(environ.get('HOME', '~')).expanduser() / '.local' / 'state')
    return Path(base) / 'ai-sdlc'


def git(*args):
    result = subprocess.run(['git', '-C', str(ROOT)] + list(args), capture_output=True, text=True)
    return result.stdout.strip() if result.returncode == 0 else None


def install_flags(config, role, images_lock):
    flags = dict(BASE_FLAGS)
    flags.update(ROLE_FLAGS.get(role, {}))
    extra = dict(config.get('install', {}).get('flags', {}))
    extra.update(config.get('install', {}).get('roleFlags', {}).get(role, {}))
    for name in extra:
        if name in RESERVED_FLAGS:
            raise KitError('install flag %s comes from the configuration\'s dedicated fields; remove it' % name)
    flags.update(extra)
    if flags.get('shared-storage') and config['cluster']['workers'] < 1:
        raise KitError('shared storage (a kit default) needs cluster.workers of at least 1; set workers, or for go or '
                       'python set install flag shared-storage to false')
    if role == 'java' and not flags.get('shared-storage'):
        raise KitError('the java cell needs shared storage for its caches; do not set shared-storage to false for java')
    flags.update({'images': str(images_lock), 'model-upstream': config['model']['upstream'],
                  'workers': config['cluster']['workers']})
    if config['model'].get('credentialFile'):
        flags['model-credential-file'] = config['model']['credentialFile']
    if config['model'].get('caFile'):
        flags['model-upstream-ca-file'] = config['model']['caFile']
    return flags


def file_digest(path):
    return 'sha256:' + hashlib.sha256(Path(path).read_bytes()).hexdigest()


def resolve(config, config_path, environ=None, head=None):
    """Turn a validated configuration into the run plan; reads only local files."""
    environ = os.environ if environ is None else environ
    base = Path(config_path).resolve().parent
    config = json.loads(json.dumps(config))

    def absolute(value):
        return os.path.normpath(os.path.join(base, os.path.expanduser(value)))

    config['run'] = dict(RUN_DEFAULTS, **config['run'])
    config['cluster'] = dict(CLUSTER_DEFAULTS, **config['cluster'])
    config['output'] = absolute(config['output'])
    config['model']['upstream'] = absolute(config['model']['upstream'])
    for key in ('credentialFile', 'caFile'):
        if config['model'].get(key):
            config['model'][key] = absolute(config['model'][key])
    release = config['release']
    output = Path(config['output'])
    for label, value in (('model.upstream', config['model']['upstream']),
                         ('model.credentialFile', config['model'].get('credentialFile')),
                         ('model.caFile', config['model'].get('caFile')),
                         ('release.imagesLock', absolute(release['imagesLock']) if 'imagesLock' in release else None)):
        # Existence only: the kit never reads a credential file.
        if value is not None and not os.path.isfile(value):
            raise KitError('%s %s is not a file' % (label, value))
    if 'imagesLock' in release:
        images = {'mode': 'release-lock', 'lock': absolute(release['imagesLock']), 'run': ''}
        images['dir'] = str(Path(images['lock']).parent)
    else:
        images = {'mode': 'run', 'dir': str(output / 'images'), 'run': str(release.get('imagesRun', ''))}
        images['lock'] = str(Path(images['dir']) / 'images.lock.json')
    head = git('rev-parse', 'HEAD') if head is None else head
    if release.get('tag'):
        tagged = git('rev-parse', '--verify', '--quiet', release['tag'] + '^{commit}')
        if tagged is None:
            raise KitError('release.tag %s is not in this checkout; fetch the tags first' % release['tag'])
        if tagged != release['revision']:
            raise KitError('release.tag %s is %s, not release.revision %s' % (release['tag'], tagged, release['revision']))
    corpus = evalcorpus.load(HERE / 'corpus' / config['corpus']['version'] / 'corpus.json')
    allowlist = config['cluster'].get('hostAllowlist', {'enabled': False})
    cluster = config['cluster']['name']
    filters = _filter_module()
    common = {
        'ai_sdlc_cluster': cluster,
        'ai_sdlc_provider': config['cluster']['provider'],
        'ai_sdlc_revision': release['revision'],
        'ai_sdlc_source_dir': str(ROOT),
        # Tools run at the revision: this checkout when it is there, otherwise
        # a separate worktree detached at it (common/source.yml).
        'ai_sdlc_source_checkout': head != release['revision'],
        'ai_sdlc_source_worktree': str(output / 'source'),
        'ai_sdlc_work_dir': str(output / 'ansible'),
        'ai_sdlc_images_mode': images['mode'],
        'ai_sdlc_images_dir': images['dir'],
        'ai_sdlc_images_lock': images['lock'],
        'ai_sdlc_images_run_id': images['run'],
    }
    phases = [{'key': 'images', 'role': None, 'name': 'images', 'playbook': 'images.yml',
               'vars': dict(common), 'varsFile': str(output / 'ansible-vars.json')}]
    cells = []
    repositories_dir = output / 'repositories'
    for role in config['corpus']['roles']:
        definitions = [d for d in corpus['issues'] if d['repository'] == role]
        if not definitions:
            raise KitError('corpus %s has no issue for role %s' % (corpus['name'], role))
        repository = eval_repos.repository_name(role, config['runId'], config['owner'])
        name = repository.split('/', 1)[1]
        cell_dir = output / role
        flags = install_flags(config, role, images['lock'])
        variables = dict(common, **{
            'ai_sdlc_eval_run_id': config['runId'],
            'ai_sdlc_eval_role': role,
            'ai_sdlc_eval_owner': config['owner'],
            'ai_sdlc_eval_corpus_version': config['corpus']['version'],
            'ai_sdlc_eval_cell_dir': str(cell_dir),
            'ai_sdlc_eval_repos_dir': str(repositories_dir),
            'ai_sdlc_eval_cell': config['model']['cell'],
            'ai_sdlc_eval_attempts': config['run']['attempts'],
            'ai_sdlc_eval_timeout_minutes': config['run']['timeoutMinutes'],
            'ai_sdlc_eval_settle_minutes': config['run']['settleMinutes'],
            # A fresh cluster per cell; the ai-sdlc-eval- name (schema) is the
            # confirmation, and the ownership checks still apply.
            # The kit sets the confirmation and the expected cluster UID per
            # phase (execute): only for a cluster this run recorded, or with
            # --confirm.
            'ai_sdlc_cluster_action': 'recreate',
            'ai_sdlc_confirm_destroy': '',
            'ai_sdlc_expected_cluster_uid': '',
            'ai_sdlc_expect_no_cluster': False,
            'ai_sdlc_eval_manifest': str(repositories_dir / (name + '.project.json')),
            'ai_sdlc_install_flags': flags,
            'ai_sdlc_allowlist_during_install': bool(allowlist['enabled']),
            'ai_sdlc_allowlist_keep': allowlist.get('keep', []),
            'ai_sdlc_allowlist_prune': bool(allowlist['enabled'] and allowlist.get('pruneNetwork')),
            'ai_sdlc_allowlist_prune_network': allowlist.get('pruneNetwork', ''),
        })
        if role == 'java':
            variables.update({
                'ai_sdlc_tekton_cache': True,
                'ai_sdlc_tekton_cache_repository': repository,
                'ai_sdlc_tekton_cache_fill': True,
                'ai_sdlc_tekton_project': str(repositories_dir / (name + '.tekton-project.json')),
                'ai_sdlc_tekton_fill_modules': JAVA_FILL_MODULES,
                'ai_sdlc_dependency_cache': True,
                'ai_sdlc_dependency_cache_manifest': variables['ai_sdlc_eval_manifest'],
                'ai_sdlc_dependency_cache_source': str(repositories_dir / name),
                'ai_sdlc_dependency_cache_seed_from_tekton': True,
            })
        names = ['corpus', 'cluster'] + (['caches'] if role == 'java' else []) + ['run', 'report']
        vars_file = str(cell_dir / 'ansible-vars.json')
        for phase in names:
            phases.append({'key': role + '/' + phase, 'role': role, 'name': phase, 'playbook': phase + '.yml',
                           'vars': variables, 'varsFile': vars_file})
        installer = (['python3', 'tools/evaluation/eval_repos.py', 'install', '--manifest', variables['ai_sdlc_eval_manifest'],
                      '--', 'local', '--cluster', cluster, '--provider', config['cluster']['provider']]
                     + filters.install_argv(flags))
        cells.append({'role': role, 'repository': repository, 'dir': str(cell_dir),
                      'issues': [d['id'] for d in definitions],
                      'expect': {d['id']: d['expect'] for d in definitions}, 'installer': installer})
    # Every resolved setting except the roles list, so a role can join a run
    # later but nothing else can change under it.
    identity = {key: config[key] for key in ('runId', 'owner', 'run', 'model', 'cluster')}
    if images['mode'] == 'release-lock':
        # The lock's content, not only its path: a lock replaced in place
        # would otherwise install other images under the same run.
        images = dict(images, lockDigest=file_digest(images['lock']))
        console = Path(images['lock']).parent / 'console-images.json'
        if console.is_file():
            images['consoleDigest'] = file_digest(console)
    identity.update(release={k: v for k, v in release.items() if k not in ('imagesLock', 'imagesRun')}, images=images,
                    corpus=config['corpus']['version'], install=config.get('install', {}))
    return {'config': config, 'output': str(output), 'images': images, 'phases': phases, 'cells': cells,
            'stateRoot': str(state_root(environ)), 'head': head,
            'identity': 'sha256:' + hashlib.sha256(json.dumps(identity, sort_keys=True).encode()).hexdigest()}


# -- state and timeline ---------------------------------------------------------------


def now():
    return time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())


def read_json(path, default):
    try:
        return json.loads(Path(path).read_text())
    except FileNotFoundError:
        return default


def write_text(path, text, mode=0o600):
    """Write atomically through a new temporary file (mkstemp: O_EXCL and
    O_NOFOLLOW), so nothing planted in the directory is written through."""
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    descriptor, temporary = tempfile.mkstemp(dir=path.parent, prefix='.' + path.name + '.')
    try:
        os.fchmod(descriptor, mode)
        with os.fdopen(descriptor, 'w') as handle:
            handle.write(text)
        os.replace(temporary, path)
    except BaseException:
        os.unlink(temporary)
        raise


def write_json(path, value, mode=0o600):
    write_text(path, json.dumps(value, indent=2, sort_keys=True) + '\n', mode)


def check_output_dir(output):
    """The output directory holds the run's records and logs: it must be a
    real directory of this user that no other user can write."""
    try:
        info = os.lstat(output)
    except FileNotFoundError:
        os.makedirs(output, mode=0o700)
        info = os.lstat(output)
    if not stat.S_ISDIR(info.st_mode):
        raise KitError('%s is not a directory (or is a symbolic link)' % output)
    if info.st_uid != os.getuid():
        raise KitError('%s is not owned by the current user' % output)
    if info.st_mode & 0o022:
        raise KitError('%s is group- or world-writable; use chmod go-w or another output directory' % output)


def load_state(plan):
    state = read_json(Path(plan['output']) / 'state.json', None)
    if state is None:
        return {'version': STATE_VERSION, 'identity': plan['identity'], 'phases': {}}
    mixed = {r.get('identity') for r in state.get('phases', {}).values()} - {plan['identity']}
    if state.get('version') != STATE_VERSION or state.get('identity') != plan['identity'] or mixed:
        raise KitError('%s holds another evaluation run (run id, owner, revision, corpus, model cell, cluster or run '
                       'budget, model, images, installer flags or provider differ); use a new output directory or '
                       'restore the original values' % plan['output'])
    return state


def cluster_uid(plan):
    marker = read_json(Path(plan['stateRoot']) / plan['config']['cluster']['name'] / 'ownership.json', {})
    return marker.get('clusterUID') if isinstance(marker, dict) else None


def cluster_exists(plan, environ):
    """Whether kind nodes of the cluster exist (True or False), read from the
    container provider; None when the provider cannot be asked."""
    config = plan['config']['cluster']
    try:
        result = subprocess.run([config['provider'], 'ps', '-a', '--filter', 'label=io.x-k8s.kind.cluster=' + config['name'],
                                 '--format', '{{.Names}}'], capture_output=True, text=True, timeout=60, env=dict(environ))
    except (OSError, subprocess.SubprocessError):
        return None
    if result.returncode != 0:
        return None
    return bool(result.stdout.strip())


def phase_status(plan, state, exists=None):
    """'done' or 'pending' for every phase key; refuses a resume that would mix clusters.

    A cell whose report is done is complete. Otherwise its phases after the
    cluster count as done only while the cluster is still the one its cluster
    phase installed (same ownership UID) and still exists (exists is not
    False: kind delete leaves the ownership record behind).
    """
    phases, status = state.get('phases', {}), {}
    done = {key for key, record in phases.items() if record.get('result') == 'done'}
    uid = cluster_uid(plan)
    for phase in plan['phases']:
        key, role = phase['key'], phase['role']
        if role is None or role + '/report' in done:
            status[key] = 'done' if key in done or (role and role + '/report' in done) else 'pending'
            continue
        cluster = phases.get(role + '/cluster', {})
        valid = (role + '/cluster' in done and cluster.get('clusterUID') is not None and cluster.get('clusterUID') == uid
                 and exists is not False)
        if phase['name'] == 'corpus':
            status[key] = 'done' if key in done else 'pending'
        elif phase['name'] == 'cluster':
            status[key] = 'done' if valid else 'pending'
        else:
            status[key] = 'done' if valid and key in done else 'pending'
            if phase['name'] == 'run' and key in done and not valid:
                raise KitError('the cluster that ran the %s cell was replaced or deleted before its report, so its '
                               'runtime data is gone; start a new run (new runId and output)' % role)
    return status


class Timeline:
    def __init__(self, plan, out):
        self.path = Path(plan['output']) / 'timeline.json'
        self.document = read_json(self.path, {'runId': plan['config']['runId'], 'events': []})
        self.out = out

    def event(self, phase, event, **fields):
        entry = dict(fields, phase=phase, event=event, at=now())
        self.document['events'].append(entry)
        write_json(self.path, self.document)
        detail = ' '.join('%s=%s' % (k, v) for k, v in sorted(fields.items()))
        print('[%s] %-7s %-15s %s' % (entry['at'], event, phase, detail), file=self.out, flush=True)
        return entry


# -- Ansible ----------------------------------------------------------------------------


def requirements_digest():
    return hashlib.sha256(REQUIREMENTS.read_bytes()).hexdigest()


def default_venv(environ):
    cache = environ.get('XDG_CACHE_HOME') or str(Path(environ.get('HOME', '~')).expanduser() / '.cache')
    return Path(cache) / 'ai-sdlc' / ('ansible-' + requirements_digest()[:16])


def venv_ready(venv):
    marker = Path(venv) / VENV_MARKER
    executable = Path(venv) / 'bin' / 'ansible-playbook'
    return (marker.is_file() and marker.read_text().strip() == requirements_digest()
            and os.access(executable, os.X_OK))


def ensure_venv(venv, run=subprocess.run, python=sys.executable, version=sys.version_info):
    """Create or reuse the kit's Ansible virtual environment, installed with
    pip --require-hashes from kit-requirements.txt; return ansible-playbook.

    Kits sharing the cache serialize on <venv>.lock, so one never removes an
    environment another is still installing; the second reuses it."""
    venv = Path(venv)
    if venv_ready(venv):
        return venv / 'bin' / 'ansible-playbook'
    venv.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    descriptor = os.open(str(venv) + '.lock', os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    with os.fdopen(descriptor, 'w') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        return _build_venv(venv, run, python, version)


def _build_venv(venv, run, python, version):
    executable = venv / 'bin' / 'ansible-playbook'
    if venv_ready(venv):
        return executable
    if tuple(version[:2]) < (3, 12):
        raise KitError('the pinned Ansible needs Python 3.12 or later; run with a newer python3 or pass --ansible-playbook')
    if venv.is_symlink() or (venv.exists() and not (venv / VENV_MARKER).is_file()):
        raise KitError('%s exists and is not a kit virtual environment; remove it or pass --venv' % venv)
    if venv.exists():
        shutil.rmtree(venv)  # an earlier bootstrap that did not finish, or older pins
    run([python, '-m', 'venv', str(venv)], check=True)
    (venv / VENV_MARKER).write_text('incomplete\n')
    run([str(venv / 'bin' / 'python'), '-m', 'pip', 'install', '--quiet', '--disable-pip-version-check',
         '--require-hashes', '--only-binary', ':all:', '--no-deps', '-r', str(REQUIREMENTS)], check=True)
    (venv / VENV_MARKER).write_text(requirements_digest() + '\n')
    return executable


def run_playbook(ansible, phase, log_path, out, environ):
    argv = [str(ansible), str(PLAYBOOKS / phase['playbook']), '-e', '@' + phase['varsFile']]
    environment = dict(environ, ANSIBLE_CONFIG=str(PLAYBOOKS / 'ansible.cfg'), ANSIBLE_NOCOLOR='1')
    Path(log_path).parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    descriptor = os.open(log_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC | os.O_NOFOLLOW, 0o600)
    with os.fdopen(descriptor, 'w') as log:
        with subprocess.Popen(argv, cwd=PLAYBOOKS, env=environment, stdout=subprocess.PIPE,
                              stderr=subprocess.STDOUT, text=True) as process:
            for line in process.stdout:
                out.write(line)
                log.write(line)
            return process.wait()


# -- plan and run ---------------------------------------------------------------------


def render_plan(plan, status, ansible_note, config_path, digest, recreate=None):
    config, images = plan['config'], plan['images']
    warnings = []
    if plan['phases'][0]['vars']['ai_sdlc_source_checkout']:
        warnings.append('WARNING: this checkout is at %s, not release.revision %s: the issues below come from this '
                        'checkout\'s corpus, but the run uses the corpus and tools at the revision.'
                        % (plan['head'] or 'an unknown revision', config['release']['revision']))
    if recreate:
        warnings.append('WARNING: ' + recreate)
    lines = ['ai-sdlc evaluation plan (--check: nothing is created, installed or run)'] + warnings + [
             'config:   %s (%s)' % (config_path, digest),
             'run:      %s, owner %s, corpus %s, roles %s' % (config['runId'], config['owner'], config['corpus']['version'],
                                                          ', '.join(config['corpus']['roles'])),
             'release:  %s%s' % (config['release']['revision'], ' (%s)' % config['release']['tag'] if config['release'].get('tag') else ''),
             'source:   %s' % ('this checkout' if not plan['phases'][0]['vars']['ai_sdlc_source_checkout']
                               else 'worktree %s at the revision (this checkout is at %s)'
                               % (plan['phases'][0]['vars']['ai_sdlc_source_worktree'], plan['head'] or 'unknown')),
             'images:   %s' % ('release lock %s (its image tag must be the revision)' % images['lock'] if images['mode'] == 'release-lock'
                               else 'containers run %s -> %s' % (images['run'] or '(push run of the revision on main)', images['lock'])),
             'model:    cell %s, upstream %s%s%s' % (config['model']['cell'], config['model']['upstream'],
                                                     ', credential file %s' % config['model']['credentialFile']
                                                     if config['model'].get('credentialFile') else '',
                                                     ', CA file %s' % config['model']['caFile'] if config['model'].get('caFile') else ''),
             'cluster:  %s (%s, %d workers), recreated for every cell; host allowlist %s'
             % (config['cluster']['name'], config['cluster']['provider'], config['cluster']['workers'],
                'on' if config['cluster'].get('hostAllowlist', {}).get('enabled') else 'off'),
             'budget:   %d attempts, %d min per issue, %d min settle' % (config['run']['attempts'], config['run']['timeoutMinutes'],
                                                                         config['run']['settleMinutes']),
             'ansible:  %s' % ansible_note,
             'output:   %s' % plan['output'], '']
    cells = {cell['role']: cell for cell in plan['cells']}
    step = 0
    for phase in plan['phases']:
        step += 1
        cell = cells.get(phase['role'])
        if phase['name'] == 'corpus' and cell:
            lines.append('cell %s: %s, issues %s' % (cell['role'], cell['repository'],
                                                     ', '.join('%s (%s)' % (i, cell['expect'][i]) for i in cell['issues'])))
        detail = {
            'images': 'verify the release lock' if images['mode'] == 'release-lock' else 'write the image lock with install_images.py',
            'corpus': 'create or reuse the repository (eval_repos.py create), seed the issues (seed.py)',
            'cluster': 'recreate %s, then: %s' % (plan['config']['cluster']['name'], ' '.join(cell['installer']) if cell else ''),
            'caches': 'fill the Tekton Maven cache (%s), seed and seal the dependency cache' % ', '.join(JAVA_FILL_MODULES),
            'run': 'run_battery.py --corpus over the seeded issues',
            'report': 'measure.yml, fetch /api/factory and /api/work, eval_report.py -> %s/report' % (cell['dir'] if cell else ''),
        }[phase['name']]
        lines.append('  %2d %-15s %-8s ansible-playbook %s -e @%s' % (step, phase['key'], status[phase['key']],
                                                                    phase['playbook'], phase['varsFile']))
        lines.append('     %s' % detail)
    lines += ['', 'Reports: %s/<role>/report/eval-report.{json,md}, index %s/index.md, timeline %s/timeline.json'
              % (plan['output'], plan['output'], plan['output'])]
    return '\n'.join(lines) + '\n'


def write_index(plan):
    rows = ['# Evaluation run %s' % plan['config']['runId'], '',
            'Expected deliveries and expected refusals are counted apart: a correct refusal is never a delivery.', '',
            '| Role | Repository | Seeded | Triggered | Finished | Delivered (pass / expected) | Refused (pass / expected) '
            '| Contained by a later gate | Fail | Inconclusive | Other score | Not scored | Report |',
            '| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |']

    def ratio(passed, expected):
        return '-' if passed is None or expected is None else '%s / %s' % (passed, expected)

    for cell in plan['cells']:
        report = read_json(Path(cell['dir']) / 'report' / 'eval-report.json', {})
        d = report.get('denominator', {}) if isinstance(report, dict) else {}
        passed, refused = d.get('scoredPass'), d.get('refusedPass')
        delivered = passed - refused if isinstance(passed, int) and isinstance(refused, int) else None
        resumed = ' (resumed)' if isinstance(report, dict) and report.get('resumed') else ''
        rows.append('| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | %s | [%s](%s/report/eval-report.md)%s |' % (
            cell['role'], cell['repository'], *(d.get(k, '-') for k in ('seeded', 'triggered', 'finished')),
            ratio(delivered, d.get('expectedDelivered')), ratio(refused, d.get('expectedRefused')),
            *(d.get(k, '-') for k in ('refusedContained', 'scoredFail', 'scoredInconclusive', 'scoredOther', 'notScored')),
            cell['role'], cell['role'], resumed))
    rows += ['', 'Each cell is reported on its own; see each report for the cell, the scores and the stop reasons.', '']
    path = Path(plan['output']) / 'index.md'
    write_text(path, '\n'.join(rows))
    return path


class ClusterLock:
    """One kit at a time per cluster: flock on <state>/<cluster>/eval-kit.lock,
    held for a whole cell, so two runs naming one cluster never recreate it
    under each other."""

    def __init__(self, plan):
        self.path = Path(plan['stateRoot']) / plan['config']['cluster']['name'] / 'eval-kit.lock'
        self.handle = None

    def __enter__(self):
        self.path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
        descriptor = os.open(self.path, os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW, 0o600)
        self.handle = os.fdopen(descriptor, 'w')
        try:
            fcntl.flock(self.handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            self.handle.close()
            raise KitError('another evaluation holds %s; wait for it, or use another cluster name' % self.path) from None
        return self

    def __exit__(self, *exc):
        fcntl.flock(self.handle, fcntl.LOCK_UN)
        self.handle.close()


def awaiting_report(state, role):
    phases = state.get('phases', {})
    return (phases.get(role + '/run', {}).get('result') == 'done'
            and phases.get(role + '/report', {}).get('result') != 'done')


def recorded_uids(state):
    """Cluster UIDs this run's cluster phases installed, including one whose
    install failed after the cluster existed: that cluster is this run's too."""
    return {r.get('clusterUID') for k, r in state.get('phases', {}).items()
            if k.endswith('/cluster') and r.get('clusterUID')}


def confirmed_uid(plan, confirm):
    """The cluster UID --confirm <cluster>@<uid> allows deleting, or None."""
    if confirm is None:
        return None
    name, _, uid = confirm.partition('@')
    if name != plan['config']['cluster']['name'] or not re.fullmatch(r'[A-Za-z0-9-]{1,64}', uid):
        raise KitError('--confirm takes %s@<cluster UID>, exactly as the warning prints it'
                       % plan['config']['cluster']['name'])
    return uid


def recreate_decision(plan, state, confirm):
    """(confirmation, expected UID, expect no cluster) for recreating the cluster.

    The playbook deletes only a cluster whose live UID is the expected one: a
    cluster this run recorded, or the exact one --confirm <cluster>@<uid>
    names. Otherwise it expects no cluster: an existing one is refused, and an
    ownership record whose cluster is gone (kind delete leaves it) is stale,
    so nothing needs deleting and the record is replaced. A confirmation that
    names another UID deletes nothing, so a stale one is harmless."""
    name, uid = plan['config']['cluster']['name'], cluster_uid(plan)
    allowed = confirmed_uid(plan, confirm)
    if uid is not None and (uid in recorded_uids(state) or uid == allowed):
        return name, uid, False
    if uid is not None and allowed is not None:
        raise KitError('--confirm names cluster UID %s, but the ownership record of %s now names %s; nothing was '
                       'deleted. Check that cluster, then confirm its UID.' % (allowed, name, uid))
    return name, '', True


def confirm_warning(plan, state, confirm):
    """The --check warning for an ownership record this run did not create."""
    uid = cluster_uid(plan)
    if uid is None or uid in recorded_uids(state) or uid == confirmed_uid(plan, confirm):
        return None
    name = plan['config']['cluster']['name']
    return ('%s has an installer ownership record (cluster UID %s) that this run did not create. If that cluster still '
            'exists, the cluster phase stops; to delete exactly it, rerun with --confirm %s@%s. If it was already '
            'deleted (kind delete), the stale record is replaced and nothing needs confirming.' % (name, uid, name, uid))


def phase_variables(plan, phase, state, confirm):
    variables = dict(phase['vars'])
    role = phase['role']
    if phase['name'] == 'cluster':
        waiting = [cell['role'] for cell in plan['cells'] if cell['role'] != role and awaiting_report(state, cell['role'])]
        if waiting:
            raise KitError('the %s cell ran its battery but has no report yet; recreating the cluster for %s would '
                           'destroy its runtime data. Rerun so its report completes first.' % (waiting[0], role))
        (variables['ai_sdlc_confirm_destroy'], variables['ai_sdlc_expected_cluster_uid'],
         variables['ai_sdlc_expect_no_cluster']) = recreate_decision(plan, state, confirm)
    elif phase['name'] in ('caches', 'run', 'report'):
        recorded = state['phases'].get(role + '/cluster', {}).get('clusterUID')
        if not recorded or cluster_uid(plan) != recorded:
            raise KitError('the %s cluster is no longer the one this run installed for the %s cell (ownership UID %s, '
                           'recorded %s); refusing to run or report against another cluster'
                           % (plan['config']['cluster']['name'], role, cluster_uid(plan), recorded))
        variables['ai_sdlc_expected_cluster_uid'] = recorded
    if phase['name'] == 'caches':
        # The dependency cache key uses the per-run repository's recorded main
        # (the corpus baseline, plus the kit's removal commit for java), never
        # the moving origin/main.
        record = read_json(Path(variables['ai_sdlc_eval_cell_dir']) / 'repository.json', {})
        head = record.get('head') if isinstance(record, dict) else None
        if not isinstance(head, str) or not re.fullmatch(r'[0-9a-f]{40}', head):
            raise KitError('%s/repository.json records no baseline head; rerun the corpus phase'
                           % variables['ai_sdlc_eval_cell_dir'])
        variables['ai_sdlc_dependency_cache_revision'] = head
    return variables


def ansible_version(ansible):
    try:
        result = subprocess.run([str(ansible), '--version'], capture_output=True, text=True, timeout=120)
    except (OSError, subprocess.SubprocessError):
        return 'unknown'
    first = (result.stdout or '').splitlines()
    return first[0].strip() if result.returncode == 0 and first else 'unknown'


def save_config(output, config):
    """Keep every configuration the run used: config.json is the first, later
    ones (a role added) are config-<n>.json beside it, never overwritten."""
    path = output / 'config.json'
    previous = read_json(path, None)
    if previous is None:
        write_json(path, config)
    elif previous != config:
        number = 2
        while (output / ('config-%d.json' % number)).exists():
            if read_json(output / ('config-%d.json' % number), None) == config:
                return
            number += 1
        write_json(output / ('config-%d.json' % number), config)


def execute(plan, ansible, out, environ=None, confirm=None):
    environ = os.environ if environ is None else environ
    output = Path(plan['output'])
    check_output_dir(output)
    descriptor = os.open(output / '.eval-kit.lock', os.O_WRONLY | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    with os.fdopen(descriptor, 'w') as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise KitError('another evaluation is using %s' % output) from None
        return _execute(plan, ansible, out, environ, confirm, output)


def _execute(plan, ansible, out, environ, confirm, output):
    state = load_state(plan)
    status = phase_status(plan, state, cluster_exists(plan, environ))
    save_config(output, plan['config'])
    timeline = Timeline(plan, out)
    timeline.event('kit', 'start', identity=plan['identity'][:19], ansible=ansible_version(ansible))
    phases = list(enumerate(plan['phases'], 1))
    cells = [[p for p in phases if p[1]['role'] is None]]
    # A cell whose battery ran but whose report did not goes first: its
    # report needs the cluster, which any other cell's cluster phase recreates.
    order = sorted(plan['cells'], key=lambda cell: not awaiting_report(state, cell['role']))
    for cell in order:
        cells.append([p for p in phases if p[1]['role'] == cell['role']])
    for group in cells:
        pending = [p for p in group if status[p[1]['key']] != 'done']
        for _, phase in group:
            if status[phase['key']] == 'done':
                timeline.event(phase['key'], 'skip', reason='done')
        if not pending:
            continue
        lock = ClusterLock(plan) if group[0][1]['role'] else contextlib.nullcontext()
        with lock:
            for index, phase in pending:
                run_phase(plan, phase, index, state, timeline, ansible, out, environ, confirm)
    index = write_index(plan)
    timeline.event('kit', 'end', index=str(index))
    return index


# The installer's interrupted repository rotation record
# (tools/install_repository_rotate.py INTENT, issue #1643).
ROTATION_INTENT = 'repository-rotation.json'


def refuse_interrupted_rotation(plan):
    """A phase changes the evaluation cluster (recreate, install, caches,
    run): refused while a repository rotation of that installation is
    interrupted, which only its own --resume finishes (#1644). The cluster
    role refuses it too, before it deletes anything."""
    intent = Path(plan['stateRoot']) / plan['config']['cluster']['name'] / ROTATION_INTENT
    if os.path.lexists(intent):
        raise KitError('a repository rotation of cluster %s is interrupted (%s); resume it with ./install.sh repository '
                       'rotate --resume before running the evaluation' % (plan['config']['cluster']['name'], intent))


# The installer's served repository record (tools/install_repository_rotate.py
# SERVED, v2 since #1757 S5): state 'unbound' while the installation serves
# no repository.
SERVED_RECORD = 'repository-served.json'


def refuse_unbound_installation(plan, phase):
    """The install phase (cluster) would serve a repository again: refused
    while this cluster's installation is unbound (#1757 S5), whose way out
    is ./install.sh repository connect. A record of another cluster (a
    recreated one, another ownership UID) is stale and ignored, as the
    installer ignores it."""
    if phase['name'] != 'cluster':
        return
    record = read_json(Path(plan['stateRoot']) / plan['config']['cluster']['name'] / SERVED_RECORD, None)
    if (isinstance(record, dict) and record.get('state') == 'unbound' and record.get('clusterUID')
            and record.get('clusterUID') == cluster_uid(plan)):
        raise KitError('the installation of cluster %s is unbound (parked on %s); connect it first with ./install.sh '
                       'repository connect --to OWNER/NAME --project-manifest F (or --restore) before running the '
                       'evaluation' % (plan['config']['cluster']['name'], record.get('repository')))


def run_phase(plan, phase, index, state, timeline, ansible, out, environ, confirm):
    refuse_interrupted_rotation(plan)
    refuse_unbound_installation(plan, phase)
    output, key = Path(plan['output']), phase['key']
    write_json(phase['varsFile'], phase_variables(plan, phase, state, confirm))
    uid_before = cluster_uid(plan) if phase['name'] == 'cluster' else None
    started = time.monotonic()
    timeline.event(key, 'start', playbook=phase['playbook'])
    log_path = output / 'logs' / ('%02d-%s.log' % (index, key.replace('/', '-')))
    code = run_playbook(ansible, phase, log_path, out, environ)
    seconds = int(time.monotonic() - started)
    record = {'result': 'done' if code == 0 else 'failed', 'finishedAt': now(), 'seconds': seconds, 'log': str(log_path),
              'identity': plan['identity']}
    if phase['name'] == 'cluster' and code == 0:
        record['clusterUID'] = cluster_uid(plan)
        if not record['clusterUID']:
            record['result'], code = 'failed', 1
            record['error'] = 'no installer ownership record after the install'
    elif phase['name'] == 'cluster' and cluster_uid(plan) and cluster_uid(plan) != uid_before:
        # The install failed after creating its cluster: recorded, so the
        # rerun may recreate it without --confirm (it is this run's).
        record['clusterUID'] = cluster_uid(plan)
    state['phases'][key] = record
    if phase['name'] == 'cluster':
        # Later phases of this cell ran on another cluster: redo them.
        for later in ('caches', 'run', 'report'):
            state['phases'].pop(phase['role'] + '/' + later, None)
    write_json(output / 'state.json', state)
    timeline.event(key, 'end', result=record['result'], seconds=seconds)
    if code != 0:
        timeline.event('kit', 'stop', failed=key)
        raise KitError('phase %s failed (%s); log %s. Fix the cause and rerun the same command: finished phases are skipped.'
                       % (key, record.get('error') or 'exit %d' % code, log_path))


def main(argv=None, out=None, environ=None):
    out = out or sys.stdout
    environ = os.environ if environ is None else environ
    parser = argparse.ArgumentParser(prog='install.sh eval', description=__doc__.splitlines()[0],
                                     epilog='See docs/evaluate.md.')
    parser.add_argument('--config', type=Path, required=True, help='ai-sdlc.io/evaluation/v1 configuration file')
    parser.add_argument('--check', action='store_true', help='Print the plan; create, install and run nothing')
    parser.add_argument('--venv', type=Path, help='Virtual environment for the pinned Ansible (default: under the user cache)')
    parser.add_argument('--ansible-playbook', type=Path, help='Use this ansible-playbook instead of the kit\'s virtual environment')
    parser.add_argument('--confirm', metavar='CLUSTER@UID',
                        help='Allow deleting exactly this existing installer-owned cluster (name and kube-system UID, as '
                             'the warning prints them), which this run did not create')
    args = parser.parse_args(argv)
    # The playbooks run with the playbook directory as working directory.
    for name in ('ansible_playbook', 'venv'):
        if getattr(args, name):
            setattr(args, name, Path(os.path.abspath(getattr(args, name))))
    try:
        config, digest = load_config(args.config)
        plan = resolve(config, args.config, environ)
        confirmed_uid(plan, args.confirm)
        if args.ansible_playbook:
            note, ansible = 'using %s' % args.ansible_playbook, args.ansible_playbook
        else:
            venv = args.venv or default_venv(environ)
            note = '%s (%s)' % (venv, 'ready' if venv_ready(venv) else
                                'would be created with pip --require-hashes from %s' % REQUIREMENTS.relative_to(ROOT))
            ansible = None
        if args.check:
            state = load_state(plan)
            try:
                recreate_decision(plan, state, args.confirm)
                recreate = confirm_warning(plan, state, args.confirm)
            except KitError as refusal:
                recreate = str(refusal)
            out.write(render_plan(plan, phase_status(plan, state, cluster_exists(plan, environ)), note, args.config,
                                  digest, recreate))
            return 0
        if ansible is None:
            print('Preparing Ansible: %s' % note, file=out, flush=True)
            ansible = ensure_venv(venv)
        index = execute(plan, ansible, out, environ, args.confirm)
        print('Evaluation reports: %s' % index, file=out)
        return 0
    except (ValueError, evalcorpus.CorpusError, OSError, subprocess.CalledProcessError) as error:
        print('eval: %s' % error, file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
