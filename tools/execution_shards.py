"""Balance contract-test work across the CI shards by measured duration.

Every shard runs a deterministic slice of internal/execution tests sized so the
package shards' slack absorbs execution load: the committed timing table records
a total per package and per test, and the partition fills each slot to the same
load. Refresh from one complete run with
python3 tools/execution_shards.py --refresh runtime-test-timings-*/runtime-tests.jsonl
"""
import argparse
import json
import math
from pathlib import Path
import re
import statistics
import sys
import zlib

EXECUTION_SHARDS = 5
STORAGE = ('internal/store', 'internal/podtransport')
PACKAGE_SLOTS = ('base', 'storage')
PARTS = PACKAGE_SLOTS + tuple('execution-%d' % i for i in range(1, EXECUTION_SHARDS + 1))
# Shard 0 also runs go build, go vet, the checkretry benchmark and the portable
# contract validation ahead of its tests; keep its execution slice smaller.
BASE_OVERHEAD_SECONDS = 60


def module_prefix(packages):
    """Module path prefix (with trailing slash) derived from internal/execution."""
    execution = [p for p in packages if p.endswith('/internal/execution')]
    if len(execution) != 1:
        raise ValueError('Unexpected Go package layout')
    return execution[0].removesuffix('internal/execution')


def package_groups(packages):
    """Split go list output, reserving internal/execution for test sharding."""
    if len(set(packages)) != len(packages):
        raise ValueError('Unexpected Go package layout')
    prefix = module_prefix(packages)
    storage = {prefix + path for path in STORAGE}
    base = set(packages) - storage - {prefix + 'internal/execution'}
    if not base or not storage.issubset(packages):
        raise ValueError('Missing base or storage packages')
    return {'base': sorted(base), 'storage': sorted(storage)}


TABLE = Path(__file__).with_name('execution-test-timings.json')
NAME = re.compile(r'(?:Test|Example|Fuzz)\S*')


def load_table():
    return json.loads(TABLE.read_text(encoding='utf-8'))


def discover(lines):
    return sorted({line for line in lines if NAME.fullmatch(line)})


def slot_index(token, count=EXECUTION_SHARDS):
    """Map a matrix label (0, storage, or a one-based execution shard) to a
    zero-based partition slot."""
    if token == '0':
        return 0
    if token == 'storage':
        return 1
    try:
        index = int(token)
    except ValueError:
        raise ValueError('Unknown shard label ' + token) from None
    if not 1 <= index <= count:
        raise ValueError('Shard must be between 1 and count')
    return index + 1


def slot_preloads(groups, prefix, package_timings, count=EXECUTION_SHARDS):
    """Fixed work already booked per slot, in seconds: the measured package
    totals for the two package slots, plus shard 0's build, vet and contract
    validation. Packages missing from the table estimate at the median
    measured package; test-only slots start empty."""
    known = [package_timings[name] for group in groups.values()
             for name in (path.removeprefix(prefix) for path in group)
             if name in package_timings]
    estimate = statistics.median(known) if known else 0
    base, storage = (sum(package_timings.get(path.removeprefix(prefix), estimate)
                         for path in groups[slot])
                     for slot in PACKAGE_SLOTS)
    return [base + BASE_OVERHEAD_SECONDS, storage] + [0.0] * count


def partition(names, count=EXECUTION_SHARDS, timings=None, preloads=None):
    if count < 1:
        raise ValueError('Expected a positive shard count')
    if timings is None:
        timings = load_table()['tests']
    if preloads is None:
        preloads = [0.0] * count
    if len(preloads) != count:
        raise ValueError('Expected one preload per shard')
    # Plan against the whole snapshot, even for names absent on this runner.
    loads = list(preloads)
    sizes = [0] * count
    known = {}
    for name in sorted(timings, key=lambda n: (-timings[n], n)):
        index = min(range(count), key=lambda i: (loads[i], sizes[i], i))
        known[name] = index
        loads[index] += timings[name]
        sizes[index] += 1

    shards = [[] for _ in loads]
    for name in sorted(set(names)):
        index = known[name] if name in known else zlib.crc32(name.encode()) % count
        shards[index].append(name)
    return shards


def run_regex(names):
    return '^(' + '|'.join(map(re.escape, names)) + ')$'


def duration(event):
    """Elapsed seconds of a terminal go test event; anything other than a
    finite nonnegative number stops the refresh so the prior table survives."""
    elapsed = event.get('Elapsed')
    if (isinstance(elapsed, bool) or not isinstance(elapsed, (int, float))
            or not math.isfinite(elapsed) or elapsed < 0):
        raise ValueError('Invalid duration for %s %s' % (
            event.get('Package', ''), event.get('Test', '') or '(package)'))
    return elapsed


def refresh(paths):
    """Rebuild the timing table from runtime-test-timings-* artifacts: per-test
    seconds for internal/execution plus a total per other module package."""
    events = []
    for path in paths:
        with path.open(encoding='utf-8') as stream:
            for line in stream:
                events.append(json.loads(line))
    prefix = next((event.get('Package', '').removesuffix('internal/execution')
                   for event in events
                   if event.get('Package', '').endswith('/internal/execution')), '')
    tests, packages = {}, {}
    for event in events:
        package, name = event.get('Package', ''), event.get('Test', '')
        if event.get('Action') not in ('pass', 'fail'):
            continue
        if package.endswith('/internal/execution'):
            if '/' not in name and NAME.fullmatch(name):
                tests[name] = duration(event)
        elif not name and prefix and package.startswith(prefix):
            relative = package[len(prefix):]
            packages[relative] = max(packages.get(relative, 0.0), duration(event))
    if not tests:
        raise ValueError('No execution timings found')
    if not packages:
        raise ValueError('No package timings found')
    TABLE.write_text(json.dumps({'packages': packages, 'tests': tests},
                                sort_keys=True, indent=2) + '\n', encoding='utf-8')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument('--refresh', nargs='+', type=Path)
    mode.add_argument('--packages', choices=PACKAGE_SLOTS)
    mode.add_argument('--shard', metavar='LABEL',
                      help='matrix label: 0, storage or a one-based execution shard')
    parser.add_argument('--count', type=int, default=EXECUTION_SHARDS)
    parser.add_argument('--go-list', type=Path,
                        help='go list ./... output; required by --shard for slot preloads')
    args = parser.parse_args()
    if args.packages:
        print(*package_groups(sys.stdin.read().splitlines())[args.packages], sep='\n')
        return
    if args.refresh:
        refresh(args.refresh)
        return
    try:
        index = slot_index(args.shard, args.count)
    except ValueError as exc:
        parser.error(str(exc))
    if args.go_list is None:
        parser.error('--shard requires --go-list with the go list ./... output')
    try:
        listed = args.go_list.read_text(encoding='utf-8').splitlines()
        groups = package_groups(listed)
        prefix = module_prefix(listed)
    except (OSError, ValueError) as exc:
        parser.error(str(exc))
    table = load_table()
    if not table['packages']:
        parser.error('Package timings missing; refresh ' + TABLE.name +
                     ' from a complete contract-tests run')
    names = discover(sys.stdin.read().splitlines())
    if not names:
        parser.error('No execution tests discovered')
    preloads = slot_preloads(groups, prefix, table['packages'], args.count)
    selected = partition(names, len(preloads), table['tests'], preloads)[index]
    if not selected and index >= len(PACKAGE_SLOTS):
        parser.error('Empty execution shard')
    print(run_regex(selected))


if __name__ == '__main__':
    main()
