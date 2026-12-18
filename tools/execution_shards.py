"""Balance internal/execution tests across one-based CI shards.

Refresh from one complete run with
python3 tools/execution_shards.py --refresh runtime-test-timings-*/runtime-tests.jsonl
"""
import argparse
import json
from pathlib import Path
import re
import sys
import zlib

EXECUTION_SHARDS = 6
TABLE = Path(__file__).with_name('execution-test-timings.json')
NAME = re.compile(r'(?:Test|Example|Fuzz)\S*')


def discover(lines):
    return sorted({line for line in lines if NAME.fullmatch(line)})


def partition(names, count=EXECUTION_SHARDS, timings=None):
    if count < 1:
        raise ValueError('Expected a positive shard count')
    if timings is None:
        timings = json.loads(TABLE.read_text(encoding='utf-8'))
    # Plan against the whole snapshot, even for names absent on this runner.
    loads = [0] * count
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


def refresh(paths):
    timings = {}
    for path in paths:
        with path.open(encoding='utf-8') as events:
            for line in events:
                event = json.loads(line)
                name = event.get('Test', '')
                if (event.get('Package', '').endswith('/internal/execution')
                        and event.get('Action') in ('pass', 'fail')
                        and '/' not in name and NAME.fullmatch(name)):
                    timings[name] = event['Elapsed']
    if not timings:
        raise ValueError('No execution timings found')
    TABLE.write_text(json.dumps(timings, sort_keys=True, indent=2) + '\n', encoding='utf-8')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument('--refresh', nargs='+', type=Path)
    mode.add_argument('--shard', type=int)
    parser.add_argument('--count', type=int, default=EXECUTION_SHARDS)
    args = parser.parse_args()
    if args.refresh:
        refresh(args.refresh)
        return
    if not 1 <= args.shard <= args.count:
        parser.error('Shard must be between 1 and count')
    names = discover(sys.stdin.read().splitlines())
    selected = partition(names, args.count)[args.shard - 1]
    if not selected:
        parser.error('Empty execution shard')
    print(run_regex(selected))


if __name__ == '__main__':
    main()
