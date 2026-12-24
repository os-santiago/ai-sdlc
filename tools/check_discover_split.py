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

Invocations are read with tools/check_orphaned_tests.py, so the same forms
count (``unittest discover``, ``unittest MODULE``, ``python3 test_x.py``) and
a command it cannot read with certainty is a finding here too.

Standard library only; no network access. Exit status 1 lists every finding.
"""
import argparse
from pathlib import Path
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


def check(root, splits=None, repeats=None):
    root = Path(root)
    splits = SPLITS if splits is None else splits
    repeats = REPEATS if repeats is None else repeats
    findings = []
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
    return 0


if __name__ == '__main__':
    sys.exit(main())
