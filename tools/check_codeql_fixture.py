#!/usr/bin/env python3
"""Run the SecretRef CodeQL regression fixture and compare it with its markers (#1827).

tools/secret_ref.SecretRef keeps CodeQL's name heuristics from reporting a
Kubernetes Secret *name* as a secret *value*. That only works because CodeQL
does not propagate taint through an attribute read, and the type is only
acceptable if real values in the same code are still reported. Both halves
depend on the CodeQL version, so the codeql (python) job runs this check with
the same CLI and query packs it just analysed the repository with:

1. copy .github/codeql/fixtures/secret-ref/*.py and tools/secret_ref.py into
   a scratch source root (the fixture directory is excluded from the
   repository's own analysis by .github/codeql/codeql-config.yml);
2. ``codeql database create --language=python --build-mode=none``;
3. ``codeql database analyze`` with QUERIES, to SARIF;
4. compare: a fixture line ending in ``# codeql-expect: <rule>[, <rule>]``
   must get exactly those rule IDs; a line ending in
   ``# codeql-residual: <rule>[, <rule>]`` may get any of those rule IDs or
   none (a route CodeQL is known not to see, closed by a run-time check
   instead; listed in the output), and every other line none.

Fails closed: a SARIF file that cannot be read, has no run, a result
without a file and line, a query from QUERIES that did not run, or a query
that no marker expects (so a fixture that stopped exercising it cannot
pass) is a finding. Standard library only; the CodeQL CLI is the only
external tool. Exit status 1 lists every finding.
"""
import argparse
import json
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
FIXTURE = ROOT / '.github' / 'codeql' / 'fixtures' / 'secret-ref'
SUPPORT = (ROOT / 'tools' / 'secret_ref.py',)
# Query path in the standard pack -> the rule ID it reports.
QUERIES = {
    'codeql/python-queries:Security/CWE-312/CleartextLogging.ql': 'py/clear-text-logging-sensitive-data',
    'codeql/python-queries:Security/CWE-312/CleartextStorage.ql': 'py/clear-text-storage-sensitive-data',
    'codeql/python-queries:Security/CWE-327/WeakSensitiveDataHashing.ql': 'py/weak-sensitive-data-hashing',
}
MARKER = re.compile(r'#\s*codeql-(expect|residual):\s*(.*?)\s*$')
RULE = re.compile(r'[a-z]+/[a-z0-9-]+')


def expectations(files):
    """({(file name, line): frozenset(rule IDs)} expected, the same for residual lines, marker findings)."""
    expected, residual, findings = {}, {}, []
    for path in files:
        for number, line in enumerate(path.read_text(encoding='utf-8').splitlines(), 1):
            match = MARKER.search(line)
            if not match:
                continue
            rules = [rule.strip() for rule in match.group(2).split(',')]
            if not rules or not all(RULE.fullmatch(rule) for rule in rules):
                findings.append('%s:%d: malformed codeql-%s marker' % (path.name, number, match.group(1)))
                continue
            (expected if match.group(1) == 'expect' else residual)[(path.name, number)] = frozenset(rules)
    return expected, residual, findings


def actual_results(sarif):
    """({(file name, line): frozenset(rule IDs)}, rule IDs that ran, findings) from a SARIF document."""
    results, ran, findings = {}, set(), []
    runs = sarif.get('runs') if isinstance(sarif, dict) else None
    if not isinstance(runs, list) or not runs:
        return results, ran, ['sarif: no run']
    for run in runs:
        driver = ((run.get('tool') or {}).get('driver') or {})
        ran.update(rule.get('id') for rule in driver.get('rules') or [] if isinstance(rule, dict))
        for extension in (run.get('tool') or {}).get('extensions') or []:
            ran.update(rule.get('id') for rule in extension.get('rules') or [] if isinstance(rule, dict))
        for result in run.get('results') or []:
            try:
                location = result['locations'][0]['physicalLocation']
                key = (Path(location['artifactLocation']['uri']).name, int(location['region']['startLine']))
                rule = result['ruleId']
            except (KeyError, IndexError, TypeError, ValueError):
                findings.append('sarif: a result without a rule, file and line')
                continue
            results.setdefault(key, set()).add(rule)
    return {key: frozenset(rules) for key, rules in results.items()}, ran, findings


def compare(expected, actual, ran, rules, residual=None):
    """Findings, comparing actual results with expected and residual lines."""
    residual = residual or {}
    findings = []
    for rule in sorted(rules):
        if rule not in ran:
            findings.append('%s: query did not run' % rule)
        if not any(rule in wanted for wanted in expected.values()):
            findings.append('%s: no codeql-expect marker exercises it' % rule)
    for key in sorted(set(expected) | set(actual)):
        wanted, got = expected.get(key, frozenset()), actual.get(key, frozenset())
        for rule in sorted(wanted - got):
            findings.append('%s:%d: expected %s, not reported (a real value is no longer detected)' % (key + (rule,)))
        for rule in sorted(got - wanted - residual.get(key, frozenset())):
            findings.append('%s:%d: unexpected %s (a Secret-name case is reported again)' % (key + (rule,)))
    return findings


def run_codeql(codeql, work, threads):
    source = work / 'src'
    source.mkdir()
    files = sorted(FIXTURE.glob('*.py'))
    for path in files + list(SUPPORT):
        shutil.copy2(path, source / path.name)
    database, output = work / 'db', work / 'results.sarif'
    subprocess.run([codeql, 'database', 'create', str(database), '--language=python', '--build-mode=none',
                    '--source-root', str(source), '--threads', str(threads)], check=True, stdout=subprocess.DEVNULL)
    subprocess.run([codeql, 'database', 'analyze', str(database), *QUERIES, '--format=sarif-latest',
                    '--output', str(output), '--threads', str(threads)], check=True, stdout=subprocess.DEVNULL)
    return [source / path.name for path in files], output


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument('--codeql', required=True, help='path of the CodeQL CLI')
    parser.add_argument('--threads', type=int, default=0)
    args = parser.parse_args(argv)
    with tempfile.TemporaryDirectory() as scratch:
        try:
            files, output = run_codeql(args.codeql, Path(scratch), args.threads)
        except (OSError, subprocess.CalledProcessError) as error:
            print('codeql: %s' % error)
            return 1
        expected, residual, findings = expectations(files)
        try:
            sarif = json.loads(output.read_text(encoding='utf-8'))
        except (OSError, ValueError) as error:
            print('sarif: unreadable: %s' % error.__class__.__name__)
            return 1
    actual, ran, more = actual_results(sarif)
    findings += more + compare(expected, actual, ran, set(QUERIES.values()), residual)
    for finding in findings:
        print(finding)
    if findings:
        return 1
    for key in sorted(residual):
        print('%s:%d: residual, %s (closed at run time)' % (key + ('reported' if actual.get(key) else 'not reported',)))
    print('SecretRef fixture: %d expected alert line(s) reported, %d residual line(s), no other alert'
          % (len(expected), len(residual)))
    return 0


if __name__ == '__main__':
    sys.exit(main())
