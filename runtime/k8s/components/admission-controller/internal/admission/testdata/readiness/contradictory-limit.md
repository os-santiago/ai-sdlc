fix(rest-villains): bound the villain name length

Module: `rest-villains`. `Villain.name` has no upper bound in the API, so very
long names reach the database and fail there instead of at validation.

## Acceptance criteria

- The `name` field accepts at most 50 characters.
- The `name` field is validated to at most 100 characters.
- Tests cover a valid and a too-long `name`.
