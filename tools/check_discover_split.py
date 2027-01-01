#!/usr/bin/env python3
"""Fail when a split test suite loses or repeats a file (issue #1708).

The installer unit tests (every ``tools/test_*install*.py``) took most of the
installer workflow's single job, which then ran into its 25 minute limit. They
now run in several jobs, each discovering one part with its own pattern. This
guard keeps the split exact: every file of the whole suite runs exactly once
in the workflow, and only in a step and job without an ``if:`` condition.

* A file that no part discovers (a pattern edited or dropped, a new file that
  matches none of them) is a finding: its tests would no longer run.
* A file that two parts discover is a finding: it would run twice. The
  files in REPEATS, cheap ones that a narrower pattern of their own topic also
  runs, are the exception and run exactly twice; an entry that runs once or
  three times is a finding, so the list cannot rot.
* A part under an ``if:`` condition is a finding: a matrix value or an event
  could skip it silently.

A suite in SHARDED (issue #1783) runs in shard jobs. Every file of it runs
in exactly one shard job (not in another job, not in two shards), every
shard job runs at least one, and the aggregate job that keeps the check's
name needs exactly the shard jobs, runs ``if: always()`` (a failed shard
would otherwise skip it, and a skipped job is not a failure) and runs the
pinned script that requires ``success`` from every shard.

Nothing may change how those commands run (#1785 audit F1): the workflow,
the shard jobs, the aggregate and their steps may use only the keys in the
allowlists below (no ``shell``, ``defaults``, job or workflow ``env``,
``strategy``, ``container``), a shard test step only the env names in
SHARD_TEST_ENV, and none of the shell or Python start-up variables in
EXECUTION_ENV (``BASH_ENV``, ``ENV``, ``SHELLOPTS``, ``PYTHONPATH``...) may
appear in those jobs or in the workflow outside its jobs, so a setup step
cannot export one through ``$GITHUB_ENV`` either. A test step passes no
option but a final ``-v`` (a ``-k`` filter is named). Every sharded module
must define a ``test*`` method in a class (F2: in a shard of several
modules, one that loads no test would pass silently). Limits: a setup step
is a reviewed script, so it could still change the shards' tools through
indirect writes (``$GITHUB_PATH``, an obfuscated variable name), and a test
method that is skipped at run time still counts.

Invocations are read with tools/check_orphaned_tests.py, so the same forms
count (``unittest discover``, ``unittest MODULE``, ``python3 test_x.py``) and
a command it cannot read with certainty is a finding here too.

Standard library only; no network access. Exit status 1 lists every finding.
"""
import argparse
import ast
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import ci_text  # noqa: E402
import check_orphaned_tests as orphaned  # noqa: E402
from check_docker_hub_refs import jobs, steps  # noqa: E402

ROOT = Path(__file__).resolve().parents[1]
# workflow -> (start directory, pattern) of the whole suite it splits.
SPLITS = {
    '.github/workflows/installer.yml': ('tools', 'test_*install*.py'),
}
# workflow -> {file: reason} of the files the workflow intentionally runs twice.
REPEATS = {
    '.github/workflows/installer.yml': {
        'tools/test_konflux_runtime_install.py': 'also run with the other Konflux tests by test_konflux*.py '
                                                 '(about 0.1 s)',
        'tools/test_release_target_install.py': 'also run with the other release-target tests by '
                                                'test_release_target*.py (about 0.1 s)',
    },
}


# workflow -> sharded suite: its start directory and pattern, the shard jobs and the aggregate job.
SHARDED = {
    '.github/workflows/installer.yml': {
        'suite': ('tools', 'test_install_*.py'),
        'shards': ('installer-unit-1', 'installer-unit-2', 'installer-unit-3', 'installer-unit-4',
                   'installer-unit-5', 'installer-unit-6'),
        'aggregate': 'installer-unit',
    },
}
AGGREGATE_RESULTS = "${{ join(needs.*.result, ' ') }}"
AGGREGATE_SCRIPT = (
    'set -eu\n'
    'count=0\n'
    'for result in $RESULTS; do\n'
    '  test "$result" = success\n'
    '  count=$((count + 1))\n'
    'done\n'
    'test "$count" -eq "$SHARDS"\n')
UNITTEST_STEP = re.compile(r'python3 -m unittest(?: [A-Za-z_][\w.]*)+ -v')
# Keys allowed where a shard or the aggregate is defined (#1785 audit F1).
# Anything else can change how the pinned commands run without changing
# them: shell (bash -n, true {0}), defaults.run.shell, env (BASH_ENV, ENV),
# strategy.matrix (runs a shard several times), container, services. The
# lists are what the jobs need today; widening one is a reviewed change here.
WORKFLOW_KEYS = {'name', 'run-name', 'on', 'permissions', 'concurrency', 'jobs'}
SHARD_JOB_KEYS = {'name', 'runs-on', 'timeout-minutes', 'steps'}
AGGREGATE_JOB_KEYS = {'name', 'runs-on', 'timeout-minutes', 'needs', 'if', 'steps'}
SHARD_STEP_KEYS = {'name', 'uses', 'with', 'timeout-minutes', 'env', 'working-directory', 'run'}
SHARD_TEST_STEP_KEYS = {'name', 'timeout-minutes', 'env', 'working-directory', 'run'}
SHARD_TEST_ENV = {'AI_SDLC_INSTALL_MODES_REQUIRE_RENDER'}
AGGREGATE_STEP_KEYS = {'name', 'env', 'run'}
# Keys with a finding of their own (an if: condition, continue-on-error).
REPORTED = {'if', 'continue-on-error'}
# Variables that make the shell or Python run other code first or change
# how it runs. A setup step could export one through $GITHUB_ENV, so the
# names are refused anywhere in the shard and aggregate jobs, and in the
# workflow outside its jobs.
EXECUTION_ENV = re.compile(r'(?<![\w])(?:BASH_ENV|ENV|SHELLOPTS|BASHOPTS|PS4|PYTHONPATH|PYTHONHOME|'
                           r'PYTHONSTARTUP|PYTHONINSPECT|LD_PRELOAD|LD_LIBRARY_PATH)(?![\w])')
NEEDS = re.compile(r'^    needs:\s*\[([^\]]*)\]\s*$')


def check_shards(root, workflow, spec):
    """Findings for one sharded suite of a workflow (see the module docstring)."""
    findings = []
    path = Path(root) / workflow
    lines = path.read_text().splitlines()
    spans = {name: (first, last) for name, first, last in jobs(lines)}
    shards, aggregate = tuple(spec['shards']), spec['aggregate']
    for name in shards + (aggregate,):
        if name not in spans:
            findings.append(orphaned.Finding(workflow, 1, 'shard or aggregate job %s does not exist' % name))
    if findings:
        return findings
    start, pattern = spec['suite']
    suite = orphaned.discovered(root, start, pattern)
    _, invocations, _ = orphaned.scan_workflow(path, root)
    findings += check_execution(workflow, lines, spans, shards, aggregate,
                                {invocation.line - 1 for invocation in invocations})

    def job_of(line):
        return next((name for name, (first, last) in spans.items() if first <= line - 1 <= last), None)

    where = {name: [] for name in suite}
    for invocation in invocations:
        for name in invocation.files:
            if name in where:
                where[name].append(job_of(invocation.line))
    for name in suite:
        jobs_ = where[name]
        in_shards = [job for job in jobs_ if job in shards]
        outside = sorted({job for job in jobs_ if job not in shards})
        if not in_shards:
            findings.append(orphaned.Finding(name, 1, 'matches %s/%s but no shard job of %s runs it (add it to one '
                                             'of %s)' % (start, pattern, workflow, ', '.join(shards))))
        elif len(in_shards) > 1:
            findings.append(orphaned.Finding(name, 1, 'runs in %d shard jobs (%s); each module belongs to one shard'
                                             % (len(in_shards), ', '.join(sorted(in_shards)))))
        if outside:
            findings.append(orphaned.Finding(name, 1, 'runs outside the shard jobs, in %s' % ', '.join(outside)))
    # A shard must fail when its tests fail: no condition, no tolerated
    # failure, and a test step that is one plain unittest command.
    guarded = conditions(lines)
    invocation_lines = {invocation.line - 1 for invocation in invocations}
    for shard in shards:
        first, last = spans[shard]
        nodes = ci_text.decode_yaml(lines[first:last + 1])
        if any(node.key == 'continue-on-error' for node in nodes):
            findings.append(orphaned.Finding(workflow, first + 1, 'shard job %s must not use continue-on-error: a '
                                             'failed test would leave it successful' % shard))
        for step_start, body in steps(lines, first, last):
            if not is_test_step(step_start, body, invocation_lines):
                continue
            if guarded.get(step_start):
                findings.append(orphaned.Finding(workflow, step_start + 1, 'a test step of shard job %s runs under an if: '
                                                 'condition' % shard))
            script = [node.value for node in ci_text.decode_yaml(body.splitlines())
                      if node.path == ('-',) and node.key == 'run']
            command = ' '.join(script[0].replace('\\\n', ' ').split()) if len(script) == 1 else ''
            words = command.split()
            options = []
            if words[-1:] == ['-v']:
                for index, word in enumerate(words[3:-1], 3):
                    if word.startswith('-'):
                        takes_value = word in ('-k', '-p', '-s', '-t') and index + 1 < len(words) - 1
                        options.append(word + (' ' + words[index + 1] if takes_value else ''))
            if words[:3] == ['python3', '-m', 'unittest'] and options:
                findings.append(orphaned.Finding(workflow, step_start + 1, 'a test step of shard job %s must not pass %s: '
                                                 'a filter runs part of a module, and only -v (last) is allowed'
                                                 % (shard, ' '.join(options))))
            elif not UNITTEST_STEP.fullmatch(command):
                findings.append(orphaned.Finding(workflow, step_start + 1, 'a test step of shard job %s must be exactly one '
                                                 '"python3 -m unittest <modules> -v" command, not %r' % (shard, command)))
    for name in suite:
        problem = tests_problem(Path(root) / name)
        if problem:
            findings.append(orphaned.Finding(name, 1, '%s: in a shard of several modules it would pass with no test '
                                             'run (#1785 audit F2)' % problem))
    for shard in shards:
        if not any(shard in jobs_ for jobs_ in where.values()):
            findings.append(orphaned.Finding(workflow, spans[shard][0] + 1, 'shard job %s runs no module of %s/%s'
                                             % (shard, start, pattern)))
    first, last = spans[aggregate]
    body = lines[first:last + 1]
    needs = [NEEDS.match(line) for line in body]
    needs = [match for match in needs if match]
    listed = sorted(part.strip() for part in needs[0].group(1).split(',')) if len(needs) == 1 else None
    if listed != sorted(shards):
        findings.append(orphaned.Finding(workflow, first + 1, 'aggregate job %s must need exactly %s (as one flow '
                                         'list), not %s' % (aggregate, ', '.join(shards), listed)))
    nodes = ci_text.decode_yaml(body)
    condition = [node.value for node in nodes if node.path == (aggregate,) and node.key == 'if']
    if condition != ['always()']:
        findings.append(orphaned.Finding(workflow, first + 1, 'aggregate job %s must run if: always() (a failed '
                                         'shard would otherwise skip it), not %s' % (aggregate, condition)))
    if any(node.key == 'continue-on-error' for node in nodes):
        findings.append(orphaned.Finding(workflow, first + 1, 'aggregate job %s must not use continue-on-error'
                                         % aggregate))
    step = (aggregate, 'steps', '-')
    if any(node.path == step and node.key == 'if' for node in nodes):
        findings.append(orphaned.Finding(workflow, first + 1, 'the step of aggregate job %s must not have an if: '
                                         'condition (a skipped step is not a failure)' % aggregate))
    runs = [node.value for node in nodes if node.path == step and node.key == 'run']
    uses = [node for node in nodes if node.path == step and node.key == 'uses']
    env = {node.key: node.value for node in nodes if node.path == step + ('env',)}
    expected = {'RESULTS': AGGREGATE_RESULTS, 'SHARDS': str(len(shards))}
    if len(runs) != 1 or uses or runs[0].strip() != AGGREGATE_SCRIPT.strip() or env != expected:
        findings.append(orphaned.Finding(workflow, first + 1, 'aggregate job %s must have one step with env %s and '
                                         'the pinned script AGGREGATE_SCRIPT' % (aggregate, expected)))
    return findings


def tests_problem(path):
    """Why the module may load no test, or None.

    It must define, at module level, a test case class with a ``def test*``,
    its own or from a module-level base class (a mixin). A test case class
    has a base that is a test case class defined earlier at module level, or
    that is not a module-level class and whose name ends in ``TestCase``
    (``unittest.TestCase``, an imported ``InstallTestCase``) or is imported
    under another name (``from unittest import TestCase as Base``). A class
    in a function or under ``if``, or a helper class that is no test case,
    loads nothing. A load_tests hook, which could load none, is refused by
    check_orphaned_tests.discovered.
    """
    try:
        tree = ast.parse(path.read_text(encoding='utf-8'))
    except (OSError, UnicodeDecodeError, SyntaxError, ValueError) as error:
        return 'cannot be parsed (%s)' % error
    local = {node.name for node in tree.body if isinstance(node, ast.ClassDef)}
    imported = {alias.asname or alias.name for node in tree.body if isinstance(node, ast.ImportFrom)
                for alias in node.names if alias.name.endswith('TestCase')}
    cases, tests = set(), {}
    for node in tree.body:
        if not isinstance(node, ast.ClassDef):
            continue
        case = False
        has_tests = any(isinstance(item, (ast.FunctionDef, ast.AsyncFunctionDef)) and item.name.startswith('test')
                        for item in node.body)
        for base in node.bases:
            if isinstance(base, ast.Name) and base.id in local:
                case = case or base.id in cases  # a local class counts by its lineage, not its name
                has_tests = has_tests or tests.get(base.id, False)
            elif isinstance(base, ast.Name):
                case = case or base.id.endswith('TestCase') or base.id in imported
            elif isinstance(base, ast.Attribute):
                case = case or base.attr.endswith('TestCase')
        tests[node.name] = has_tests
        if case:
            cases.add(node.name)
            if has_tests:
                return None
    return 'defines no test method in a module-level test case class'


def is_test_step(start, body, invocation_lines):
    """True when the step runs tests: the scanner read a run in it, or its script names unittest."""
    if invocation_lines.intersection(range(start, start + len(body.splitlines()))):
        return True
    return any(node.path == ('-',) and node.key == 'run' and 'unittest' in (node.value or '')
               for node in ci_text.decode_yaml(body.splitlines()))


def check_execution(workflow, lines, spans, shards, aggregate, invocation_lines):
    """Findings for keys and variables that change how the shard and aggregate commands run."""
    findings = []
    outside = [line for index, line in enumerate(lines)
               if not any(first <= index <= last for first, last in spans.values())]
    for node in ci_text.decode_yaml(lines):
        if node.path == () and node.key not in WORKFLOW_KEYS:
            findings.append(orphaned.Finding(workflow, node.line + 1,
                                             'workflow key %r is not allowed in a workflow with shard jobs (allowed: '
                                             '%s); it can change how the shard commands run'
                                             % (node.key, ', '.join(sorted(WORKFLOW_KEYS)))))
    for line in outside:
        match = EXECUTION_ENV.search(line)
        if match:
            findings.append(orphaned.Finding(workflow, 1, 'the workflow names %s outside its jobs; it changes how '
                                             'the shard commands run' % match.group(0)))
    for job in shards + (aggregate,):
        first, last = spans[job]
        body = lines[first:last + 1]
        is_shard = job in shards
        kind = 'shard job' if is_shard else 'aggregate job'
        allowed = SHARD_JOB_KEYS if is_shard else AGGREGATE_JOB_KEYS
        for index, line in enumerate(body):
            match = EXECUTION_ENV.search(line)
            if match:
                findings.append(orphaned.Finding(workflow, first + index + 1, '%s %s must not name %s: it changes how '
                                                 'the pinned commands run' % (kind, job, match.group(0))))
        for node in ci_text.decode_yaml(body):
            if node.path == (job,) and node.key not in allowed | REPORTED:
                findings.append(orphaned.Finding(workflow, first + 1, '%s %s must not set %r (allowed: %s)'
                                                 % (kind, job, node.key, ', '.join(sorted(allowed)))))
        for step_start, step in steps(lines, first, last):
            nodes = ci_text.decode_yaml(step.splitlines())
            if is_shard:
                test = is_test_step(step_start, step, invocation_lines)
                keys = SHARD_TEST_STEP_KEYS if test else SHARD_STEP_KEYS
            else:
                test, keys = False, AGGREGATE_STEP_KEYS
            for node in nodes:
                if node.key is None or (node.value is None and node.path == ('-',)):
                    findings.append(orphaned.Finding(workflow, step_start + 1, 'a step of %s %s cannot be read with '
                                                     'certainty' % (kind, job)))
                elif node.path == ('-',) and node.key not in keys | REPORTED:
                    findings.append(orphaned.Finding(workflow, step_start + 1, 'a step of %s %s must not set %r '
                                                     '(allowed: %s)' % (kind, job, node.key, ', '.join(sorted(keys)))))
                elif test and node.path == ('-', 'env') and node.key not in SHARD_TEST_ENV:
                    findings.append(orphaned.Finding(workflow, step_start + 1, 'a test step of shard job %s must not '
                                                     'set env %s (allowed: %s)'
                                                     % (job, node.key, ', '.join(sorted(SHARD_TEST_ENV)))))
    return findings


def conditions(lines):
    """{line index: description of the if: conditions over it} for each step."""
    guarded = {}
    for name, first, last in jobs(lines):
        job_nodes = ci_text.decode_yaml(lines[first:last + 1])
        job_if = any(node.path == (name,) and node.key == 'if' for node in job_nodes)
        for start, body in steps(lines, first, last):
            step_if = any(node.path == ('-',) and node.key == 'if'
                          for node in ci_text.decode_yaml(body.splitlines()))
            if job_if or step_if:
                where = 'job %s' % name if job_if else 'a step of job %s' % name
                for index in range(start, start + len(body.splitlines())):
                    guarded[index] = where
    return guarded


def check(root, splits=None, repeats=None, sharded=None):
    root = Path(root)
    splits = SPLITS if splits is None else splits
    repeats = REPEATS if repeats is None else repeats
    sharded = SHARDED if sharded is None else sharded
    findings = []
    for workflow, spec in sorted(sharded.items()):
        if (root / workflow).is_file():
            findings.extend(check_shards(root, workflow, spec))
        else:
            findings.append(orphaned.Finding(workflow, 1, 'workflow does not exist'))
    for workflow, (start, pattern) in sorted(splits.items()):
        path = root / workflow
        if not path.is_file():
            findings.append(orphaned.Finding(workflow, 1, 'workflow does not exist'))
            continue
        suite = orphaned.discovered(root, start, pattern)
        if not suite:
            findings.append(orphaned.Finding(workflow, 1, 'no file matches %s/%s' % (start, pattern)))
            continue
        _, invocations, problems = orphaned.scan_workflow(path, root)
        findings.extend(problems)
        guarded = conditions(path.read_text().splitlines())
        runs = {name: [] for name in suite}
        for invocation in invocations:
            for name in invocation.files:
                if name not in runs:
                    continue
                runs[name].append(invocation.line)
                where = guarded.get(invocation.line - 1)
                if where:
                    findings.append(orphaned.Finding(
                        workflow, invocation.line, '%s runs under an if: condition of %s; a split part must '
                        'always run' % (name, where)))
        allowed = repeats.get(workflow, {})
        for name in suite:
            lines = runs[name]
            if not lines:
                findings.append(orphaned.Finding(
                    name, 1, 'matches %s/%s but no part of %s runs it' % (start, pattern, workflow)))
            elif len(lines) > 1 and name not in allowed:
                findings.append(orphaned.Finding(
                    name, 1, 'runs %d times in %s (lines %s); each file belongs to one part'
                    % (len(lines), workflow, ', '.join(map(str, lines)))))
        for name, reason in sorted(allowed.items()):
            if not str(reason).strip():
                findings.append(orphaned.Finding(name, 1, 'repeat entry has no reason'))
            count = len(runs.get(name, []))
            if count < 2:
                findings.append(orphaned.Finding(
                    name, 1, 'listed in REPEATS but runs %d time(s) in %s (remove the entry)' % (count, workflow)))
            elif count > 2:
                findings.append(orphaned.Finding(
                    name, 1, 'listed in REPEATS (twice) but runs %d times in %s (lines %s)'
                    % (count, workflow, ', '.join(map(str, runs[name])))))
    return findings


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n', 1)[0])
    parser.add_argument('--root', type=Path, default=ROOT, help='repository root')
    args = parser.parse_args(argv)
    findings = check(args.root)
    for finding in findings:
        print('%s:%d: %s' % finding)
    if findings:
        print('%d split-suite finding(s); see tools/check_discover_split.py (issue #1708)' % len(findings),
              file=sys.stderr)
        return 1
    for workflow, (start, pattern) in sorted(SPLITS.items()):
        print('%s: each of the %d files of %s/%s runs unconditionally, once (or twice when listed in '
              'REPEATS: %d)' % (workflow, len(orphaned.discovered(args.root, start, pattern)), start, pattern,
                                len(REPEATS.get(workflow, {}))))
    for workflow, spec in sorted(SHARDED.items()):
        print('%s: each of the %d files of %s/%s runs in exactly one of %s; %s needs them all' % (
            workflow, len(orphaned.discovered(args.root, *spec['suite'])), *spec['suite'], ', '.join(spec['shards']),
            spec['aggregate']))
    return 0


if __name__ == '__main__':
    sys.exit(main())
