feat(rest-fights): add fight statistics

Module: `rest-fights`. Operators want statistics about fights in one place:
counts, winners and timings, exposed by the API and shown in the UI.

## Acceptance criteria

- `GET /api/fights/stats` returns `200` with a JSON object.
- The object has a `total` field with the number of fights.
- The object has a `heroWins` field.
- The object has a `villainWins` field.
- The object has an `averageDurationMs` field.
- The object has a `lastFightAt` field.
- The UI shows the totals on a new statistics page.
- The UI shows a chart of wins per day.
- Tests cover an empty database and one fight.
