fix: reject names that are too long

Names longer than the database allows are accepted by validation and then
fail when they are saved, so the client gets a server error instead of a
validation error.

## Acceptance criteria

- Creating an item with a name longer than 255 characters returns 400.
- A name of exactly 255 characters is accepted.
- Tests cover 255 and 256 characters.
