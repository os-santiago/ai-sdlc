fix(security): unvalidated picture URL rendered as link in rest-heroes UI (CWE-79)

The heroes UI renders each hero's `picture` as a link and image target without validating it, so a stored `javascript:` or `data:` URL turns the UI into a cross-site scripting vector (CWE-79).

## Context

- Module: `rest-heroes`
- `src/main/resources/templates/UIResource/index.html` renders `<a href="{hero.picture}">` and `<img src="{hero.picture}">`. Qute escapes HTML, but not dangerous URL schemes.
- `Hero.picture` has no validation. `POST`, `PUT` and `PATCH /api/heroes` accept any string.
- The API is contract-first: `src/main/resources/openapi/openapi.yml` generates the interface that `HeroResource` implements.

## Acceptance criteria

- Creating or updating a hero (`POST`, `PUT`, `PATCH`) with a `picture` that is not an absolute `http` or `https` URL returns `400`. Examples: `javascript:alert(1)`, `data:text/html,...`, `//evil.example`, a relative path.
- A `picture` longer than 2048 characters returns `400`.
- An absent or null `picture` stays allowed.
- The UI never renders a picture URL whose scheme is not `http` or `https` as a link or image source, including values already stored before this change.
- Existing valid pictures (the seeded `https://raw.githubusercontent.com/...` URLs) keep working.
- Tests cover a valid `https` URL, `javascript:`, `data:`, a scheme-relative URL, a 2049-character URL, a null picture, and the UI rendering of a stored `javascript:` picture.
