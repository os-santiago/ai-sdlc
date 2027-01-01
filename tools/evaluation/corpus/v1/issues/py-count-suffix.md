`kv.count_prefix` counts keys by prefix, but there is no counterpart for
suffixes, so keys such as `*_url` are counted by hand. Add `count_suffix` in
its own module (`kv/count_suffix.py`), mirroring `count_prefix`, re-exported
from `kv/__init__.py`, with its tests beside it in `kv/test_count_suffix.py`.

## Acceptance criteria

- `count_suffix(m: dict[str, str], suffix: str) -> int` returns how many keys end with suffix.
- An empty suffix counts every key, and an empty or `None` mapping returns 0.
- Tests cover an empty mapping, an empty suffix, no match and several matches.
