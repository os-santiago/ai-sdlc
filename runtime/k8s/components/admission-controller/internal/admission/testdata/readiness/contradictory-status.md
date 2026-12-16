fix(rest-heroes): validate the hero name on creation

Module: `rest-heroes`. `POST /api/heroes` accepts an empty `name`, which then
breaks the UI list. Reject it with a validation error.

## Acceptance criteria

- `POST /api/heroes` with an empty `name` returns `400`.
- `POST /api/heroes` with an empty `name` returns `422`.
- Tests cover an empty and a valid `name`.
