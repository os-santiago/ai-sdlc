In `rest-villains`, a villain's `powers` field is one comma-separated string
(for example `Durability, Intelligence, Stamina` in `import.sql`), so code that
needs the individual powers splits and trims it by hand. Add a helper method
on the `Villain` entity that returns the powers as a list. The stored column
and the REST API stay as they are.

## Acceptance criteria

- `Villain#powerList()` returns a `List<String>` of the comma-separated entries of `powers`, each trimmed, in their original order, skipping blank entries.
- It returns an empty list when `powers` is null or blank.
- The JSON of the villain endpoints gains no new field.
- Unit tests under `rest-villains/src/test/java` cover null, blank, one power and several powers with extra spaces.
