"""Candidate-only installation inputs; never emits a workflow command."""
from collections import namedtuple
import hashlib
import ipaddress
import json
from pathlib import Path
import re
import secrets

# Generation budget bounds selectable at installation. The defaults are the
# reviewed profile; the maxima stay within the runtime's own limits (64 steps,
# the per-allocation model call cap modelmailbox.MaxRequests; 1,800 s,
# executor.MaxGenerationSeconds) and the lifecycle's 2,060 s ceiling
# (maxSeconds + 260 s, plus a toolchain's start). A budget of at most 900 s
# renders exactly the configuration it rendered before the 1,800 s maximum.
DEFAULT_GENERATION_SECONDS, MIN_GENERATION_SECONDS, MAX_GENERATION_SECONDS = 600, 600, 1800
DEFAULT_GENERATION_STEPS, MIN_GENERATION_STEPS, MAX_GENERATION_STEPS = 24, 24, 64
# With a model upstream every step may make one model call, each with a
# request of at most 128 KiB (modelmailbox.MaxRequestBytes). The input quota
# keeps its reviewed 4 MiB up to 32 steps (so those configurations and their
# digests are unchanged) and grows to one request bound per call above it:
# 6 MiB at 48 steps and 8 MiB at 64 steps, the runtime's allocation bound
# (modelmailbox.MaxAllocationInputBytes).
MAX_REQUEST_BYTES, BASE_INPUT_BYTES = 131072, 4194304
# Requested output tokens per model answer (the profile's maxTokens). The
# maximum is the runtime's own cap: executor profile validation, the mailbox
# RequestLimits and the bundled adapter contract all refuse more than 8192.
DEFAULT_ANSWER_TOKENS, MIN_ANSWER_TOKENS, MAX_ANSWER_TOKENS = 4096, 4096, 8192
# Generator tool budget: the profile's tools section (calls, and seconds each
# call may take). The bounds are the executor profile's own
# (internal/executor ToolProfile: 1-8 calls, 120-900 seconds within
# maxSeconds). Off by default: the profile then has no tools section.
MIN_TOOL_CALLS, MAX_TOOL_CALLS = 1, 8
DEFAULT_TOOL_SECONDS, MIN_TOOL_SECONDS, MAX_TOOL_SECONDS = 300, 120, 900
# Default tool window on OpenShift with a Kata (VM sandbox) RuntimeClass
# (#1194): a Maven build_test with database sidecars inside a Kata VM over
# CephFS caches takes about 4-5 minutes, so the kind-sized default cancels it.
# Applies only when --generation-tool-seconds is omitted; kind is unchanged.
SANDBOX_TOOL_SECONDS = 600
# The runtime's per-model-call window when the profile records none.
DEFAULT_CALL_SECONDS = 60
# The only catalog pipeline the runtime offers as a generator tool
# (internal/generatortools Offered); npm tools are not offered yet.
OFFERED_TOOL_PIPELINES = ('maven-build-test',)


def generation_budget(seconds=None, steps=None, model_upstream=False):
    """Validated (seconds, steps); None selects the reviewed default.

    More than 24 steps requires a model upstream, whose call ledger follows
    the steps. The bundled Codex adapter keeps its reviewed 16-call ledger, so
    extra tool steps there would rarely be reachable and only look larger."""
    seconds = DEFAULT_GENERATION_SECONDS if seconds is None else seconds
    steps = DEFAULT_GENERATION_STEPS if steps is None else steps
    if type(seconds) is not int or not MIN_GENERATION_SECONDS <= seconds <= MAX_GENERATION_SECONDS:
        raise ValueError('Generation seconds must be an integer from 600 to ' + str(MAX_GENERATION_SECONDS))
    if type(steps) is not int or not MIN_GENERATION_STEPS <= steps <= MAX_GENERATION_STEPS:
        raise ValueError('Generation steps must be an integer from 24 to ' + str(MAX_GENERATION_STEPS))
    if steps > DEFAULT_GENERATION_STEPS and model_upstream is not True:
        raise ValueError('--generation-steps above 24 requires --model-upstream: the bundled Codex adapter keeps '
                         'its 16-call provider ledger, which a larger step budget would not raise')
    return seconds, steps


def upstream_input_bytes(steps):
    """Cumulative request bytes of an upstream generation of steps calls."""
    return max(BASE_INPUT_BYTES, steps * MAX_REQUEST_BYTES)


def answer_tokens(tokens=None, model_upstream=False):
    """Validated per-answer token bound; None selects the reviewed default.

    The bound should fit a whole-file rewrite of a publishable file (up to
    32 KiB, about 10k tokens of code): a model whose patches are refused falls
    back to rewriting files, and a truncated answer stops the attempt. Above the
    default requires a model upstream: the bundled Codex adapter validates
    max_tokens but never applies it to the Codex CLI, so a larger bound there
    would change the reviewed configuration without changing any answer."""
    tokens = DEFAULT_ANSWER_TOKENS if tokens is None else tokens
    if type(tokens) is not int or not MIN_ANSWER_TOKENS <= tokens <= MAX_ANSWER_TOKENS:
        raise ValueError('Generation answer tokens must be an integer from 4096 to 8192')
    if tokens > DEFAULT_ANSWER_TOKENS and model_upstream is not True:
        raise ValueError('--generation-answer-tokens above 4096 requires --model-upstream: the bundled Codex adapter '
                         'does not apply a per-answer token bound, so a larger one would change nothing')
    return tokens


# The bundled Codex adapter's reviewed provider quota (any step budget) and
# the response bound of every model answer.
BUNDLED_MODEL_LIMITS = {'Calls': 16, 'InputBytes': 2097152, 'OutputBytes': 4194304}
MODEL_RESPONSE_LIMIT = 262144


def budget_config(generation_seconds=None, generation_steps=None, model_upstream=False, generation_answer_tokens=None):
    """The budget fields of an execution configuration as the installer
    selects them (desired_values renders them): the profile's maxSteps,
    maxSeconds and maxTokens, and the model section. upstream_budget and
    set_tool_budget add the model upstream's and the tool budget's fields."""
    seconds, steps = generation_budget(generation_seconds, generation_steps, model_upstream)
    tokens = answer_tokens(generation_answer_tokens, model_upstream)
    return {'profile': {'maxSteps': steps, 'maxSeconds': seconds, 'maxTokens': tokens},
            # Steps count tools, several per model turn: the bundled adapter
            # keeps its quota; a model upstream derives its calls from steps.
            'model': {'Limits': dict(BUNDLED_MODEL_LIMITS), 'ResponseLimit': MODEL_RESPONSE_LIMIT}}


def tool_options(calls=None, seconds=None):
    """Validated (calls, seconds) of the generator tool budget, or None when
    --generation-tool-calls is omitted (tools stay off)."""
    if calls is None:
        if seconds is not None:
            raise ValueError('--generation-tool-seconds requires --generation-tool-calls')
        return None
    seconds = DEFAULT_TOOL_SECONDS if seconds is None else seconds
    if type(calls) is not int or not MIN_TOOL_CALLS <= calls <= MAX_TOOL_CALLS:
        raise ValueError('Generation tool calls must be an integer from 1 to 8')
    if type(seconds) is not int or not MIN_TOOL_SECONDS <= seconds <= MAX_TOOL_SECONDS:
        raise ValueError('Generation tool seconds must be an integer from 120 to 900')
    return calls, seconds


def vm_sandbox_runtime(platform, runtime_class):
    """True for OpenShift with a Kata RuntimeClass (kata or kata-*), where
    each build pod runs in its own VM and the generator tool default is
    SANDBOX_TOOL_SECONDS."""
    return (platform == 'openshift' and isinstance(runtime_class, str)
            and (runtime_class == 'kata' or runtime_class.startswith('kata-')))


def sandbox_tool_seconds(profile):
    """The default generator tool window on a VM sandbox: SANDBOX_TOOL_SECONDS,
    lowered to the room the generation budget leaves for one model call
    (tool_room) but never below DEFAULT_TOOL_SECONDS, so a budget without
    room fails the same way as the generic default."""
    window = profile.get('callSeconds', DEFAULT_CALL_SECONDS)
    return max(DEFAULT_TOOL_SECONDS, min(SANDBOX_TOOL_SECONDS, profile['maxSeconds'] - window))


def recorded_tool_seconds(kubectl):
    """The installed generator tool window (profile tools.seconds), or None
    without an installed configuration or tools. A malformed configuration
    returns None here; require_unchanged_tool_budget refuses it."""
    config = installed_execution_config(kubectl)
    try:
        seconds = config['profile']['tools']['seconds']
    except (KeyError, TypeError):
        return None
    return seconds if type(seconds) is int and MIN_TOOL_SECONDS <= seconds <= MAX_TOOL_SECONDS else None


def keep_recorded_tool_seconds(kubectl, values, tools):
    """Reconciliation with the computed VM-sandbox default (#1194): an
    installed tool window is kept, so omitting --generation-tool-seconds never
    changes it; the values are re-rendered with it. Returns the window used:
    the recorded one, or tools' computed default on a first installation."""
    recorded = recorded_tool_seconds(kubectl)
    if recorded is None or recorded == tools[1]:
        return tools[1]
    apply_generation_tools(values, tools[0], recorded)
    return recorded


def manifest_tools(manifest):
    """The offered generator tools a project manifest declares (tekton.tools
    entries on a catalog pipeline the runtime offers, with declared modules
    as targets). Empty when the manifest declares none."""
    tekton = manifest.get('tekton') if isinstance(manifest, dict) else None
    if not isinstance(tekton, dict) or not isinstance(tekton.get('modules'), dict) or not tekton['modules']:
        return []
    tools = tekton.get('tools')
    if not isinstance(tools, list):
        return []
    return [t['name'] for t in tools if isinstance(t, dict) and isinstance(t.get('name'), str)
            and t.get('pipeline') in OFFERED_TOOL_PIPELINES]


def tool_room(profile, seconds):
    """The longest tool call a profile leaves room for: the generator waits for
    a tool inside its own maxSeconds, so the tool window plus one model call
    window must fit. Raises when seconds exceeds it. (The runtime itself only
    requires the tool window within maxSeconds, so an installed profile always
    loads.)"""
    window = profile.get('callSeconds', DEFAULT_CALL_SECONDS)
    room = profile['maxSeconds'] - window
    if seconds > room:
        raise ValueError('A generator tool call of ' + str(seconds) + ' s leaves no room for the model: the tool window plus '
                         'one model call window (' + str(window) + ' s) must fit the generation time budget ('
                         + str(profile['maxSeconds']) + ' s); lower --generation-tool-seconds to ' + str(room)
                         + ' or raise --generation-seconds')
    return room


def tool_room_warning(profile, seconds):
    """Advisory: a tool call also follows the model call that requested it.
    When the tool window plus two model call windows exceed maxSeconds, a tool
    result that arrives late may leave the generator no turn to read it."""
    window = profile.get('callSeconds', DEFAULT_CALL_SECONDS)
    if seconds + 2 * window <= profile['maxSeconds']:
        return None
    return ('A ' + str(seconds) + ' s generator tool call plus two ' + str(window) + ' s model call windows (one to request '
            'the tool, one to read its result) exceeds the ' + str(profile['maxSeconds']) + ' s generation budget: when '
            'the model and the tool both run long, the generator may not get a turn to read a late tool result. A shorter '
            '--generation-tool-seconds or model call window avoids it.')


def apply_generation_tools(values, calls, seconds):
    """Give the generator profile its tool budget and render the execution
    controller's Role in the Tekton CI namespace (candidate.generatorTools).

    Call after apply_model_upstream: the per-call window it selects decides
    whether the budget leaves room (tool_room; tool_room_warning is the
    advisory second window). Steps and model calls need no
    check: each tool call is one SCC step and needs at least one more model
    call, and the most calls allowed (8) stay within half of every reviewed
    step budget (24-32) and call ledger (16, or one call per step)."""
    config = json.loads(values['candidate']['configJSON'])
    set_tool_budget(config['profile'], calls, seconds)
    values['candidate']['configJSON'] = json.dumps(config, sort_keys=True)
    values['candidate']['generatorTools'] = True
    return values


def set_tool_budget(profile, calls, seconds):
    """The profile's tools section, once the budget leaves room (tool_room)."""
    tool_room(profile, seconds)
    profile['tools'] = {'calls': calls, 'seconds': seconds}
    return profile


EXECUTION_CONFIG = 'ai-sdlc-execution'


def installed_execution_config(kubectl):
    """The installed execution configuration document, or None before the first."""
    import install
    result = install.run(kubectl + ['--request-timeout=10s', 'get', 'configmap', EXECUTION_CONFIG,
        '-n', install.NAMESPACE, '--ignore-not-found', '-o', 'json'], capture_output=True, timeout=15)
    return execution_config_document(result.stdout)


def execution_config_document(raw):
    """The execution configuration document of a `kubectl get configmap
    ai-sdlc-execution -o json` output, or None when it is empty (before the
    first candidate configuration)."""
    if not raw.strip():
        return None
    def unique_object(pairs):
        result = dict(pairs)
        if len(result) != len(pairs):
            raise ValueError('Duplicate installed execution configuration field')
        return result
    try:
        if len(raw.encode()) > 1048576:
            raise ValueError()
        installed = json.loads(raw, object_pairs_hook=unique_object)
        config_raw = installed['data']['config.json']
        if not isinstance(config_raw, str) or len(config_raw.encode()) > 262144:
            raise ValueError()
        config = json.loads(config_raw, object_pairs_hook=unique_object)
        if not isinstance(config, dict):
            raise ValueError()
    except (KeyError, TypeError, ValueError):
        raise ValueError('Installed execution configuration is malformed; preserve it for review') from None
    return config


# Go's encoding/json folds these non-ASCII runes onto ASCII letters when it
# matches a field name (U+017F LONG S to "s", U+212A KELVIN SIGN to "k"); no
# other rune folds onto ASCII.
_JSON_FOLD = str.maketrans({'\u017f': 's', '\u212a': 'k'})


def _field(document, name, default):
    """A field matched case-insensitively, as Go's encoding/json matches it;
    more than one spelling, or a non-ASCII spelling that folds to the name, is
    malformed."""
    values = []
    for key, value in document.items():
        folded = key.translate(_JSON_FOLD).lower()
        if folded != name.lower() and key.lower() != name.lower():
            continue
        # The chart and this guard must read exactly the key the runtime
        # decodes; a non-ASCII spelling is refused rather than interpreted.
        if not key.isascii():
            raise ValueError('Installed execution configuration is malformed; preserve it for review')
        values.append(value)
    if len(values) > 1:
        raise ValueError('Installed execution configuration is malformed; preserve it for review')
    return values[0] if values else default


def installed_runtime_class(config):
    """The sandbox RuntimeClass an installed execution configuration records
    (the default when it names none). The runtime matches JSON field names
    case-insensitively; so does this guard."""
    placement = _field(config, 'placement', {})
    installed = _field(placement, 'RuntimeClass', DEFAULT_RUNTIME_CLASS) if isinstance(placement, dict) else None
    if not isinstance(installed, str):
        raise ValueError('Installed execution configuration is malformed; preserve it for review')
    return installed


def require_runtime_class(kubectl, explicit):
    """A reinstall keeps the installed sandbox RuntimeClass unless the operator
    names a class explicitly; omitting --runtime-class never silently switches
    an installation back to ai-sdlc-offline."""
    config = installed_execution_config(kubectl)
    if config is None:
        return
    installed = installed_runtime_class(config)
    if explicit is None and installed != DEFAULT_RUNTIME_CLASS:
        raise ValueError('The installation uses sandbox RuntimeClass ' + validate_runtime_class(installed)
                         + '; pass --runtime-class ' + installed + ' to keep it, or another name to change it explicitly')


# What an installer run never changes in an installed execution
# configuration, in the order require_unchanged_tool_budget checks it: each
# field (name: a profile field, or model.Limits), the installer options that
# select it and the installer's refusal. This table is the one source of
# truth for those refusals. repository rotate (#1689) reads it too: it
# refuses at --plan a variant that drops or changes one of these options,
# and compares the live installation with the variant before phase 3
# re-scopes the credentials. A test derives the refusals from this guard
# and compares them with the table.
InstalledBound = namedtuple('InstalledBound', 'name flags refusal')
INSTALLED_BOUNDS = (
    InstalledBound('maxSteps', ('--generation-steps',),
                   'Installed SCC tool budget differs; repeat the recorded --generation-steps. No runtime transition '
                   'changes a selected budget: changing it requires a reinstallation (the reviewed 16-to-24-step '
                   'transition applies only to its original source)'),
    # The recorded generation time is reselected with the same
    # --generation-seconds; omitting it never resets an installed budget.
    InstalledBound('maxSeconds', ('--generation-seconds',),
                   'Installed generation time budget differs; repeat the recorded --generation-seconds. No runtime '
                   'transition changes it: changing an installed budget requires a reinstallation'),
    # The per-call window exists exactly when a model upstream is installed,
    # so reconciliation can neither switch the model service nor change its
    # window.
    InstalledBound('callSeconds', ('--model-upstream',),
                   'Installed model service differs; use a reviewed runtime transition before reconciliation'),
    # The recorded answer bound is reselected with the same
    # --generation-answer-tokens; omitting it never resets an installed bound.
    InstalledBound('maxTokens', ('--generation-answer-tokens',),
                   'Installed generation answer-token bound differs; repeat the recorded --generation-answer-tokens. '
                   'No runtime transition changes it: changing an installed bound requires a reinstallation'),
    # The recorded generator tool budget is reselected with the same
    # --generation-tool-calls and --generation-tool-seconds; omitting them
    # never turns installed tools off, and adding them never turns tools on
    # in an existing installation, like every other budget field. Whether the
    # project manifest offers tools does not change it either.
    InstalledBound('tools', ('--generation-tool-calls', '--generation-tool-seconds'),
                   'Installed generator tool budget differs; repeat the recorded --generation-tool-calls and '
                   '--generation-tool-seconds (none when tools are off). No runtime transition changes it: '
                   'changing an installed budget requires a reinstallation'),
    InstalledBound('model.Limits', ('--model-upstream', '--generation-steps'),
                   'Installed model budget differs; use a reviewed runtime transition before reconciliation'),
)
# require_runtime_class: omitting --runtime-class never switches an installed
# sandbox class back to the default.
RUNTIME_CLASS_BOUND = InstalledBound('RuntimeClass', ('--runtime-class',),
                                     'The installation uses another sandbox RuntimeClass; pass --runtime-class with '
                                     'the installed class to keep it')


def immutable_flags():
    """Every installer option an installer run must repeat as installed
    (INSTALLED_BOUNDS and RUNTIME_CLASS_BOUND), sorted."""
    return tuple(sorted({flag for bound in INSTALLED_BOUNDS + (RUNTIME_CLASS_BOUND,) for flag in bound.flags}))


def bound_value(config, name):
    """The value of an INSTALLED_BOUNDS field in an execution configuration."""
    if name == 'model.Limits':
        model = config.get('model', {})
        if not isinstance(model, dict):
            raise ValueError('Installed execution configuration is malformed; preserve it for review')
        return model.get('Limits')
    return config['profile'].get(name)


def installed_profile(config):
    """The installed executor profile, validated as the installer reads it."""
    try:
        profile = config['profile']
        steps, seconds, tokens = profile['maxSteps'], profile['maxSeconds'], profile['maxTokens']
        if (config['version'] != 'ai-sdlc.candidate-runtime/v1'
                or profile['version'] != 'ai-sdlc.executor-profile/v1'
                or type(steps) is not int or not 1 <= steps <= MAX_GENERATION_STEPS
                or type(seconds) is not int or not 1 <= seconds <= MAX_GENERATION_SECONDS
                or type(tokens) is not int or not 1 <= tokens <= MAX_ANSWER_TOKENS):
            raise ValueError()
        tools = profile.get('tools')
        if tools is not None and (not isinstance(tools, dict) or set(tools) != {'calls', 'seconds'}
                                  or type(tools['calls']) is not int or not MIN_TOOL_CALLS <= tools['calls'] <= MAX_TOOL_CALLS
                                  or type(tools['seconds']) is not int
                                  or not MIN_TOOL_SECONDS <= tools['seconds'] <= min(MAX_TOOL_SECONDS, seconds)):
            raise ValueError()
    except (KeyError, TypeError, ValueError):
        raise ValueError('Installed execution configuration is malformed; preserve it for review') from None
    return profile


def require_unchanged_tool_budget(kubectl, desired):
    """Ordinary reconciliation cannot silently change an installed SCC budget
    (INSTALLED_BOUNDS, checked in order)."""
    config = installed_execution_config(kubectl)
    if config is None:
        return  # First candidate configuration, including maintenance promotion.
    installed_profile(config)
    expected = json.loads(desired['candidate']['configJSON'])
    for bound in INSTALLED_BOUNDS:
        if bound_value(config, bound.name) != bound_value(expected, bound.name):
            raise ValueError(bound.refusal)


def installed_bound_differences(config, options, platform):
    """The bounds (INSTALLED_BOUNDS, then RUNTIME_CLASS_BOUND) whose installed
    value differs from what the installer options ({flag: value}, the
    effective arguments of the installer run) select on the platform: what
    require_unchanged_tool_budget and require_runtime_class would refuse in
    that run (#1689).

    The selected values are rendered by the installer's own functions, in
    its order: budget_config (desired_values' budget), upstream_budget over
    the model upstream document the options name (read_model_upstream),
    then the tool budget (set_tool_budget). An omitted
    --generation-tool-seconds on a VM sandbox keeps the recorded window
    (keep_recorded_tool_seconds). Both sides are compared with bound_value,
    as the installer guard compares them. Empty before the first candidate
    configuration (config None); raises ValueError for a malformed one, an
    unreadable model upstream document or options the installer would
    refuse."""
    if config is None:
        return []
    installed = installed_profile(config)
    upstream = options.get('--model-upstream')
    expected = budget_config(options.get('--generation-seconds'), options.get('--generation-steps'), upstream is not None,
                             options.get('--generation-answer-tokens'))
    if upstream is not None:
        upstream_budget(expected, read_model_upstream(upstream))
    tools = tool_options(options.get('--generation-tool-calls'), options.get('--generation-tool-seconds'))
    explicit_class = options.get('--runtime-class')
    if tools is not None:
        seconds = tools[1]
        if options.get('--generation-tool-seconds') is None and vm_sandbox_runtime(
                platform, explicit_class or DEFAULT_RUNTIME_CLASS):
            # The installer's order: it first renders, and checks the room of,
            # the computed Kata default, and only then keeps the recorded
            # window (keep_recorded_tool_seconds). A default without room is
            # refused there even when the recorded window fits, so here too.
            seconds = sandbox_tool_seconds(expected['profile'])
            set_tool_budget(expected['profile'], tools[0], seconds)
            recorded = (installed.get('tools') or {}).get('seconds')
            seconds = recorded if recorded is not None else seconds
        set_tool_budget(expected['profile'], tools[0], seconds)
    found = [bound for bound in INSTALLED_BOUNDS if bound_value(config, bound.name) != bound_value(expected, bound.name)]
    if explicit_class is None and installed_runtime_class(config) != DEFAULT_RUNTIME_CLASS:
        found.append(RUNTIME_CLASS_BOUND)
    return found


DEFAULT_RUNTIME_CLASS = 'ai-sdlc-offline'
_RUNTIME_CLASS = re.compile(r'[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*')


def validate_runtime_class(name):
    """A Kubernetes RuntimeClass name (DNS-1123 subdomain); never empty."""
    if not isinstance(name, str) or len(name) > 253 or not _RUNTIME_CLASS.fullmatch(name):
        raise ValueError('Invalid sandbox RuntimeClass name; use a DNS-1123 subdomain such as gvisor or kata')
    return name


# Readiness probe timeout set on new installations (chart value probes.readinessTimeoutSeconds).
READINESS_TIMEOUT_SECONDS = 5


# Repair budgets (issue #1876, docs/operations/verification-repair.md):
# --repair-budget's values and the generation profile's maxRepairs each
# selects. "shared" is today's one repair of either kind; "per-kind" is one
# verification repair and one review repair.
REPAIR_BUDGETS = {'shared': 1, 'per-kind': 2}
DEFAULT_REPAIR_BUDGET = 'per-kind'


def repair_budget_repairs(name):
    """The generation profile's maxRepairs for a repair budget name."""
    return REPAIR_BUDGETS[name]


def recorded_repair_budget(kubectl):
    """The installed generation profile's repair budget ('shared' or
    'per-kind'), or None when none is recorded: no installed configuration,
    or an installed profile without verification repair (the budget exists
    only with it, so turning verification repair on takes the default). A
    verification repair profile with a maxRepairs other than 2 reads as
    'shared': only an installed per-kind budget is kept as such."""
    config = installed_execution_config(kubectl)
    if config is None:
        return None
    try:
        profile = config['profile']
        if not profile.get('verificationRepair'):
            return None
        repairs = profile.get('maxRepairs')
    except (AttributeError, KeyError, TypeError):
        raise ValueError('Installed execution configuration is malformed; preserve it for review')
    return 'per-kind' if repairs == 2 else 'shared'


def keep_recorded_repair_budget(kubectl, values):
    """Reconciliation without --repair-budget (issue #1876): an existing
    installation keeps its recorded repair budget, so re-running the
    installer (or openshift up) with an unchanged configuration renders the
    same generation profile and digest; a first installation keeps the
    per-kind default. Applies only when values enable verification repair.
    Returns the budget used, or None without verification repair."""
    config = json.loads(values['candidate']['configJSON'])
    if not config['profile'].get('verificationRepair'):
        return None
    recorded = recorded_repair_budget(kubectl)
    budget = recorded or DEFAULT_REPAIR_BUDGET
    if config['profile'].get('maxRepairs') != repair_budget_repairs(budget):
        config['profile']['maxRepairs'] = repair_budget_repairs(budget)
        values['candidate']['configJSON'] = json.dumps(config, sort_keys=True)
    return budget


def desired_values(root, image_lock_path, lock, verification=False, review=False, publication=False, merge=False, repair=False,
                   generation_seconds=None, generation_steps=None, model_upstream=False, runtime_class=DEFAULT_RUNTIME_CLASS,
                   generation_answer_tokens=None, verdict_reask=False, verification_repair=False, repair_budget=None):
    budget = budget_config(generation_seconds, generation_steps, model_upstream, generation_answer_tokens)
    if repair_budget is not None and (repair_budget not in REPAIR_BUDGETS or not verification_repair):
        raise ValueError('A repair budget (shared or per-kind) requires verification repair')
    if type(repair) is not bool or (repair and not review):
        raise ValueError("Review repair requires explicit independent review")
    if type(verdict_reask) is not bool or (verdict_reask and not review):
        raise ValueError("A review verdict re-ask requires explicit independent review")
    if type(verification_repair) is not bool or (verification_repair and not (repair and verification)):
        raise ValueError("Verification repair requires review repair and verification")
    if merge and not publication:
        raise ValueError('Merge requires verified publication')
    if publication and (not review or not verification):
        raise ValueError('Publication requires verification and independent review')
    if review and not verification:
        raise ValueError('Independent review requires verification')
    evidence_path = Path(image_lock_path).with_name('images.evidence.json')
    with evidence_path.open('rb') as stream:
        raw = stream.read(65537)
    if len(raw) > 65536:
        raise ValueError('Execution image evidence exceeds bound')
    evidence = json.loads(raw)
    if evidence.get('revision') != lock['image']['tag'] or evidence.get('repository') != 'os-santiago/ai-sdlc':
        raise ValueError('Execution images require matching reviewed publication evidence')
    images = evidence.get('images', {})
    for name, digest in [('worker', lock['components']['worker']['digest']),
                         ('model-mailbox', images.get('model-mailbox', {}).get('digest'))]:
        item = images.get(name, {})
        if (item.get('revision') != lock['image']['tag'] or item.get('repository') != lock['image']['repository']
                or item.get('platform') != 'linux/amd64' or item.get('digest') != digest
                or not isinstance(digest, str) or not re.fullmatch(r'sha256:[a-f0-9]{64}', digest)):
            raise ValueError('Invalid execution image publication identity')
    adev = (root / 'runtime/k8s/deploy/helm/ai-sdlc-k8s-runtime/files/adev-profile.yaml').read_text()
    profile = {'version': 'ai-sdlc.executor-profile/v1', 'model': 'codex-cli',
               # SCC counts tools, including parallel calls, not model turns.
               **budget['profile'],
               'aDevSHA256': hashlib.sha256(adev.encode()).hexdigest()}
    config = {'version': 'ai-sdlc.candidate-runtime/v1', 'profile': profile, 'aDev': adev,
              'placement': {'Namespace': 'ai-sdlc-executors',
                            'WorkerImage': lock['image']['repository'] + '@' + images['worker']['digest'],
                            'MailboxImage': lock['image']['repository'] + '@' + images['model-mailbox']['digest']},
              # The bundled Codex adapter keeps its reviewed provider quota at
              # any step budget: steps count tools, several per model turn.
              # A model upstream derives its calls from steps instead.
              'model': budget['model']}
    # The sandbox RuntimeClass is written only when it differs from the default,
    # so default installations keep byte-identical configuration documents.
    custom_runtime_class = validate_runtime_class(runtime_class) != DEFAULT_RUNTIME_CLASS
    if custom_runtime_class:
        config['placement']['RuntimeClass'] = runtime_class
    # Readiness probes wait 5 s, longer than /readyz bounds its own checks
    # (3 s). Installations recorded before this setting omit it and keep
    # rendering exactly as installed; upgrades carry the recorded value.
    result = {'candidate': {'configJSON': json.dumps(config, sort_keys=True), 'apiServerCIDRs': []},
              'probes': {'readinessTimeoutSeconds': READINESS_TIMEOUT_SECONDS}}
    if custom_runtime_class:
        result['sandbox'] = {'runtimeClassName': runtime_class}
    if verification:
        item = images.get('verifier', {})
        value = item.get('digest')
        if (item.get('component') != 'verifier' or item.get('revision') != lock['image']['tag'] or item.get('repository') != lock['image']['repository']
                or item.get('platform') != 'linux/amd64' or not isinstance(value, str)
                or not re.fullmatch(r'sha256:[a-f0-9]{64}', value)):
            raise ValueError('Verification requires matching reviewed verifier image publication')
        result['verifier'] = {'digest': value}
    if review:
        # Reviewers answer with a short verdict: their answer bound stays the default.
        review_profile = dict(profile, version='ai-sdlc.reviewer-profile/v1', maxSteps=8, maxSeconds=180,
                              maxTokens=DEFAULT_ANSWER_TOKENS)
        # One bounded re-ask of a turn whose answer broke only the verdict
        # format (docs/operations/review-model-guard.md). Written only when
        # selected, so other installations keep byte-identical profiles.
        if verdict_reask:
            review_profile['verdictReask'] = True
        review_config = {'version': 'ai-sdlc.independent-review-runtime/v1', 'profile': review_profile,
                         'aDev': adev, 'workerImage': config['placement']['WorkerImage'],
                         'mailboxImage': config['placement']['MailboxImage']}
        if custom_runtime_class:
            review_config['runtimeClass'] = runtime_class
        # The review gateway offers the reviewer model only the read-only tools
        # the review response policy accepts. Installations recorded before
        # this setting omit it and keep rendering exactly as installed.
        result['review'] = {'enabled': True, 'configJSON': json.dumps(review_config, sort_keys=True),
                            'narrowModelTools': True}
    if repair:
        config['profile']['maxRepairs'] = 1
        # Verification repair (docs/operations/verification-repair.md) is a
        # generation-profile opt-in bound into each original signed
        # generation, so it is never retroactive. It reads the failure
        # summary, so that recording is enabled with it. Written only when
        # selected: other installations keep byte-identical profiles.
        if verification_repair:
            config['profile']['verificationRepair'] = True
            result['verificationFailureSummary'] = {'enabled': True}
            result['verificationRepair'] = {'enabled': True}
            # The per-kind repair budget (issue #1876): one verification
            # repair and one review repair per issue. It is the default of a
            # first installation with verification repair; reconciling an
            # existing installation without --repair-budget keeps the
            # recorded budget (keep_recorded_repair_budget), so its profile
            # and digest never change silently.
            config['profile']['maxRepairs'] = repair_budget_repairs(repair_budget or DEFAULT_REPAIR_BUDGET)
        result['candidate']['configJSON'] = json.dumps(config, sort_keys=True)
    if publication:
        result['publication'] = {'enabled': True}
    if merge:
        result['merge'] = {'enabled': True}
    return result


# The installer-owned Secret holding an OpenAI-compatible model service's
# bearer credential (--model-credential-file, #918). The gateway reads the
# same bounds (runtime/k8s/tools/model_adapters.py read_credential).
UPSTREAM_CREDENTIAL_SECRET = 'ai-sdlc-model-upstream-credential'
MAX_UPSTREAM_CREDENTIAL_BYTES = 4096
RERUN_WITHOUT_TOKEN_NOTICE = ('Warning: the model upstream names no credential, so the gateways stop using the '
                              'installed ai-sdlc-model-upstream-credential Secret; pass --model-credential-file '
                              'or name it in the document to keep it')


def read_upstream_credential(path):
    """One printable ASCII token without whitespace, at most 4 KiB (one
    trailing line break is tolerated). Errors never contain the value."""
    invalid = ValueError('Invalid model service credential file: one printable ASCII token of at most 4096 bytes required')
    try:
        with Path(path).open('rb') as stream:
            raw = stream.read(MAX_UPSTREAM_CREDENTIAL_BYTES + 3)
    except OSError:
        raise ValueError('Model service credential file is not readable') from None
    if raw.endswith(b'\r\n'):
        raw = raw[:-2]
    elif raw.endswith(b'\n'):
        raw = raw[:-1]
    if not 0 < len(raw) <= MAX_UPSTREAM_CREDENTIAL_BYTES or any(not 0x21 <= byte <= 0x7e for byte in raw):
        raise invalid
    return raw.decode('ascii')


def upstream_credential(kubectl, cluster_uid, path, refresh, owned_secret, create_owned_secret, run):
    """Create (or, on explicit refresh, replace) the owned model service
    credential Secret and return its public resource version. Without a file
    the Secret must already exist. The value is never printed or logged."""
    import hmac
    import subprocess
    current = owned_secret(kubectl, UPSTREAM_CREDENTIAL_SECRET, cluster_uid)
    if current is not None and set(current) != {'credential'}:
        raise ValueError('Unexpected model service credential Secret shape')
    if path is not None:
        value = read_upstream_credential(path)
        if current is None:
            create_owned_secret(kubectl, UPSTREAM_CREDENTIAL_SECRET, {'credential': value}, cluster_uid)
        elif not hmac.compare_digest(current['credential'].encode(), value.encode()):
            if not refresh:
                raise ValueError('The model service credential differs from the installed one; '
                                 'add --refresh-model-credential to replace it')
            run(kubectl + ['patch', 'secret', UPSTREAM_CREDENTIAL_SECRET, '-n', 'ai-sdlc-runtime', '--type=merge',
                           '--patch-file=/dev/stdin'],
                input=json.dumps({'stringData': {'credential': value}}), stdout=subprocess.DEVNULL)
    elif current is None:
        raise ValueError('The model upstream names ' + UPSTREAM_CREDENTIAL_SECRET
                         + ': add --model-credential-file or create it with a previous installation')
    return resource_version(kubectl, UPSTREAM_CREDENTIAL_SECRET, run)


def resource_version(kubectl, name, run):
    resource = json.loads(run(kubectl + ['get', 'secret', name, '-n', 'ai-sdlc-runtime', '-o', 'json'],
                              capture_output=True).stdout)
    revision = resource.get('metadata', {}).get('resourceVersion', '')
    if not re.fullmatch(r'[0-9]{1,64}', revision):
        raise ValueError('Invalid model credential resource version')
    return revision


def model_credentials(kubectl, cluster_uid, auth_file, refresh=False, installer=None, model_upstream=None,
                      upstream_credential_file=None):
    """The model credentials of a candidate installation; returns the public
    revision that restarts the gateways on an explicit refresh.

    model_upstream is the selected modelGateway values (None for the bundled
    Codex CLI). With it the Codex authentication document is optional: it is
    imported only when given, or kept when an earlier installation created
    it. A credentialSecret is the installer-owned bearer Secret
    (upstream_credential); its revision then selects the rollout."""
    # Imported here so the pure desired-state function has no installer effects.
    from install import owned_secret, create_owned_secret, run
    if installer is not None:
        owned_secret, create_owned_secret, run = installer.owned_secret, installer.create_owned_secret, installer.run
    upstream_secret = (model_upstream or {}).get('upstream', {}).get('credentialSecret', '')
    if upstream_credential_file is not None and upstream_secret != UPSTREAM_CREDENTIAL_SECRET:
        raise ValueError('--model-credential-file requires --model-upstream')
    current = owned_secret(kubectl, 'ai-sdlc-codex-auth', cluster_uid)
    codex = model_upstream is None or auth_file is not None or current is not None
    if codex and (current is None or refresh and (auth_file is not None or model_upstream is None)):
        if auth_file is None:
            raise ValueError('Candidate installation needs --codex-auth-file or an existing owned model Secret')
        with Path(auth_file).open('rb') as stream:
            raw = stream.read(16385)
        if not 0 < len(raw) <= 16384 or not isinstance(json.loads(raw), dict):
            raise ValueError('Invalid model authentication document')
        if current is None:
            create_owned_secret(kubectl, 'ai-sdlc-codex-auth', {'auth.json': raw.decode()}, cluster_uid)
        else:
            # Explicit refresh affects credentials only, not workflow state.
            import subprocess
            run(kubectl + ['patch', 'secret', 'ai-sdlc-codex-auth', '-n', 'ai-sdlc-runtime', '--type=merge', '--patch-file=/dev/stdin'],
                input=json.dumps({'stringData': {'auth.json': raw.decode()}}), stdout=subprocess.DEVNULL)
    elif codex and set(current) != {'auth.json'}:
        raise ValueError('Unexpected model authentication Secret shape')
    client = owned_secret(kubectl, 'ai-sdlc-model-client', cluster_uid)
    if client is None:
        create_owned_secret(kubectl, 'ai-sdlc-model-client', {'token': secrets.token_urlsafe(48)}, cluster_uid)
    elif set(client) != {'token'} or not re.fullmatch(r'[A-Za-z0-9_-]{32,128}', client['token']):
        raise ValueError('Invalid model client identity')

    # The public resource version changes the Pod template on explicit refresh.
    # A new Pod gets a new emptyDir, while CLI refreshes survive container restarts.
    if upstream_secret:
        if upstream_secret != UPSTREAM_CREDENTIAL_SECRET:
            raise ValueError('An installation-time model service credential must be ' + UPSTREAM_CREDENTIAL_SECRET)
        return upstream_credential(kubectl, cluster_uid, upstream_credential_file, refresh, owned_secret,
                                   create_owned_secret, run)
    if model_upstream is not None and owned_secret(kubectl, UPSTREAM_CREDENTIAL_SECRET, cluster_uid) is not None:
        # A re-run whose document clears credentialSecret and gives no file
        # stops sending the installed token; the Secret itself is kept.
        import sys
        # A fixed message: no Secret-derived value is formatted into it.
        print(RERUN_WITHOUT_TOKEN_NOTICE, file=sys.stderr)
    if not codex:
        return ''
    return resource_version(kubectl, 'ai-sdlc-codex-auth', run)


def api_cidrs(kubectl):
    from install import run
    service = json.loads(run(kubectl + ['get', 'service', 'kubernetes', '-n', 'default', '-o', 'json'], capture_output=True).stdout)
    endpoints = json.loads(run(kubectl + ['get', 'endpoints', 'kubernetes', '-n', 'default', '-o', 'json'], capture_output=True).stdout)
    addresses = [service['spec']['clusterIP']] + [a['ip'] for s in endpoints.get('subsets', []) for a in s.get('addresses', [])]
    if not 2 <= len(addresses) <= 8:
        raise ValueError('Unsupported Kubernetes API endpoint inventory')
    return sorted({str(ipaddress.IPv4Address(value)) + '/32' for value in addresses})


def review_credentials(kubectl, cluster_uid, installer=None):
    from install import owned_secret, create_owned_secret
    if installer is not None:
        owned_secret, create_owned_secret = installer.owned_secret, installer.create_owned_secret
    current = owned_secret(kubectl, 'ai-sdlc-review-model-client', cluster_uid)
    if current is None:
        create_owned_secret(kubectl, 'ai-sdlc-review-model-client', {'token': secrets.token_urlsafe(48)}, cluster_uid)
    elif set(current) != {'token'} or not re.fullmatch(r'[A-Za-z0-9_-]{32,128}', current['token']):
        raise ValueError('Invalid independent review model client identity')


# The optional repository-scoped source read credential (#741). Supplied by
# the administrator; the installer never creates, imports or prints it.
SOURCE_CREDENTIAL_SECRET = 'ai-sdlc-source-reader'
_SOURCE_TOKEN = re.compile(r'[A-Za-z0-9_.-]{20,4096}')


def source_credential(kubectl, cluster_uid, repository, installer=None):
    """Return True when the installation already holds a valid source read
    credential for repository, so the verifier may mount it.

    Only a Secret owned by this installation (the cluster-UID annotation) with
    exactly the documented credential.json is referenced. Its token is checked
    for shape only and never leaves this function: errors name the Secret,
    never its content. Its real scope is the forge's to enforce; the document
    must declare read access to exactly the configured repository."""
    from install import owned_secret
    if installer is not None:
        owned_secret = installer.owned_secret
    current = owned_secret(kubectl, SOURCE_CREDENTIAL_SECRET, cluster_uid)
    if current is None:
        return False
    invalid = ValueError('Invalid source read credential Secret ' + SOURCE_CREDENTIAL_SECRET
                         + '; see docs/operations/helm-chart-secret-contract.md')
    if set(current) != {'credential.json'} or len(current['credential.json']) > 8192:
        raise invalid
    def unique(pairs):
        result = {}
        for key, value in pairs:
            if key in result:
                raise invalid
            result[key] = value
        return result
    try:
        document = json.loads(current['credential.json'], object_pairs_hook=unique)
    except ValueError:
        raise invalid from None
    if (not isinstance(document, dict)
            or set(document) != {'version', 'host', 'repository', 'access', 'token'}
            or document['version'] != 1 or type(document['version']) is not int
            or document['host'] != 'github.com' or document['access'] != 'read'
            or document['repository'] != repository
            or not isinstance(document['token'], str) or not _SOURCE_TOKEN.fullmatch(document['token'])):
        raise invalid
    return True


def apply_source_credential(values, kubectl, cluster_uid, repository, installer=None):
    """Reference an existing source read credential in verification values.
    Without one the values, and so the rendered chart, stay unchanged."""
    if source_credential(kubectl, cluster_uid, repository, installer):
        values['verifier']['sourceCredential'] = True
    return values


def read_model_upstream(path):
    """The validated model upstream document at path (validate_upstream),
    with an installation-time credential only the installer-owned Secret."""
    import model_upstream_runtime_upgrade as upstreams
    with Path(path).open('rb') as source:
        raw = source.read(4097)
    if len(raw) > 4096:
        raise ValueError('Model upstream document exceeds 4 KiB')
    def unique(pairs):
        result = {}
        for key, value in pairs:
            if key in result:
                raise ValueError('Duplicate model upstream field')
            result[key] = value
        return result
    try:
        document = json.loads(raw, object_pairs_hook=unique)
    except (UnicodeError, json.JSONDecodeError) as exc:
        raise ValueError('Invalid model upstream JSON') from exc
    upstream = upstreams.validate_upstream(document)
    if upstream['credentialSecret'] not in ('', UPSTREAM_CREDENTIAL_SECRET):
        raise ValueError('An installation-time model service credential is the installer-owned '
                         + UPSTREAM_CREDENTIAL_SECRET + ' Secret: use --model-credential-file')
    return upstream


def upstream_budget(config, upstream):
    """The executor profile's call window and the model budget a model
    upstream selects, set in an execution configuration (budget_config's
    shape or the full one)."""
    if upstream['callSeconds'] > config['profile']['maxSeconds']:
        raise ValueError('Model call window exceeds the executor profile')
    config['profile']['callSeconds'] = upstream['callSeconds']
    # One model call per SCC step: the call budget matches the step budget
    # (each call reserves the response limit of output, and its request is
    # bounded by MAX_REQUEST_BYTES). The bundled Codex installations keep
    # their reviewed 16-call budget and transitions.
    steps = config['profile']['maxSteps']
    config['model']['Limits'] = {'Calls': steps, 'InputBytes': upstream_input_bytes(steps),
                                 'OutputBytes': steps * config['model']['ResponseLimit']}
    return config


def apply_model_upstream(values, path, credential=False, ca_bundle=None):
    """Select a reviewed OpenAI-compatible model service at installation: the
    gateways use the openai adapter against one endpoint (plain HTTP to a
    private address, or HTTPS to a DNS name), and the executor and reviewer
    profiles take its per-call windows. The document is validated exactly
    like the model-upstream runtime upgrade's. credential (an explicit
    --model-credential-file) wires the installer-owned bearer Secret; a
    document may also name that Secret to keep the one an earlier
    installation created. Any other Secret name is refused. ca_bundle (an
    explicit --model-upstream-ca-file, install_model_upstream_ca.read_bundle)
    becomes the gateways' only trust pool for an https:// upstream (#1594);
    with plain HTTP it is refused."""
    import model_upstream_runtime_upgrade as upstreams
    upstream = read_model_upstream(path)
    if credential:
        upstream['credentialSecret'] = UPSTREAM_CREDENTIAL_SECRET
    config = json.loads(values['candidate']['configJSON'])
    upstream_budget(config, upstream)
    values['candidate']['configJSON'] = json.dumps(config, sort_keys=True)
    if 'review' in values:
        review = json.loads(values['review']['configJSON'])
        if upstream['reviewCallSeconds'] > review['profile']['maxSeconds']:
            raise ValueError('Model call window exceeds the reviewer profile')
        review['profile']['callSeconds'] = upstream['reviewCallSeconds']
        values['review']['configJSON'] = json.dumps(review, sort_keys=True)
    # The benchmark's answer envelope follows the answer bound, so the derived
    # per-call timeout covers the longest answer the profile admits.
    values['modelGateway'] = upstreams.gateway_values(upstream, config['profile']['maxTokens'])
    if ca_bundle is not None:
        if not upstream['url'].startswith('https://'):
            raise ValueError('--model-upstream-ca-file requires an https:// model upstream: a CA bundle only narrows '
                             'HTTPS trust (see docs/operations/bring-your-own-model.md#private-ca-internal-endpoints)')
        values['modelGateway']['upstream']['caBundle'] = ca_bundle['pem']
    return values
