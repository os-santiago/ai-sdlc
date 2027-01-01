`mathutil` has `is_perfect` and `is_triangular` but no check for Armstrong
(narcissistic) numbers. Add one in its own module (`mathutil/is_armstrong.py`),
re-exported from `mathutil/__init__.py`, with its tests beside it in
`mathutil/test_is_armstrong.py`.

## Acceptance criteria

- `is_armstrong(n: int) -> bool` reports whether n equals the sum of its decimal digits, each raised to the power of the number of digits (for example 153 = 1^3 + 5^3 + 3^3).
- Negative numbers return False, and 0 through 9 return True.
- Tests cover 0, 9, 10, 153, 154 and -153.
