"""Guided first installation: ./install.sh quickstart (docs/quickstart.md).

One command takes a host from nothing to a running evaluation installation
with every guardrail of `./install.sh local` intact. It never adds a code
path around the audited installer; it drives it:

1. Collect the answers: prompts with defaults, or a reviewed quickstart.json
   and flags (--yes for CI).
2. Check the prerequisites read-only, each with a named reason and remedy,
   before any effect.
3. Write the reviewed files into one working directory: quickstart.json (the
   answers), install.json (the exact `./install.sh local --config` format) and
   a copy of the project manifest. Re-running with the same quickstart.json is
   idempotent.
4. Run `plan`, show its summary and ask for confirmation (unless --yes).
5. Run `local`. When the first run creates the native merge rule and stops
   with its ID (RulesetIDRequired), record the ID in the manifest copy and in
   quickstart.json, then run `local` once more.
6. Wait until the doctor reports the cluster, nodes, runtime workloads and
   flow console ready, print the doctor's findings, the console command and
   how to file the first issue.

Credentials stay explicit: quickstart.json records the path of a model
credential file, never its content, and GitHub access is the operator's own
`gh` session (--github-auth gh-cli).
"""
import argparse
import contextlib
import copy
import datetime
import importlib
import io
import json
import os
from pathlib import Path
import platform
import re
import shlex
import shutil
import socket
import subprocess
import sys
import tempfile
import time

import host_resources
import install
import install_config
import install_options
import project_install

API_VERSION = 'ai-sdlc.io/quickstart/v1'
KIND = 'Quickstart'
DEFAULT_CLUSTER = 'ai-sdlc-eval'
DEFAULT_ENVIRONMENT = install_options.value('--environment')
MINIMUM_PYTHON = (3, 11)
CONSOLE_PORT = 8080
# The documented placeholder of a manifest whose merge rule does not exist
# yet (examples/ai-sdlc-sample.project.json); the first local run replaces it.
RULESET_PLACEHOLDER = 1
# Maintenance opens no GitHub connection, but the LocalInstallation schema
# (tools/install_config.py) requires an OWNER/REPO repository string: this
# explicit placeholder fills it and names no repository to serve.
NO_REPOSITORY = 'ai-sdlc/no-repository'
READY_CHECKS = ('kind-cluster', 'nodes', 'runtime-workloads', 'flow-console')
TRIGGER_LABEL = 'ai-sdlc:shadow'
MAX_BYTES = 16384

# What each quickstart profile installs. "delivery" is the try-it scenario
# (docs/try-it.md): an issue becomes a verified, reviewed, merged pull request.
PROFILES = {
    'delivery': {'profile': 'verification', 'independentReview': True, 'reviewRepair': True,
                 'publication': True, 'merge': True},
    'shadow': {'profile': 'shadow'},
    'maintenance': {'profile': 'maintenance'},
}
REQUIRED = ('apiVersion', 'kind', 'cluster', 'repository', 'profile')
OPTIONAL = {'provider': str, 'githubAuth': str, 'images': str, 'release': str, 'modelUpstream': str,
            'modelCredentialFile': str, 'modelPreset': str, 'projectManifest': str, 'generateManifest': bool,
            'flowConsole': bool, 'workers': int, 'timeout': str, 'skipModelProbe': bool, 'recorded': dict,
            'allowReleaseMismatch': bool, 'resolvedRevision': str, 'bridgeConfig': str, 'modelUrl': str,
            'admissionFeedback': bool}
PATHS = ('images', 'modelUpstream', 'modelCredentialFile', 'projectManifest', 'bridgeConfig')

# Seams to the generators of the other epic items (#1113). Each is optional:
# while its module or function is absent, quickstart asks for the explicit
# file instead (--images, --model-upstream, --project-manifest).
#   Q2: resolve_image_lock(revision_or_tag_or_None, include_console, output_dir[, include_delivery]) -> Path of images.lock.json
#       (None: the installer checkout's own commit, the default without --images or --release)
#   Q4: install_model_presets.write_preset(preset, output_dir) -> {'modelUpstream': Path, 'modelCredentialFile': Path or None, ...}
#   Q5: install_init_manifest.prepare_proposal(repository, output) -> writer returning the proposed path
SEAMS = {'images': ('install_images*', 'resolve_image_lock'),
         'model': ('install_model_presets', 'write_preset'),
         'manifest': ('install_init_manifest', 'prepare_proposal')}


def seam(name):
    """The generator function for one seam, or None while it is not merged."""
    pattern, function = SEAMS[name]
    names = ([p.stem for p in sorted((install.ROOT / 'tools').glob(pattern + '.py'))]
             if '*' in pattern else [pattern])
    for module_name in names:
        try:
            module = importlib.import_module(module_name)
        except ImportError:
            continue
        found = getattr(module, function, None)
        if callable(found):
            return found
    return None


def check(id, status, reason, detail, remedy=None):
    assert status in ('ok', 'warn', 'fail')
    return {'id': id, 'status': status, 'reason': reason, 'detail': detail, 'remedy': remedy}


def default_workdir(cluster):
    base = Path(os.environ.get('XDG_CONFIG_HOME', Path.home() / '.config'))
    return base / 'ai-sdlc' / 'quickstart' / cluster


def _unique(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError('Duplicate quickstart configuration field: ' + key)
        result[key] = value
    return result


def load(path):
    """Read a quickstart.json; relative paths resolve beside it."""
    path = Path(path).resolve()
    raw = path.read_bytes()
    if len(raw) > MAX_BYTES:
        raise ValueError('Quickstart configuration exceeds 16 KiB')
    try:
        answers = json.loads(raw, object_pairs_hook=_unique)
    except (UnicodeError, json.JSONDecodeError) as exc:
        raise ValueError('Invalid quickstart configuration JSON') from exc
    if not isinstance(answers, dict):
        raise ValueError('The quickstart configuration must be a JSON object')
    for key in PATHS:
        if isinstance(answers.get(key), str) and answers[key]:
            answers[key] = str((path.parent / answers[key]).resolve())
    return answers


def missing_inputs(answers):
    """The required values not given, as failed checks with a reason and a
    remedy (a run without prompts reports them like any other prerequisite)."""
    checks = []
    for key, flag, remedy in (
            ('cluster', '--cluster', 'pass --cluster NAME (for example --cluster ' + DEFAULT_CLUSTER + ')'),
            ('profile', '--profile', 'pass --profile delivery, shadow or maintenance'),
            ('repository', '--repository', 'pass --repository OWNER/REPO'
             + (' that you administer' if answers.get('profile') == 'delivery' else ''))):
        # Maintenance runs without GitHub access; delivery and shadow still
        # need a target before any repository connection.
        if key == 'repository' and answers.get('profile') == 'maintenance':
            continue
        if not answers.get(key):
            checks.append(check(key, 'fail', key + '-missing', 'no ' + key + ' was given (' + flag + ')', remedy))
    if answers.get('profile') == 'delivery':
        if not (answers.get('modelUpstream') or answers.get('modelPreset')):
            checks.append(check('model-upstream', 'fail', 'model-upstream-missing',
                                'the delivery profile needs a model upstream',
                                'pass --model-upstream FILE' + (' or --model-preset NAME' if seam('model') else '')
                                + ' (docs/operations/model-gateway-adapters.md)'))
        if answers.get('modelPreset') == 'remote-bridge' and not answers.get('modelUrl'):
            checks.append(check('model-upstream', 'fail', 'model-url-missing',
                                'the remote-bridge preset needs the public endpoint of the local model service',
                                'pass --model-url https://NAME/v1/chat/completions (docs/operations/remote-model-bridge.md)'))
        if not (answers.get('projectManifest') or answers.get('generateManifest')):
            checks.append(check('project-manifest', 'fail', 'project-manifest-missing',
                                'the delivery profile needs a project manifest',
                                'pass --project-manifest FILE' + (' or --generate-manifest' if seam('manifest') else '')
                                + ' (docs/operations/project-manifest-installation.md)'))
    return checks


def validate(answers, allow_missing=False):
    """The answers' shape and scope, before any check or effect. With
    allow_missing, required values that are not given are left to
    missing_inputs (reported as failed checks) instead of refused here."""
    unknown = set(answers) - set(REQUIRED) - set(OPTIONAL)
    if unknown:
        raise ValueError('Unknown quickstart field(s): ' + ', '.join(sorted(unknown))
                         + ' (credentials are never part of the configuration)')
    missing = missing_inputs(answers)
    if missing and not allow_missing:
        raise ValueError('Missing quickstart value(s): '
                         + '; '.join(item['detail'] + ': ' + item['remedy'] for item in missing))
    for key, kind in OPTIONAL.items():
        if key in answers and (type(answers[key]) is not kind or (kind is str and not answers[key])):
            raise ValueError('Quickstart field %s must be a non-empty %s' % (key, kind.__name__))
    if answers.get('apiVersion') != API_VERSION or answers.get('kind') != KIND:
        raise ValueError('Unsupported quickstart configuration version or kind')
    if answers.get('cluster') and not install.CLUSTER_NAME.fullmatch(answers['cluster']):
        raise ValueError('Invalid cluster name: use 1-36 lowercase letters, digits or hyphens, starting with a letter')
    if answers.get('profile') and answers['profile'] not in PROFILES:
        raise ValueError('Quickstart profile must be one of: ' + ', '.join(PROFILES))
    if answers.get('provider', 'auto') not in ('auto', 'docker', 'podman'):
        raise ValueError('provider must be auto, docker or podman')
    if answers.get('githubAuth', 'none') not in ('none', 'gh-cli'):
        raise ValueError('githubAuth must be none or gh-cli')
    if not 0 <= answers.get('workers', 0) <= 4:
        raise ValueError('workers must be 0 to 4')
    if 'images' in answers and 'release' in answers:
        raise ValueError('Choose either images (a reviewed lock) or release (resolved automatically), not both')
    if answers.get('allowReleaseMismatch') and 'release' not in answers:
        raise ValueError('allowReleaseMismatch applies only to a release (--release)')
    if 'release' in answers and not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._/-]{0,127}', answers['release']):
        raise ValueError('Invalid release tag or revision')
    if 'resolvedRevision' in answers:
        if not re.fullmatch(r'[0-9a-f]{40}', answers['resolvedRevision']):
            raise ValueError('resolvedRevision must be a full 40-character commit SHA')
        if 'images' in answers or 'release' in answers:
            raise ValueError('resolvedRevision records the checkout\'s own images; remove it from quickstart.json to '
                             'install images or a release instead')
    if 'timeout' in answers and not re.fullmatch(r'[0-9]{1,4}[smh]', answers['timeout']):
        raise ValueError('timeout must look like 10m, 900s or 1h')
    if answers.get('modelCredentialFile') and not (answers.get('modelUpstream') or answers.get('modelPreset')):
        raise ValueError('modelCredentialFile requires modelUpstream')
    if answers.get('bridgeConfig') and not (answers.get('modelUpstream') or answers.get('modelPreset')):
        raise ValueError('bridgeConfig requires modelUpstream or modelPreset')
    if 'modelUpstream' in answers and 'modelPreset' in answers:
        raise ValueError('Choose either modelUpstream (a reviewed file) or modelPreset, not both')
    # The public endpoint of the remote-bridge preset (docs/operations/remote-model-bridge.md).
    if answers.get('modelUrl') and answers.get('modelPreset') != 'remote-bridge':
        raise ValueError('modelUrl applies only to modelPreset remote-bridge')
    if 'projectManifest' in answers and answers.get('generateManifest'):
        raise ValueError('Choose either projectManifest or generateManifest, not both')
    recorded = answers.get('recorded')
    if recorded is not None and (set(recorded) - {'mergeRulesetID', 'recordedAt', 'receipt'}
                                 or type(recorded.get('mergeRulesetID')) is not int
                                 or not 0 < recorded['mergeRulesetID'] < 2 ** 31
                                 or any(key in recorded and (type(recorded[key]) is not str or not recorded[key])
                                        for key in ('recordedAt', 'receipt'))):
        raise ValueError('Invalid recorded quickstart result')
    if answers.get('repository') == NO_REPOSITORY and answers.get('profile') not in (None, 'maintenance'):
        raise ValueError('repository ' + NO_REPOSITORY + ' is the maintenance placeholder; '
                         'choose a real OWNER/REPO or the maintenance profile')
    if answers.get('profile') == 'delivery':
        if answers.get('repository') and not project_install.REPOSITORY.fullmatch(answers['repository']):
            raise ValueError('The delivery profile needs a lowercase OWNER/REPO that you administer')
        if answers.get('githubAuth', 'gh-cli') != 'gh-cli':
            raise ValueError('The delivery profile publishes and merges with your gh session: githubAuth gh-cli')
    elif answers.get('profile'):
        if answers.get('repository') and not re.fullmatch(r'[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+', answers['repository']):
            raise ValueError('repository must be OWNER/REPO')
        for key in ('modelUpstream', 'modelPreset', 'modelCredentialFile', 'projectManifest', 'generateManifest',
                    'bridgeConfig', 'modelUrl', 'admissionFeedback'):
            if answers.get(key):
                raise ValueError(key + ' requires the delivery profile')
        # githubAuth gh-cli would hand the repository — a placeholder when it
        # was not given — to the GitHub client; maintenance connects to none.
        if answers['profile'] == 'maintenance' and answers.get('githubAuth', 'none') != 'none':
            raise ValueError('The maintenance profile has no repository access: githubAuth must be none '
                             '(choose the delivery or shadow profile to connect to GitHub)')
    return answers


FLAGS = {'cluster': 'cluster', 'repository': 'repository', 'profile': 'profile', 'provider': 'provider',
         'github_auth': 'githubAuth', 'images': 'images', 'release': 'release',
         'model_upstream': 'modelUpstream', 'model_credential_file': 'modelCredentialFile',
         'model_preset': 'modelPreset', 'project_manifest': 'projectManifest',
         'generate_manifest': 'generateManifest', 'workers': 'workers', 'timeout': 'timeout',
         'skip_model_probe': 'skipModelProbe', 'flow_console': 'flowConsole',
         'allow_release_mismatch': 'allowReleaseMismatch', 'bridge_config': 'bridgeConfig', 'model_url': 'modelUrl'}

# The exit status of an intentional stop for review (not a failure).
REVIEW_EXIT = 3


class ReviewStop(Exception):
    """An intentional stop: a generated file must be reviewed before the rerun."""

    def __init__(self, message, files):
        super().__init__(message)
        self.message = message
        self.files = files


def ask(question, default=None, choices=None, prompt=input):
    """One interactive answer; Enter keeps the default."""
    suffix = (' [' + '/'.join(choices) + ']' if choices else '') + (' (default: %s)' % default if default not in (None, '') else '')
    while True:
        value = prompt(question + suffix + ': ').strip() or (default or '')
        if choices and value not in choices:
            print('Choose one of: ' + ', '.join(choices), file=sys.stderr)
            continue
        if value:
            return value


def confirm(question, prompt=input):
    return prompt(question + ' [y/N]: ').strip().lower() in ('y', 'yes')


def _applies(when, profile):
    """Whether a registry entry default applies to a quickstart profile:
    the delivery bundle, or a LocalInstallation field the profile turns on.
    None: quickstart computes the default in its own code."""
    if when is None:
        return False
    return profile == 'delivery' if when == install_options.DELIVERY_BUNDLE else PROFILES[profile].get(when) is True


def collect(args, interactive, prompt=input):
    """The answers: quickstart.json, then flags (which must agree), then
    prompts for what is still missing (interactive only)."""
    answers = load(args.config) if args.config else {'apiVersion': API_VERSION, 'kind': KIND}
    for flag, key in FLAGS.items():
        value = getattr(args, flag)
        if value is None or value is False:
            continue
        if isinstance(value, Path):
            value = str(value.expanduser().resolve())
        if key in answers and answers[key] != value:
            raise ValueError('Flag --%s conflicts with %s in the quickstart configuration; edit the file or drop the flag'
                             % (flag.replace('_', '-'), key))
        answers[key] = value
    if getattr(args, 'no_admission_feedback', False):
        if answers.get('admissionFeedback') is True:
            raise ValueError('Flag --no-admission-feedback conflicts with admissionFeedback in the quickstart '
                             'configuration; edit the file or drop the flag')
        answers['admissionFeedback'] = False
    if interactive:
        if 'cluster' not in answers:
            answers['cluster'] = ask('Cluster name (a new kind cluster on this host)', DEFAULT_CLUSTER, prompt=prompt)
        if 'profile' not in answers:
            answers['profile'] = ask('Profile: delivery (issue to merged PR), shadow (watch only), maintenance (no repository access)',
                                     'delivery', list(PROFILES), prompt=prompt)
        delivery = answers['profile'] == 'delivery'
        if 'repository' not in answers and answers['profile'] != 'maintenance':
            answers['repository'] = ask('GitHub repository OWNER/REPO' + (' you administer' if delivery else ''),
                                        None if delivery else 'os-santiago/ai-sdlc', prompt=prompt)
        if delivery and not (answers.get('modelUpstream') or answers.get('modelPreset')):
            if seam('model'):
                answers['modelPreset'] = ask('Model preset (or a path to a reviewed upstream JSON)', prompt=prompt)
                if Path(answers['modelPreset']).expanduser().is_file():
                    answers['modelUpstream'] = str(Path(answers.pop('modelPreset')).expanduser().resolve())
                elif answers['modelPreset'] == 'remote-bridge' and not answers.get('modelUrl'):
                    answers['modelUrl'] = ask('Public model endpoint https://NAME/v1/chat/completions', prompt=prompt)
            else:
                answers['modelUpstream'] = str(Path(ask('Model upstream JSON file (docs/operations/model-gateway-adapters.md)',
                                                        prompt=prompt)).expanduser().resolve())
            credential = prompt('Model credential file, if the upstream needs a bearer token (Enter for none): ').strip()
            if credential:
                answers['modelCredentialFile'] = str(Path(credential).expanduser().resolve())
        if delivery and not (answers.get('projectManifest') or answers.get('generateManifest')):
            hint = ' (Enter to generate one)' if seam('manifest') else ''
            manifest = prompt('Project manifest JSON file' + hint + ': ').strip()
            if manifest:
                answers['projectManifest'] = str(Path(manifest).expanduser().resolve())
            elif seam('manifest'):
                answers['generateManifest'] = True
        # With the resolver, the images default to this checkout's own signed
        # publication (checked with the other prerequisites).
        if not (answers.get('images') or answers.get('release')) and delivery and not seam('images'):
            answers['images'] = str(Path(ask('Image lock (images.lock.json from tools/install_images.py --include-console)',
                                             prompt=prompt)).expanduser().resolve())
    profile = answers.get('profile')
    if profile == 'maintenance' and not answers.get('repository'):
        answers['repository'] = NO_REPOSITORY
    # The quickstart's own defaults, named and justified in the option
    # registry (install_options.ENTRY_DEFAULTS): with the delivery profile,
    # gh-cli, the flow console and admission feedback (an issue admission
    # blocks gets a comment naming the fix, docs/operations/admission-feedback.md).
    for default in install_options.entry_defaults(install_options.QUICKSTART):
        if profile in PROFILES and _applies(default.when, profile):
            answers.setdefault(install_options.BY_FLAG[default.flag].quickstart, default.value)
    # Missing required values are reported with the prerequisites
    # (missing_inputs); main validates strictly before any effect.
    return validate(answers, allow_missing=True)


# Prerequisites -----------------------------------------------------------


def port_free(port, address='127.0.0.1'):
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
        try:
            probe.bind((address, port))
        except OSError:
            return False
    return True


def resolve_provider(provider, which=shutil.which):
    if provider in (None, 'auto'):
        return next((p for p in ('docker', 'podman') if which(p)), None)
    return provider


def provider_remedy(provider):
    if provider == 'podman':
        return 'start Podman (systemctl --user start podman.socket, or podman machine start) and rerun'
    return 'start Docker (systemctl start docker) and make sure your user may use it, then rerun'


def prerequisites(answers, run=install.run, which=shutil.which, version=None, system=None, machine=None,
                  inotify=install.host_prerequisites, observe=host_resources.observe, free=port_free,
                  manifest=None, workdir=None):
    """Read-only checks, each with a reason code and, when not ok, a remedy.
    Required values that were not given are failed checks too; the checks
    that need them (resources, cluster name) are then skipped."""
    checks = []
    version = version or sys.version_info[:3]
    system, machine = system or platform.system(), machine or platform.machine()
    if system != 'Linux' or machine not in ('x86_64', 'amd64'):
        checks.append(check('platform', 'fail', 'platform-unsupported', system + ' ' + machine,
                            'use a Linux amd64 host; other platforms are not yet validated'))
    else:
        checks.append(check('platform', 'ok', 'platform-supported', system + ' ' + machine))
    checks.append(check('git', 'ok', 'git-found', which('git')) if which('git') else
                  check('git', 'fail', 'git-missing', 'git is not on PATH', 'install Git with your package manager'))
    shown = '.'.join(str(part) for part in version)
    checks.append(check('python', 'ok', 'python-supported', shown) if tuple(version[:2]) >= MINIMUM_PYTHON else
                  check('python', 'fail', 'python-too-old', shown,
                        'install Python %d.%d or newer and run ./install.sh with it' % MINIMUM_PYTHON))
    provider = resolve_provider(answers.get('provider'), which)
    if not provider or not which(provider):
        checks.append(check('container-runtime', 'fail', 'container-runtime-missing',
                            'neither docker nor podman is on PATH' if not provider else provider + ' is not on PATH',
                            'install Podman or Docker, then rerun'))
    else:
        result = run([provider, 'info'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
        checks.append(check('container-runtime', 'ok', 'container-runtime-ready', {'provider': provider})
                      if result.returncode == 0 else
                      check('container-runtime', 'fail', 'container-runtime-unavailable', provider + ' info failed',
                            provider_remedy(provider)))
    if answers.get('githubAuth') == 'gh-cli':
        if not which('gh'):
            checks.append(check('github-auth', 'fail', 'gh-missing', 'the GitHub CLI (gh) is not on PATH',
                                'install the GitHub CLI (https://cli.github.com/) and run gh auth login'))
        else:
            # The output is discarded: it can name the account's token scopes.
            result = run(['gh', 'auth', 'status', '--hostname', 'github.com'], stdout=subprocess.DEVNULL,
                         stderr=subprocess.DEVNULL, check=False)
            checks.append(check('github-auth', 'ok', 'gh-authenticated', 'gh is logged in to github.com')
                          if result.returncode == 0 else
                          check('github-auth', 'fail', 'gh-not-authenticated', 'gh is not logged in to github.com',
                                'run gh auth login as the account that administers '
                                + (answers.get('repository') or 'the repository')))
    try:
        observed = inotify()
        checks.append(check('host-limits', 'ok', 'inotify-limits-sufficient', observed))
    except (OSError, ValueError) as error:
        checks.append(check('host-limits', 'fail', 'inotify-limits-low', str(error).split('. ')[0],
                            'run sudo ./install.sh host --configure-host (this boot only), or apply '
                            'runtime/k8s/deploy/local/host-prerequisites.json with your host configuration'))
    if answers.get('profile') and answers.get('cluster'):
        checks.append(resources(answers, observe, manifest))
    checks.append(check('console-port', 'ok', 'console-port-free', {'port': CONSOLE_PORT})
                  if free(CONSOLE_PORT) else
                  check('console-port', 'warn', 'console-port-busy', {'port': CONSOLE_PORT},
                        './install.sh console picks another free local port'))
    if answers.get('cluster'):
        checks.append(existing_state(answers['cluster']))
    bridge = bridge_check(answers, provider, run)
    if bridge is not None:
        checks.append(bridge)
    checks.extend(input_checks(answers, workdir))
    return checks


def upstream_url(answers):
    """The model upstream URL quickstart will install, when known before
    any file is generated: the reviewed upstream's, or the local-bridge
    preset's default address."""
    if answers.get('modelUpstream'):
        try:
            return json.loads(Path(answers['modelUpstream']).read_text()).get('url')
        except (OSError, ValueError, AttributeError):
            return None
    if answers.get('modelPreset') == 'remote-bridge':
        return answers.get('modelUrl')
    if answers.get('modelPreset') == 'local-bridge':
        import install_model_presets
        return 'http://%s:%d/v1/chat/completions' % (install_model_presets.BRIDGE_ADDRESS,
                                                     install_model_presets.BRIDGE_PORT)
    return None


def bridge_check(answers, provider, run, down=None):
    """A local-bridge upstream whose kind bridge interface is absent fails
    before anything else runs (#1125); None when it does not apply."""
    if answers.get('skipModelProbe') or not provider:
        return None
    url = upstream_url(answers)
    if not url:
        return None
    import install_model_bridge
    report = (down or install_model_bridge.bridge_down)(url, provider, run)
    if report is None:
        return None
    return check('model-bridge', 'fail', report['reason'], report['detail'],
                 '; '.join('%d. %s' % (n, step) for n, step in enumerate(report['remedy'], 1))
                 + ' (' + install_model_bridge.DOCS + ')')


def resources(answers, observe, manifest):
    settings = PROFILES[answers['profile']]
    state = install.state_dir(answers['cluster'])
    creating = not (state / 'ownership.json').exists()
    chosen = host_resources.selection(profile=settings['profile'], independent_review=bool(settings.get('independentReview')),
                                      workers=answers.get('workers', 0), flow_console=bool(answers.get('flowConsole')),
                                      project_manifest=manifest)
    try:
        with contextlib.redirect_stderr(io.StringIO()):
            report = host_resources.check(chosen, host_resources.estimate(chosen), observe({'caches': None}), 'warn',
                                          host_resources.margin_percent(None), creating)
    except (OSError, ValueError) as error:
        return check('host-resources', 'warn', 'host-resources-not-observed', str(error),
                     'see docs/operations/kind-node-resources.md#host-resource-budget')
    detail = {'verdict': report['verdict'], 'planningPeakMiB': report['estimate']['memoryMiB'],
              'plannedCPUs': report['estimate']['cpus'],
              **({'availableMiB': report['availableForClusterMiB']} if 'availableForClusterMiB' in report else {})}
    if report['verdict'] == 'exceeds':
        return check('host-resources', 'warn', 'host-resources-short', dict(detail, shortfalls=report['shortfalls']),
                     '; '.join(report['remedies']))
    return check('host-resources', 'ok', 'host-resources-fit', detail)


def existing_state(cluster):
    state = install.state_dir(cluster)
    for marker in ('konflux-ownership.json', 'openshift-ownership.json'):
        if (state / marker).exists():
            return check('cluster-name', 'fail', 'cluster-name-other-platform',
                         'the state of cluster ' + cluster + ' belongs to another platform',
                         'choose another --cluster name')
    if (state / 'ownership.json').exists():
        return check('cluster-name', 'ok', 'installation-exists',
                     'cluster ' + cluster + ' is installer-owned; quickstart reconciles it')
    return check('cluster-name', 'ok', 'cluster-new', 'a new kind cluster ' + cluster + ' will be created')


def input_checks(answers, workdir=None):
    checks = missing_inputs(answers)
    for key, label in (('modelUpstream', 'model-upstream'), ('modelCredentialFile', 'model-credential'),
                       ('projectManifest', 'project-manifest'), ('images', 'image-lock'),
                       ('bridgeConfig', 'bridge-config')):
        if answers.get(key) and not Path(answers[key]).is_file():
            checks.append(check(label, 'fail', label + '-missing', answers[key] + ' is not a file',
                                'pass an existing file or fix the path in quickstart.json'))
    if answers.get('images') and Path(answers['images']).is_file():
        checks.append(image_check(Path(answers['images']), bool(answers.get('flowConsole'))))
    if answers.get('release') and seam('images') is None:
        checks.append(check('image-lock', 'fail', 'image-resolver-unavailable',
                            'automatic image lock resolution is not available in this checkout',
                            'resolve it with python3 tools/install_images.py --run RUN_ID --revision SHA '
                            '--include-console --output DIR and pass --images DIR/images.lock.json'))
    if answers.get('modelPreset') and seam('model') is None:
        checks.append(check('model-upstream', 'fail', 'model-presets-unavailable',
                            'model presets are not available in this checkout',
                            'write the upstream JSON (docs/operations/model-gateway-adapters.md) and pass --model-upstream'))
    if answers.get('generateManifest') and seam('manifest') is None:
        checks.append(check('project-manifest', 'fail', 'manifest-generator-unavailable',
                            'the manifest generator is not available in this checkout',
                            'write the manifest (docs/operations/project-manifest-installation.md) and pass --project-manifest'))
    if checkout_images(answers):
        checks.append(checkout_image_check(answers, workdir))
    return checks


# The installer checkout's own images ---------------------------------------

# What to do when the checkout's own commit has no installable publication.
IMAGE_REMEDY = ('run ./install.sh from a checkout of a release (git checkout TAG) and pass --release TAG, or pass '
                '--images DIR/images.lock.json resolved with python3 tools/install_images.py --run RUN_ID '
                '--revision SHA --include-console --output DIR')
# Reason codes for the resolver's named refusals (install_images_auto).
REFUSALS = {'InstallerRevisionUnknown': 'image-checkout-revision-unknown',
            'RevisionNotOnMain': 'image-checkout-not-on-main',
            'NoSignedRun': 'image-checkout-no-signed-run',
            'RunPending': 'image-checkout-run-pending',
            'GitHubAuthenticationRequired': 'image-checkout-github-auth-required',
            'VerificationFailed': 'image-lock-verification-failed',
            'CachedLockInvalid': 'image-lock-cached-invalid'}


class CheckoutImagesUnresolved(ValueError):
    """An ordinary resolver error (network, unexpected response) for the
    checkout's images, carried as a named reason like the resolver's refusals."""

    reason = 'CheckoutImagesUnresolved'

    def __init__(self, message):
        super().__init__(message)
        self.message = message


def checkout_images(answers):
    """True when the images default to the installer checkout's own commit:
    neither --images nor --release, and the profile installs images that the
    committed lock does not pin (delivery, or the flow console)."""
    return (not answers.get('images') and not answers.get('release')
            and (answers.get('profile') == 'delivery' or bool(answers.get('flowConsole'))))


def checkout_image_dir(workdir, revision):
    return workdir / ('images-' + revision[:12])


def checkout_modified(root=None, runner=subprocess.run):
    """The checkout's uncommitted changes to the container inputs (paths), or
    None when Git cannot tell. Images are published for commits only, so a
    modified input means the installed code would differ from the images."""
    import install_images_auto
    root = root or install.ROOT
    # --untracked-files=all: the user's status.showUntrackedFiles must not hide
    # new files (or files inside new directories); --no-optional-locks: the
    # check never refreshes .git/index. Ignored files are not counted, which
    # matches what CI builds the images from.
    paths = ['/'.join(parts) for parts in install_images_auto.CONTAINER_INPUTS]
    try:
        result = runner(['git', '--no-optional-locks', '-C', str(root), 'status', '--porcelain', '-z',
                         '--untracked-files=all', '--', *paths],
                        stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=30, check=False)
    except (OSError, subprocess.SubprocessError):
        return None
    if result.returncode != 0:
        return None
    return [record[3:] for record in result.stdout.split('\0') if len(record) > 3]


def inside_container_inputs(path, root=None):
    """The container input of the checkout that contains path, or None."""
    import install_images_auto
    root = Path(root or install.ROOT).resolve()
    path = Path(path).resolve()
    for parts in install_images_auto.CONTAINER_INPUTS:
        source = root.joinpath(*parts)
        if path == source or source in path.parents:
            return '/'.join(parts)
    return None


def refusal_check(error, revision):
    """A failed image-lock check for a resolver refusal (or another error)."""
    name = getattr(error, 'reason', None)
    reason = REFUSALS.get(name, 'image-checkout-unresolved')
    detail = ('the images of this checkout\'s commit %s could not be resolved: %s'
              % (revision[:12], getattr(error, 'message', None) or str(error) or type(error).__name__))
    if reason == 'image-checkout-run-pending':
        remedy = 'wait until the containers run completes and rerun, or ' + IMAGE_REMEDY
    elif reason == 'image-checkout-github-auth-required':
        remedy = 'run gh auth login (read-only access is enough) and rerun, or ' + IMAGE_REMEDY
    elif reason == 'image-lock-cached-invalid':
        remedy = 'remove the image directory named above and rerun (it is resolved and verified again)'
    else:
        remedy = IMAGE_REMEDY
    return check('image-lock', 'fail', reason, detail, remedy)


def probe_publication(revision, directory, include_console):
    """Read-only: the signed publication of the checkout's commit, from an
    earlier verified set in the working directory (no network) or from the
    GitHub API. Signatures are verified when the lock is resolved."""
    import install_images_auto as auto
    if directory is not None and (directory.exists() or directory.is_symlink()):
        auto.validate_set(directory, revision, include_console, False)
        resolution = auto.decode((directory / auto.RESOLUTION).read_bytes())
        return {'revision': revision, 'imageRevision': resolution['imageRevision'], 'run': resolution['run'],
                'match': resolution['match'], 'verified': str(directory)}
    run_id, image_revision, match = auto.find_publication(auto.github_client(), revision,
                                                          lambda: auto.checkout_fingerprint(revision))
    return {'revision': revision, 'imageRevision': image_revision, 'run': run_id, 'match': match}


def checkout_image_check(answers, workdir=None):
    """Whether the installer checkout's own commit has signed images to install."""
    if seam('images') is None:
        return check('image-lock', 'fail', 'image-resolver-unavailable',
                     'automatic image lock resolution is not available in this checkout', IMAGE_REMEDY)
    revision = installer_revision()
    if revision is None:
        return check('image-lock', 'fail', 'image-checkout-revision-unknown',
                     str(install.ROOT) + ' is not a Git checkout with a readable HEAD commit', IMAGE_REMEDY)
    recorded = answers.get('resolvedRevision')
    if recorded and recorded != revision:
        return check('image-lock', 'fail', 'image-revision-changed',
                     'quickstart.json recorded the images of %s, but this checkout is now at %s'
                     % (recorded[:12], revision[:12]),
                     'git checkout %s to reconcile the same installation, or remove resolvedRevision from '
                     'quickstart.json to install the images of %s' % (recorded, revision[:12]))
    if workdir is not None:
        inside = inside_container_inputs(workdir)
        if inside:
            return check('image-lock', 'fail', 'workdir-inside-container-inputs',
                         'the working directory %s is inside %s of this checkout; the files quickstart writes there '
                         'would count as uncommitted changes to the container inputs' % (workdir, inside),
                         'choose a --workdir outside runtime/k8s, tools, install.sh and .github/workflows/containers.yml '
                         '(the default ~/.config/ai-sdlc/quickstart/CLUSTER is)')
    modified = checkout_modified()
    if modified is None or modified:
        return check('image-lock', 'fail', 'image-checkout-modified',
                     'this checkout has uncommitted changes to the container inputs (%s); signed images exist only '
                     'for published commits' % (', '.join(modified[:5]) + (', ...' if len(modified) > 5 else '')
                                                if modified else 'git status failed'),
                     'commit and publish them, run from a clean checkout, or ' + IMAGE_REMEDY)
    directory = checkout_image_dir(workdir, revision) if workdir is not None else None
    try:
        detail = probe_publication(revision, directory, bool(answers.get('flowConsole')))
    except (ValueError, OSError, subprocess.SubprocessError) as error:
        return refusal_check(error, revision)
    return check('image-lock', 'ok', 'image-lock-checkout', detail)


def image_check(path, console):
    """The image lock and, for the console, its pin beside it, as local reads them."""
    try:
        lock = install.image_lock(path)
        if console:
            install.console_images(path.parent / 'console-images.json', lock)
    except (OSError, ValueError) as error:
        return check('image-lock', 'fail', 'image-lock-invalid', str(error),
                     'resolve a new lock with python3 tools/install_images.py --run RUN_ID --revision SHA '
                     '--include-console --output NEW_DIR and pass --images NEW_DIR/images.lock.json')
    return check('image-lock', 'ok', 'image-lock-valid', {'revision': lock['image'].get('tag')})


def print_checks(checks, stream=None):
    stream = stream or sys.stderr
    for item in checks:
        detail = item['detail'] if isinstance(item['detail'], str) else json.dumps(item['detail'], sort_keys=True)
        print('[%s] %s: %s (%s)' % (item['status'], item['id'], detail, item['reason']), file=stream)
        if item['status'] != 'ok' and item['remedy']:
            print('       remedy: ' + item['remedy'], file=stream)


# Reviewed files ----------------------------------------------------------


def write_json(path, document):
    path.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile('w', dir=path.parent, delete=False, prefix='.' + path.name) as output:
        output.write(json.dumps(document, indent=2) + '\n')
    Path(output.name).replace(path)


def materialize(answers, workdir, notes=None, *, mark_outputs=False):
    """Run the optional generators and return the concrete input files.
    notes, when a list, receives the model preset's next steps (paths and
    flags only, never a credential value)."""
    # Resolve matrix choices before claiming the workdir or invoking generators.
    write_proposal = None
    if answers.get('generateManifest'):
        proposed = workdir / 'project-manifest.proposed.json'
        review = proposed.with_name(proposed.name + '.review.md')
        # Only a complete pair (manifest and its notes) counts as proposed. A
        # manifest whose notes are gone may hold the user's edits: never
        # regenerate over it.
        if (proposed.exists() or proposed.is_symlink()) and not review.is_file():
            raise ValueError('The proposed project manifest ' + str(proposed) + ' exists but its review notes ' + str(review)
                             + ' are gone; it may hold your edits, so it is not regenerated. Restore the notes to use it, '
                             'or remove the manifest to generate a new proposal')
        if not proposed.is_file():
            # A form already there may hold the operator's edits: keep it.
            write_proposal = seam('manifest')(answers['repository'], output=proposed,
                                              force=True, keep_existing_form=True)
    if mark_outputs:
        workdir.mkdir(parents=True, exist_ok=True)
        write_json(workdir / MARKER, {'writtenBy': 'install.sh quickstart', 'files': list(OUTPUTS)})

    files = {key: Path(answers[key]) for key in PATHS if answers.get(key)}
    if checkout_images(answers):
        # The installer checkout's own commit (#1123): the resolver verifies it
        # exactly as a release (strict signatures), and the release/installer
        # revision guard holds because both are the same commit.
        revision = installer_revision()
        if revision is None:
            raise ValueError('The installer checkout revision is unknown; ' + IMAGE_REMEDY)
        try:
            lock = Path(seam('images')(None, include_console=bool(answers.get('flowConsole')), include_delivery=False,
                                       output_dir=checkout_image_dir(workdir, revision)))
        except (ValueError, OSError, subprocess.SubprocessError) as error:
            if hasattr(error, 'reason'):
                raise   # a named refusal of the resolver
            raise CheckoutImagesUnresolved(str(error) or type(error).__name__) from None
        release_revision_check(lock, dict(answers, release=revision))
        answers['resolvedRevision'] = revision
        files['images'] = lock
    elif answers.get('release'):
        safe = re.sub(r'[^A-Za-z0-9._-]', '-', answers['release'])
        output = workdir / ('images-' + safe)
        lock = output / 'images.lock.json'
        if not lock.is_file():
            # The resolver refuses an existing output directory; an
            # interrupted earlier attempt leaves one without a lock.
            if output.exists():
                raise ValueError('Remove the incomplete image lock directory ' + str(output) + ' and rerun')
            lock = Path(seam('images')(answers['release'], include_console=bool(answers.get('flowConsole')),
                                       output_dir=output))
        release_revision_check(lock, answers)
        files['images'] = lock
    if answers.get('modelPreset'):
        settings = {}
        if answers['modelPreset'] == 'remote-bridge':
            # The operator's service token (the --model-credential-file) is
            # copied into the generated set; without one, a random token is
            # generated once and reused on reruns.
            settings = {'url': answers.get('modelUrl'),
                        'token_file': Path(answers['modelCredentialFile']) if answers.get('modelCredentialFile') else None}
        generated = seam('model')(answers['modelPreset'], output_dir=workdir / 'model', **settings)
        files['modelUpstream'] = Path(generated['modelUpstream'])
        if notes is not None:
            # The preset's next steps name files and flags, never a credential
            # value (for example: restart the service after a token copy).
            notes.extend(str(note) for note in generated.get('notes') or ())
        if generated.get('modelCredentialFile'):
            files['modelCredentialFile'] = Path(generated['modelCredentialFile'])
    if answers.get('generateManifest'):
        if write_proposal is not None:
            proposed = Path(write_proposal())
            # A generated manifest is a proposal: stop so it is reviewed before
            # anything is installed; the rerun reuses the (edited) proposal.
            # The generator also proposes the target repository's issue form
            # (#1340), which the operator commits there; quickstart never does.
            form = proposed.with_name(proposed.name + '.issue-form.yml')
            message = ('REVIEW BEFORE USE: review and edit the proposed project manifest ' + str(proposed)
                       + ' (notes: ' + str(review) + ')')
            reviewed = [proposed, review]
            if form.is_file():
                message += ('; commit the proposed issue form ' + str(form) + ' to ' + answers['repository']
                            + ' as .github/ISSUE_TEMPLATE/ai-sdlc.yml (docs/bring-your-own-repository.md#issue-form)')
                reviewed.append(form)
            raise ReviewStop(message, reviewed)
        files['projectManifest'] = proposed
    files.setdefault('images', install.LOCAL / 'images.lock.json')
    return files


def installer_revision():
    """The installer checkout's HEAD commit, or None when it is unknown."""
    try:
        import install_images_auto
        return install_images_auto.checkout_revision(install.ROOT)
    except (ImportError, ValueError):
        return None


def release_revision_check(lock, answers):
    """Refuse (or, with allowReleaseMismatch, warn about) release images that
    were not resolved for the commit the installer, chart and migrations come
    from. Without --release the committed lock (or --images) is used and
    nothing is compared."""
    requested = image = tag = None
    try:
        resolution = json.loads((Path(lock).parent / 'resolution.json').read_text())
        requested, image = resolution.get('requestedRevision'), resolution.get('imageRevision')
        tag = resolution.get('requestedTag')
    except (OSError, ValueError, AttributeError):
        pass
    if not isinstance(requested, str):
        try:
            requested = image = json.loads(Path(lock).read_text())['image']['tag']
        except (OSError, ValueError, KeyError, TypeError):
            requested = None
    head = installer_revision()
    if head is not None and requested == head:
        return
    release = answers['release']
    detail = ('release %s resolves to commit %s (images built at %s), but this installer checkout is at %s; the '
              'installer, chart and migrations come from the checkout'
              % (release, (requested or 'unknown')[:12], (image or requested or 'unknown')[:12],
                 head[:12] if head else 'an unknown revision (not a Git checkout)'))
    # The resolved tag (not a selector such as `latest`), else the full commit.
    target = tag if isinstance(tag, str) and tag != 'latest' and re.fullmatch(r'v[0-9][0-9A-Za-z.+-]{0,63}', tag) \
        else requested if isinstance(requested, str) and re.fullmatch(r'[0-9a-f]{40}', requested) else release
    remedy = ('run ./install.sh from a checkout of that release (git checkout %s), or omit --release to install '
              'the committed or --images lock instead' % target)
    if answers.get('allowReleaseMismatch'):
        print('WARNING: ' + detail + '. Continuing because of --allow-release-mismatch; recommended: ' + remedy + '.',
              file=sys.stderr)
        return
    raise ValueError('Release images differ from the installer: ' + detail + '. Recommended: ' + remedy
                     + '. Pass --allow-release-mismatch to install them anyway.')


def manifest_copy(source, answers):
    """The installation's manifest: the source with merge.rulesetID set to
    the recorded ruleset, or to the documented placeholder until the first
    local run creates the rule."""
    manifest = json.loads(Path(source).read_text())
    if not isinstance(manifest, dict) or not isinstance(manifest.get('merge'), dict):
        raise ValueError('The project manifest needs a merge section (docs/operations/project-manifest-installation.md)')
    manifest = copy.deepcopy(manifest)
    recorded = (answers.get('recorded') or {}).get('mergeRulesetID')
    current = manifest['merge'].get('rulesetID')
    if recorded is not None and type(current) is int and current not in (RULESET_PLACEHOLDER, recorded):
        raise ValueError('The source manifest now sets merge.rulesetID %d but quickstart.json recorded %d: set the '
                         'source to %d, or remove "recorded" from quickstart.json to use %d'
                         % (current, recorded, recorded, current))
    if recorded is not None:
        manifest['merge']['rulesetID'] = recorded
    elif type(manifest['merge'].get('rulesetID')) is not int or manifest['merge']['rulesetID'] <= 0:
        manifest['merge']['rulesetID'] = RULESET_PLACEHOLDER
    return manifest


MARKER = '.quickstart-outputs.json'
OUTPUTS = ('quickstart.json', 'install.json', 'project-manifest.json')


def guard_workdir(workdir, config, sources):
    """Refuse a working directory quickstart would clobber: it must be new or
    empty, hold only the --config file being reused, or carry the marker of
    an earlier quickstart run; no output may be one of the input files."""
    outputs = [workdir / name for name in OUTPUTS]
    for output in outputs:
        for source in sources:
            if output.resolve() == Path(source).resolve() or (
                    output.exists() and Path(source).exists() and os.path.samefile(output, source)):
                raise ValueError('Input %s is the quickstart output %s; choose a new --workdir (quickstart never '
                                 'writes over its inputs)' % (source, output))
    if not workdir.exists():
        return
    if not workdir.is_dir() or workdir.is_symlink():
        raise ValueError('--workdir %s is not a plain directory' % workdir)
    if (workdir / MARKER).is_file():
        return
    entries = [entry for entry in workdir.iterdir()]
    if not entries or (config is not None and len(entries) == 1 and entries[0].resolve() == Path(config).resolve()):
        return
    raise ValueError('Working directory %s already holds files quickstart did not write; choose a new or empty '
                     '--workdir (quickstart writes %s there)' % (workdir, ', '.join(OUTPUTS)))


def installation(answers, files, manifest_path):
    """The LocalInstallation document in the exact `local --config` format."""
    document = {'apiVersion': 'ai-sdlc.io/local-install/v1', 'kind': 'LocalInstallation',
                'cluster': answers['cluster'], 'provider': answers.get('provider', 'auto'),
                'repository': answers['repository'], 'environment': DEFAULT_ENVIRONMENT,
                'images': str(Path(files['images']).resolve())}
    document.update(PROFILES[answers['profile']])
    if manifest_path is not None:
        document['projectManifest'] = manifest_path.name
    return document


def cli_options(answers, files, command):
    """The options local takes outside --config (credentials stay explicit)."""
    options = []
    if answers.get('githubAuth', 'none') != 'none':
        options += ['--github-auth', answers['githubAuth']]
    if answers.get('flowConsole'):
        options.append('--flow-console')
    if answers.get('admissionFeedback'):
        options.append('--admission-feedback')
    if files.get('modelUpstream'):
        options += ['--model-upstream', str(files['modelUpstream'])]
        if answers.get('skipModelProbe'):
            options.append('--skip-model-probe')
        if files.get('modelCredentialFile') and command == 'local':
            options += ['--model-credential-file', str(files['modelCredentialFile'])]
        if files.get('bridgeConfig') and command == 'local':
            options += ['--bridge-config', str(files['bridgeConfig'])]
    if answers.get('workers'):
        options += ['--workers', str(answers['workers'])]
    if answers.get('timeout') and command == 'local':
        options += ['--timeout', answers['timeout']]
    return options


def persisted(answers, config_path):
    """quickstart.json content: input paths relative to it when beside it."""
    document = {}
    for key in REQUIRED + tuple(OPTIONAL):
        if key not in answers:
            continue
        value = answers[key]
        if key in PATHS:
            path = Path(value)
            try:
                value = str(path.relative_to(config_path.parent))
            except ValueError:
                value = str(path)
        document[key] = value
    return document


# Install -----------------------------------------------------------------


def run_installer(argv):
    """install.main for one command; its standard output (plan or report
    JSON) is returned, its standard error passes through."""
    output = io.StringIO()
    with contextlib.redirect_stdout(output):
        status = install.main(argv)
    if status:
        raise ValueError('./install.sh ' + argv[0] + ' exited with status %d' % status)
    return output.getvalue()


def plan_summary(plan):
    lines = ['cluster: ' + str(plan.get('cluster')) + ' (' + str(plan.get('platform')) + ')',
             'repository: ' + str(plan.get('repository')) + ', environment ' + str(plan.get('environment')),
             'mode: ' + str(plan.get('mode')) + '; review %s, publication %s, merge %s, flow console %s' % tuple(
                 'on' if plan.get(key) else 'off' for key in
                 ('independentReviewEnabled', 'publicationEnabled', 'mergeEnabled', 'flowConsoleEnabled')),
             'images: ' + str(((plan.get('images') or {}).get('image') or {}).get('tag', 'committed lock')),
             'GitHub access: ' + str(plan.get('githubAuth'))]
    if plan.get('publicationEnabled'):
        lines.append('admission feedback: ' + ('on (a blocked issue gets a comment naming the fix)'
                                               if plan.get('admissionFeedbackEnabled') else 'off'))
    if plan.get('modelUpstream'):
        lines.append('model upstream: ' + json.dumps(plan['modelUpstream'], sort_keys=True))
    budget = (plan.get('resourceBudget') or {}).get('estimate')
    if budget:
        lines.append('host planning peak: %.1f GiB memory, %s CPUs' % (budget['memoryMiB'] / 1024, budget['cpus']))
    lines.append('configuration digest: ' + str(plan.get('configurationDigest')))
    return lines


def merge_receipt(state, repository, ruleset_id, manifest):
    """The installer's receipt for the merge rule it created or adopted, read
    with the installer's own reader (owned regular file, never a link) and
    bound to this manifest's ruleset body."""
    import github_merge_install
    try:
        receipt = github_merge_install.read_receipt(state / 'merge-protection.json')
    except (OSError, ValueError):
        receipt = None
    if (receipt is None or receipt.get('state') != 'ready'
            or receipt.get('repository') != repository or receipt.get('id') != ruleset_id
            or receipt.get('manifestSHA256') != github_merge_install.body_sha256(project_install.ruleset_body(manifest))):
        raise ValueError('The installer reported merge rule %d but its receipt %s does not confirm it; '
                         'set merge.rulesetID by hand only after checking the rule in the repository settings'
                         % (ruleset_id, state / 'merge-protection.json'))
    return receipt


def install_local(answers, files, paths, local_argv, state):
    """local, recording the merge rule ID once when the first run creates it."""
    try:
        return run_installer(local_argv)
    except project_install.RulesetIDRequired as needed:
        if (answers.get('recorded') or {}).get('mergeRulesetID') == needed.ruleset_id or 'projectManifest' not in files:
            raise
        merge_receipt(state, answers['repository'], needed.ruleset_id, json.loads(paths['manifest'].read_text()))
        answers['recorded'] = {'mergeRulesetID': needed.ruleset_id,
                               'recordedAt': datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ'),
                               'receipt': str(state / 'merge-protection.json')}
        write_json(paths['manifest'], manifest_copy(files['projectManifest'], answers))
        write_json(paths['config'], persisted(answers, paths['config']))
        print('Merge rule: the installer created or adopted ruleset %d on %s. Recorded it as merge.rulesetID in %s '
              '(your source manifest is unchanged) and in %s; continuing.'
              % (needed.ruleset_id, answers['repository'], paths['manifest'], paths['config']), file=sys.stderr)
        return run_installer(local_argv)


def wait_ready(cluster, timeout, diagnose=None, sleep=time.sleep, clock=time.monotonic):
    """The doctor's report once the readiness checks pass, or at the deadline."""
    if diagnose is None:
        import install_doctor
        diagnose = install_doctor.diagnose
    deadline = clock() + timeout
    while True:
        report = diagnose(cluster, install.state_dir(cluster), install.tool_cache())
        states = {c['id']: c['status'] for c in report['checks']}
        if all(states.get(i) in ('ok', 'warn') for i in READY_CHECKS) or clock() >= deadline:
            return report
        sleep(10)


def label_exists(repository, label=TRIGGER_LABEL, run=subprocess.run, which=shutil.which):
    """Whether the repository already has the trigger label (for example
    created by ./install.sh sample-target), read with gh; False when it
    cannot be read, so the step is shown."""
    if not which('gh'):
        return False
    try:
        result = run(['gh', 'label', 'list', '--repo', repository, '--search', label, '--json', 'name',
                      '--limit', '100'], capture_output=True, text=True, check=False, timeout=30)
        names = json.loads(result.stdout or '[]') if result.returncode == 0 else []
    except (OSError, ValueError, subprocess.SubprocessError):
        return False
    return isinstance(names, list) and any(isinstance(n, dict) and n.get('name') == label for n in names)


def next_steps(answers, console_port, label_present=False):
    cluster, repository = answers['cluster'], answers['repository']
    steps = []
    if answers.get('flowConsole'):
        steps.append(['Open the flow console:  ./install.sh console --cluster ' + cluster,
                      'then browse to http://127.0.0.1:%d/ (another free port is chosen if it is busy)' % console_port])
    if answers['profile'] == 'delivery':
        if not label_present:
            steps.append(['Create the trigger label once:',
                          'gh label create %s --repo %s --description "Deliver with ai-sdlc"'
                          % (TRIGGER_LABEL, repository)])
        steps += [['File a small issue with an "## Acceptance criteria" list (docs/try-it.md#issue-format);',
                   './install.sh first-issue --repository %s prints a ready one for the sample targets (--yes files it):' % repository,
                   'gh issue create --repo %s --title "Report odd numbers" --body-file issue.md' % repository],
                  ['Label it as the account of your gh session:',
                   'gh issue edit NUMBER --repo %s --add-label %s' % (repository, TRIGGER_LABEL)],
                  ['Watch it in the console (type the issue number in the Issue filter).']]
    elif answers['profile'] == 'shadow':
        steps.append(['Label an issue %s in %s: the runtime admits and plans it without changing the repository.'
                      % (TRIGGER_LABEL, repository)])
    lines = ['', 'Next steps:']
    for number, step in enumerate(steps, 1):
        lines.append('  %d. %s' % (number, step[0]))
        lines += ['     ' + line for line in step[1:]]
    lines += ['  Diagnose any time:  ./install.sh doctor --cluster ' + cluster,
              '  Remove it:          ./install.sh uninstall --cluster ' + cluster + '   (a dry run until --yes)']
    return lines


def parser():
    result = argparse.ArgumentParser(prog='install.sh quickstart', description=__doc__.splitlines()[0])
    result.add_argument('--config', type=Path, help='Reviewed quickstart.json (written by an earlier run); rerun with it for the same installation')
    result.add_argument('--workdir', type=Path, help='New or empty directory (or one an earlier quickstart wrote) for the reviewed files (default: beside --config, else ~/.config/ai-sdlc/quickstart/CLUSTER)')
    result.add_argument('--yes', action='store_true', help='Non-interactive: no prompts and no confirmation (CI); every required value must be given')
    result.add_argument('--check', action='store_true', help='Only check the prerequisites, read-only, and exit')
    result.add_argument('--plan-only', action='store_true', help='Write the reviewed files into the working directory and show the plan; no cluster, container or GitHub change')
    result.add_argument('--open-console', action='store_true', help='After a healthy install, port-forward the console in the foreground')
    result.add_argument('--cluster')
    result.add_argument('--repository', help='GitHub OWNER/REPO the installation serves (delivery and shadow; maintenance uses none)')
    result.add_argument('--profile', choices=list(PROFILES), help='delivery (issue to merged pull request), shadow or maintenance')
    result.add_argument('--provider', choices=['auto', 'docker', 'podman'])
    result.add_argument('--github-auth', choices=['none', 'gh-cli'], help='GitHub credential source (maintenance: none only)')
    result.add_argument('--images', type=Path, help='Reviewed images.lock.json (with console-images.json beside it for the console); default for delivery or the console: the verified images of this checkout\'s own commit')
    result.add_argument('--release', help='Release tag or full commit SHA whose signed image lock is resolved automatically (default: this checkout\'s own commit)')
    result.add_argument('--allow-release-mismatch', action='store_true', default=None, help='Install --release images even when the release is not the commit this installer checkout is at (warns instead of refusing)')
    result.add_argument('--model-upstream', type=Path, help='Reviewed model upstream JSON (docs/operations/model-gateway-adapters.md)')
    result.add_argument('--model-credential-file', type=Path, help='File with the model bearer token; only its path is recorded')
    result.add_argument('--bridge-config', type=Path, help='Local model service configuration the installer may update with the new kind node addresses (allowedClients) before the rollout; a file you own (docs/quickstart.md#local-model-bridge)')
    result.add_argument('--model-preset', help='Generate the model upstream from a preset (when available): anthropic, openai-compatible, local-bridge or remote-bridge')
    result.add_argument('--model-url', help='remote-bridge: the public https://NAME/v1/chat/completions of the TLS front end (docs/operations/remote-model-bridge.md); --model-credential-file is then its service token')
    result.add_argument('--project-manifest', type=Path, help='Reviewed ai-sdlc.project/v1 manifest; quickstart installs a copy')
    result.add_argument('--generate-manifest', action='store_true', default=None, help='Propose a manifest from the repository (when available)')
    result.add_argument('--flow-console', action='store_true', default=None, help='Install the read-only flow console (default with delivery)')
    result.add_argument('--no-admission-feedback', action='store_true', help='Delivery: do not comment on an issue that admission did not start (on by default; docs/operations/admission-feedback.md)')
    result.add_argument('--workers', type=int)
    result.add_argument('--timeout', help='Rollout timeout passed to local (default 10m)')
    result.add_argument('--skip-model-probe', action='store_true', default=None)
    result.add_argument('--ready-timeout', type=int, default=600, help='Seconds to wait for the doctor readiness checks (default 600)')
    return result


def main(argv, prompt=input, interactive=None):
    args = parser().parse_args(argv)
    if interactive is None:
        interactive = not args.yes and sys.stdin.isatty()
    answers = collect(args, interactive, prompt)
    if args.workdir:
        workdir = args.workdir.expanduser().resolve()
    elif args.config:
        workdir = Path(args.config).resolve().parent
    elif answers.get('cluster'):
        workdir = default_workdir(answers['cluster']).expanduser().resolve()
    else:
        workdir = None   # reported as cluster-missing below
    if workdir is not None:
        paths = {'config': workdir / 'quickstart.json', 'installation': workdir / 'install.json',
                 'manifest': workdir / 'project-manifest.json'}
        sources = [answers[key] for key in PATHS if answers.get(key)]
        guard_workdir(workdir, args.config, sources)
    source_manifest = None
    if answers.get('projectManifest') and Path(answers['projectManifest']).is_file():
        source_manifest = manifest_copy(answers['projectManifest'], answers)

    print('Checking prerequisites (read-only)...', file=sys.stderr)
    checks = prerequisites(answers, manifest=source_manifest, workdir=workdir)
    print_checks(checks)
    if any(c['status'] == 'fail' for c in checks):
        print('Prerequisites failed: fix the items above and rerun; nothing was changed.', file=sys.stderr)
        return 1
    if args.check:
        return 0
    validate(answers)   # every required value is present past this point
    if not args.yes and not interactive and not args.plan_only:
        raise ValueError('Confirmation needed: rerun with --yes to install non-interactively (or --plan-only)')

    model_notes = []
    try:
        files = materialize(answers, workdir, notes=model_notes, mark_outputs=True)
    except ValueError as error:
        if not (checkout_images(answers) and hasattr(error, 'reason')):
            raise
        # The resolver refused the checkout's own images (a named refusal).
        print_checks([refusal_check(error, installer_revision() or 'unknown')])
        print('The image lock was not resolved: fix the item above and rerun; nothing was installed.', file=sys.stderr)
        return 1
    except ReviewStop as stop:
        # Not a failure: record the answers so the rerun is one command.
        write_json(paths['config'], persisted(answers, paths['config']))
        rerun = ['./install.sh', 'quickstart', '--config', str(paths['config'])] \
            + (['--yes'] if args.yes else []) + (['--plan-only'] if args.plan_only else [])
        print('Stopped for review: ' + stop.message + '.', file=sys.stderr)
        print('Nothing was installed. After reviewing, rerun: ' + shlex.join(rerun), file=sys.stderr)
        return REVIEW_EXIT
    for note in model_notes:
        print('Model service: ' + note, file=sys.stderr)
    guard_workdir(workdir, args.config, [str(path) for path in files.values()])
    manifest_path = None
    if files.get('projectManifest'):
        manifest_path = paths['manifest']
        write_json(manifest_path, manifest_copy(files['projectManifest'], answers))
    write_json(paths['installation'], installation(answers, files, manifest_path))
    install_config.load(paths['installation'])
    write_json(paths['config'], persisted(answers, paths['config']))
    plan_argv = ['plan', '--config', str(paths['installation'])] + cli_options(answers, files, 'plan')
    local_argv = ['local', '--config', str(paths['installation'])] + cli_options(answers, files, 'local')
    print('Reviewed files in %s: %s, %s%s.' % (workdir, paths['config'].name, paths['installation'].name,
                                               ', ' + paths['manifest'].name if manifest_path else ''), file=sys.stderr)
    print('Will run: ./install.sh ' + ' '.join(local_argv), file=sys.stderr)

    plan = json.loads(run_installer(plan_argv))
    print('\nPlan:', file=sys.stderr)
    for line in plan_summary(plan):
        print('  ' + line, file=sys.stderr)
    if manifest_path and (answers.get('recorded') or {}).get('mergeRulesetID') is None and plan.get('mergeEnabled'):
        print('  merge rule: created on the first run; quickstart records its ID and continues', file=sys.stderr)
    if args.plan_only:
        print('Plan only: only the working directory was written; nothing was installed. Rerun without '
              '--plan-only to install.', file=sys.stderr)
        return 0
    if not args.yes:
        if not interactive:
            raise ValueError('Confirmation needed: rerun with --yes to install non-interactively')
        if not confirm('Install now?', prompt):
            print('Not installed. Rerun with --config ' + str(paths['config']) + ' when ready.', file=sys.stderr)
            return 1

    state = install.state_dir(answers['cluster'])
    install_local(answers, files, paths, local_argv, state)
    print('Installed. Waiting for the runtime to report ready (up to %d s)...' % args.ready_timeout, file=sys.stderr)
    report = wait_ready(answers['cluster'], args.ready_timeout)
    print_checks([c for c in report['checks'] if c['status'] != 'ok'] or
                 [check('doctor', 'ok', 'healthy', 'every doctor check passed')])
    import install_console
    port = install_console.free_port(CONSOLE_PORT)
    present = answers['profile'] == 'delivery' and label_exists(answers['repository'])
    for line in next_steps(answers, port, present):
        print(line, file=sys.stderr)
    if not report['healthy']:
        print('The doctor reports failures above; fix them and rerun quickstart with --config ' + str(paths['config'])
              + ' (it reconciles the same installation).', file=sys.stderr)
        return 1
    if answers.get('flowConsole') and (args.open_console or (interactive and confirm('Open the flow console now?', prompt))):
        return install_console.main(['--cluster', answers['cluster'], '--port', str(port)])
    return 0
