"""Vendored official schemas for the simulated Lightwell service tests (issue #1797).

The CSAF 2.0 (document and provider metadata), FIRST CVSS 2.0/3.0/3.1 and
OSV 1.6.0 JSON schemas are kept in schemas/ as unmodified upstream bytes
(terms in schemas/NOTICE) and pinned by SHA-256 in schemas/schemas.lock.json.

load() reads them offline and refuses any copy whose digest is not the
pinned one, or that is missing: it never falls back to the network, so a
test run neither depends on an upstream host nor validates against bytes
nobody reviewed.

check_upstream() (python3 vendored_schemas.py --check-upstream, run on a
schedule, never on pull requests) fetches each pinned upstream URL (an
immutable stage or tag where upstream has one) and reports any difference
from the pinned digest.
"""
import argparse
import hashlib
import json
from pathlib import Path
import re
import sys
import urllib.request

SCHEMA_DIR = Path(__file__).resolve().parent / 'schemas'
LOCK_NAME = 'schemas.lock.json'
LOCK_VERSION = 'ai-sdlc.vendored-schemas/v1'
MAX_SCHEMA_BYTES = 4 * 1024 * 1024
FILE_RE = re.compile(r'[a-z0-9][a-z0-9._-]{0,80}\.json')
DIGEST_RE = re.compile(r'[0-9a-f]{64}')


class SchemaError(Exception):
    """A vendored schema, or the lock that pins it, cannot be trusted."""


def entries(directory=SCHEMA_DIR):
    """The lock's entries: [{file, id, upstream, sha256}], each validated."""
    try:
        lock = json.loads((Path(directory) / LOCK_NAME).read_text())
    except (OSError, ValueError) as error:
        raise SchemaError(f'{LOCK_NAME} cannot be read ({error.__class__.__name__})') from None
    if not isinstance(lock, dict) or lock.get('version') != LOCK_VERSION or not isinstance(lock.get('schemas'), list):
        raise SchemaError(f'{LOCK_NAME} is not a {LOCK_VERSION} lock')
    out, files, ids = [], set(), set()
    for entry in lock['schemas']:
        if (not isinstance(entry, dict) or set(entry) != {'file', 'id', 'upstream', 'sha256'}
                or not all(isinstance(entry[k], str) for k in entry)
                or not FILE_RE.fullmatch(entry['file']) or entry['file'] == LOCK_NAME
                or not DIGEST_RE.fullmatch(entry['sha256'])
                or not entry['upstream'].startswith('https://') or not entry['id'].startswith('https://')
                or entry['file'] in files or entry['id'] in ids):
            raise SchemaError(f'{LOCK_NAME} has an invalid entry: {entry!r}'[:300])
        files.add(entry['file'])
        ids.add(entry['id'])
        out.append(entry)
    if not out:
        raise SchemaError(f'{LOCK_NAME} pins no schema')
    return out


def read_pinned(directory, entry):
    """The vendored bytes of entry, refused unless their SHA-256 is the pinned one."""
    path = Path(directory) / entry['file']
    try:
        with open(path, 'rb') as stream:
            raw = stream.read(MAX_SCHEMA_BYTES + 1)
    except OSError:
        raise SchemaError(f'{entry["file"]} is missing; restore it from git (it is never fetched)') from None
    if len(raw) > MAX_SCHEMA_BYTES:
        raise SchemaError(f'{entry["file"]} is over {MAX_SCHEMA_BYTES} bytes')
    actual = hashlib.sha256(raw).hexdigest()
    if actual != entry['sha256']:
        raise SchemaError(f'{entry["file"]} does not match its pinned SHA-256 (got {actual}); '
                          'restore it from git, or review an upstream change and update the lock')
    return raw


def load(directory=SCHEMA_DIR):
    """{schema id: parsed schema} of every pinned schema, read offline and digest-checked."""
    out = {}
    for entry in entries(directory):
        out[entry['id']] = json.loads(read_pinned(directory, entry))
    return out


def fetch(url, timeout=30):
    with urllib.request.urlopen(url, timeout=timeout) as response:
        return response.read(MAX_SCHEMA_BYTES + 1)


def check_upstream(directory=SCHEMA_DIR, fetcher=fetch):
    """[(file, problem)] for each pinned upstream whose bytes are not the pinned digest; empty when all match."""
    problems = []
    for entry in entries(directory):
        try:
            raw = fetcher(entry['upstream'])
        except Exception as error:  # noqa: BLE001 - every fetch failure is reported, never ignored
            problems.append((entry['file'], f'{entry["upstream"]} could not be fetched ({error.__class__.__name__})'))
            continue
        actual = hashlib.sha256(raw).hexdigest()
        if len(raw) > MAX_SCHEMA_BYTES or actual != entry['sha256']:
            problems.append((entry['file'], f'{entry["upstream"]} has SHA-256 {actual}, pinned {entry["sha256"]}'))
    return problems


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n\n')[0])
    parser.add_argument('--check-upstream', action='store_true',
                        help='fetch each pinned upstream URL and compare it with the pinned digest')
    args = parser.parse_args(argv)
    try:
        schemas = load()
        print(f'{len(schemas)} vendored schemas match their pinned digests')
        if args.check_upstream:
            problems = check_upstream()
            for name, problem in problems:
                print(f'upstream drift: {name}: {problem}', file=sys.stderr)
            if problems:
                return 1
            print('every pinned upstream matches its vendored copy')
    except SchemaError as error:
        print(f'vendored schemas: {error}', file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
