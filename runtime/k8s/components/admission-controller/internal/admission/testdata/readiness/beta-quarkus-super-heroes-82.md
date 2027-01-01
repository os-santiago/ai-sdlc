fix(security): validate villain picture URLs in the rest-villains API (CWE-79, part 1 of 2)

`Villain.picture` is never validated. `POST`, `PUT` and `PATCH /api/villains` accept any string, so a client can store a `javascript:` or `data:` URL that the UI later renders as a link and image target (CWE-79). This issue covers the API side only. Safe rendering in the UI is tracked separately.

## Context

- Module: `rest-villains`
- The API is contract-first: `src/main/resources/openapi/openapi.yml` generates the interface that `VillainResource` implements.
- Existing tests create villains with picture values. Any fixture that would become invalid must be updated so the existing suite still passes.

## Acceptance criteria

- Creating or updating a villain (`POST`, `PUT`, `PATCH`) with a `picture` that is not an absolute `http` or `https` URL returns `400`. Examples: `javascript:alert(1)`, `data:text/html,...`, `//evil.example`, a relative path.
- A `picture` longer than 2048 characters returns `400`.
- An absent or null `picture` stays allowed.
- Existing valid pictures (the seeded `https://raw.githubusercontent.com/...` URLs) keep working.
- Tests cover a valid `https` URL, `javascript:`, `data:`, a scheme-relative URL, a 2049-character URL and a null picture.
