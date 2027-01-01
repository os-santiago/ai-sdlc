"""One stub for the evaluation tools corpus.yml, cluster.yml, run.yml and
report.yml call (tools/evaluation/eval_repos.py, seed.py, run_battery.py,
eval_report.py), selected by its file name.

The test copies this file into a fake checkout under each tool's name. Every
call is appended to STUB_EVAL_LOG as one JSON line ({"tool", "argv"}); the
fake host (STUB_SCENARIO) records the repositories the stub creates, so gh
repo view sees them. No call reaches GitHub or a cluster.
"""
import json
import os
from pathlib import Path
import sys

TOOL = Path(sys.argv[0]).stem
ARGS = sys.argv[1:]


def option(name, default=None):
    return ARGS[ARGS.index(name) + 1] if name in ARGS else default


def options(name):
    return [ARGS[i + 1] for i, arg in enumerate(ARGS) if arg == name]


def scenario():
    return json.loads(Path(os.environ['STUB_SCENARIO']).read_text())


def eval_repos():
    if ARGS[0] == 'create':
        role, run_id, work = option('--role'), option('--run-id'), Path(option('--work-dir'))
        repository = '%s/ai-sdlc-eval-%s-%s' % (option('--owner', 'os-santiago'), role, run_id)
        name = repository.split('/', 1)[1]
        manifest = work / (name + '.project.json')
        manifest.write_text(json.dumps({'repository': repository, 'merge': {'rulesetID': 1}}))
        s = scenario()
        s.setdefault('repos', []).append(repository)
        Path(os.environ['STUB_SCENARIO']).write_text(json.dumps(s))
        print(json.dumps({'repository': repository, 'role': role, 'manifest': str(manifest)}, indent=2))
    elif ARGS[0] == 'install':
        # The installer's own log, as the fake install.sh writes it.
        with open(os.environ['STUB_INSTALL_LOG'], 'a') as log:
            log.write(' '.join(['eval_repos.py'] + ARGS) + '\n')
    else:
        sys.exit(2)


def seed():
    role, repository = option('--repository').split('=', 1)
    numbers = scenario().get('seedNumbers', {})
    for index, issue_id in enumerate(option('--only').split(',')):
        print(json.dumps({'id': issue_id, 'repository': repository, 'action': 'exists',
                          'number': numbers.get(issue_id, 100 + index)}, sort_keys=True))
    print(json.dumps({'summary': {}, 'changes': 0, 'conflicts': 0}))


def run_battery():
    Path(option('--output')).write_text(json.dumps({'schemaVersion': 3, 'issues': [], 'summary': {'issues': 0}}))
    print(json.dumps({'issues': 0}))


def eval_report():
    output = Path(option('--output'))
    output.mkdir(parents=True, exist_ok=True)
    if '--fetch-console' in ARGS:
        for name in ('factory', 'work'):
            # As eval_report.py does: never fetch over a saved document.
            if (output / (name + '.json')).exists():
                sys.exit('%s.json exists; fetch into a new --output directory' % name)
            (output / (name + '.json')).write_text('{}')
    (output / 'eval-report.json').write_text(json.dumps({'denominator': {'seeded': len(options('--seeded'))}}))
    (output / 'eval-report.md').write_text('# report\n')
    print('seeded %d' % len(options('--seeded')))


def main():
    # The playbooks ask run_battery.py and eval_report.py for --context
    # (common/tasks/tool-context.yml); the scenario's oldEvalTools answers
    # as a revision before it. Not logged: it is not a run.
    if ARGS == ['--help']:
        old = TOOL in scenario().get('oldEvalTools', [])
        print('usage: %s.py [-h] --kubeconfig KUBECONFIG%s' % (TOOL, '' if old else ' [--context CONTEXT]'))
        print('  --kubeconfig KUBECONFIG' + ('' if old else '\n  --context CONTEXT     kubeconfig context'))
        return
    with open(os.environ['STUB_EVAL_LOG'], 'a') as log:
        log.write(json.dumps({'tool': TOOL, 'argv': ARGS}) + '\n')
    {'eval_repos': eval_repos, 'seed': seed, 'run_battery': run_battery, 'eval_report': eval_report}[TOOL]()


if __name__ == '__main__':
    main()
