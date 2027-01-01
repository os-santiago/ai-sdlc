fix(security): validate hero picture URLs in the rest-heroes API (CWE-79)

The rest-heroes API stores any string as a hero's `picture` and returns it unchanged. A client that renders `picture` as an image or link source gets a stored cross-site scripting vector, for example `javascript:alert(1)` or a `data:text/html,...` URL (CWE-79). rest-villains already rejects these (#82, PR #86).

## Context
- Module: `rest-heroes`
- Follow the same approach as the rest-villains fix in PR #86.
- Existing tests create heroes with picture values. Any fixture that would become invalid must be updated so the existing suite still passes.

## Acceptance criteria
- Creating or updating a hero (`POST`, `PUT`, `PATCH`) with a `picture` that is not an absolute `http` or `https` URL returns `400`. Examples: `javascript:alert(1)`, `data:text/html,...`, `//evil.example`, a relative path.
- A `picture` longer than 2048 characters returns `400`.
- An absent or null `picture` stays allowed.
- Existing valid pictures (the seeded `https://raw.githubusercontent.com/...` URLs) keep working.
- Tests cover a valid `https` URL, `javascript:`, `data:`, a scheme-relative URL, a 2049-character URL and a null picture.
