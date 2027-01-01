fix(validation): reject villain otherName longer than 255 characters in rest-villains

A villain's `otherName` has no length constraint in the API, while the database column defaults to `varchar(255)`. A longer value is accepted by validation and then fails at persistence, so the client gets a server error instead of a validation error.

## Context
- Module: `rest-villains`
- `Villain.name` already uses `@Size(min = 3, max = 50)`; `otherName` has no constraint.
- The API is contract-first: `src/main/resources/openapi/openapi.yml` generates the interface that `VillainResource` implements.

## Acceptance criteria
- Creating or updating a villain (`POST`, `PUT`, `PATCH`) with an `otherName` longer than 255 characters returns `400`.
- An `otherName` of exactly 255 characters is accepted.
- An absent or null `otherName` stays allowed.
- Tests cover 255 and 256 characters and a null value.
