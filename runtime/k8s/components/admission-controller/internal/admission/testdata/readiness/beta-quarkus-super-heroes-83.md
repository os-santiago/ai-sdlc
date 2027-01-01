fix(security): never render unsafe picture URLs in the rest-villains UI (CWE-79, part 2 of 2)

The villains UI renders each villain's `picture` as a link and image target without checking its scheme. A stored `javascript:` or `data:` URL therefore turns the UI into a cross-site scripting vector (CWE-79). Values stored before API validation existed can still be unsafe, so the UI must defend itself whatever the API accepts.

## Context

- Module: `rest-villains`
- `src/main/resources/templates/UIResource/index.html` renders `<a href="{villain.picture}">` and `<img src="{villain.picture}">`. Qute escapes HTML, but not dangerous URL schemes.
- Server-rendered UI: `UIResource` serves the template.

## Acceptance criteria

- The UI never renders a picture URL whose scheme is not `http` or `https` as a link or image source, including values already stored in the database.
- A villain with an unsafe or missing picture is still listed (name and other fields shown), without the link or image.
- Existing valid pictures (the seeded `https://raw.githubusercontent.com/...` URLs) keep rendering as before.
- Tests cover the UI rendering of a stored `javascript:` picture, a stored `data:` picture and a valid `https` picture.
