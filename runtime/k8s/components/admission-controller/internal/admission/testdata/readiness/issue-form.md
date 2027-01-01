fix: reject villain otherName longer than 255 characters

### Module or component

rest-villains

### Current behaviour

A villain's otherName has no length constraint in the API, while the database column is varchar(255). A longer value passes validation and fails at persistence, so the client gets a server error.

### Expected behaviour

The API rejects an otherName longer than 255 characters with a validation error.

### Acceptance criteria

- Creating or updating a villain (POST, PUT, PATCH) with an otherName longer than 255 characters returns 400.
- An otherName of exactly 255 characters is accepted.
- An absent or null otherName stays allowed.
- Tests cover 255 and 256 characters and a null value.

### Example inputs and outputs

POST /api/villains with otherName of 256 characters -> 400

### Out of scope

_No response_
