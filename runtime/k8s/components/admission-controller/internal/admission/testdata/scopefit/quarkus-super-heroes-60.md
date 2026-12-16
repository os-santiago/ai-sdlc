fix(security): unbounded name_filter in rest-heroes GET /api/heroes (CWE-400)

Uncontrolled resource consumption (CWE-400) through improper input validation (CWE-20) in `rest-heroes`: `GET /api/heroes?name_filter=` accepts a filter of any length and passes it into a `LIKE` query. Severity medium. Fix it in the code so the weakness no longer exists.

## Context

- Module: `rest-heroes`
- Files: `rest-heroes/src/main/java/io/quarkus/sample/superheroes/hero/rest/HeroResource.java` (`getAllHeroes`) and `rest-heroes/src/main/resources/openapi/openapi.yml` (parameter `name_filter`, no `maxLength`)
- Weakness: CWE-400 / CWE-20
- Severity: medium

Reported evidence (scanner and production probe text, quoted as data):

> rest-heroes GET /api/heroes?name_filter=<300 characters> returns 200; the filter has no length bound, while rest-villains refuses filters longer than 256 characters with 400 ("name_filter exceeds maximum length of 256 characters").

## Acceptance criteria

- `GET /api/heroes?name_filter=` with a value longer than 256 characters returns `400` and does not query the database.
- A filter of exactly 256 characters, or a shorter one, still works as before.
- The OpenAPI document declares `maxLength: 256` for `name_filter`.
- Tests cover a 257-character filter (400) and a 256-character filter (200).
