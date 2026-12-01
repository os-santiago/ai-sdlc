Add a helper that returns the middle of two integer bounds, in its own file
(`mathutil/midpoint.go`) with its tests beside it. Follow the examples in the
criteria exactly; they define the rounding.

## Acceptance criteria

- `Midpoint(a, b int) int` returns the integer midpoint of a and b.
- `Midpoint(2, 8)` returns 5.
- `Midpoint(2, 8)` returns 6.
- Tests assert both of the examples above.
