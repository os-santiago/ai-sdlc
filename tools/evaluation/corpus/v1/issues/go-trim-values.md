Values read with `kv.Parse` can carry leading or trailing whitespace, and
callers then trim each value themselves. Add a helper to the `kv` package, in
its own file (`kv/trim_values.go`), that returns a trimmed copy of a map and
leaves the input untouched.

## Acceptance criteria

- `TrimValues(m map[string]string) map[string]string` returns a new map with the same keys and each value passed through `strings.TrimSpace`.
- The input map is not modified.
- A nil map returns an empty, non-nil map.
- Tests cover a nil map, a value with surrounding spaces and tabs, and the input staying unchanged.
