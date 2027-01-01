`mathutil` has predicates such as `IsSquare`, `IsPerfect` and `IsTriangular`,
but no check for powers of two. Add one in its own file next to the other
predicates (`mathutil/is_power_of_two.go`), with its tests beside it.

## Acceptance criteria

- `IsPowerOfTwo(n int) bool` reports whether n is a positive power of two (1, 2, 4, 8, ...).
- It returns false for 0 and for negative numbers.
- Tests cover 0, 1, a negative number, 64 and 96.
