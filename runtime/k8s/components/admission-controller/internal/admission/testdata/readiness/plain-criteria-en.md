feat(rest-heroes): sort, filter and paginate the heroes list

The heroes list in the UI shows heroes in insertion order with no way to find
one, so long lists are hard to use. Sort, filter and paginate it.

## Acceptance criteria

- Heroes are sorted alphabetically by name.
- Sorting ignores case.
- Users can filter villains by name.
- Fights are ordered newest first.
- The heroes list is paginated.
- Deleting a hero removes it from the list.
- Search is case-insensitive.
- The hero name is trimmed before saving.
