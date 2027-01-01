# Publication journal

The inactive publication journal separates release-manager ownership from the
verifier's signed handoff. Installing verification/review does not grant any
publication access. No HTTP route, GitHub credential or controller is activated.

Only a passed, cleaned behavior verification and independent review can back a
handoff. The queue binds its command, candidate, exact proof hashes and original
expiry. A fresh, exclusive 120-second claim cannot be renewed or adopted.

Four ordered effects record an exact HTTP request digest before transport:
Git tree, commit, new branch and pull request. Each acknowledgement records only
checked identifiers. Missing replies stop the claim; an unresolved effect blocks
subsequent publication. An effect's `not_sent_at` means one of two things:
the writer knows it never entered the transport (`SealPublicationNotSent`,
under the live claim), or a read proved the planned object absent (a tree or
commit lookup under the live claim, below, or reconciliation after the
settle window). HTTP errors alone never establish that an operation did not
happen.

A tree or commit is the one exception on the write path
([lookup within the claim](publication-reconciliation.md#resolution-within-the-claim-lookup)).
After an ambiguous outcome, the release manager may record its first attempt
not sent with `RecordPublicationEffectAbsent`, only from a `404` for the
expected object (computed from the journaled request) while the parent commit
stays readable, and only under the live claim. That authorizes exactly one
retry of the identical request, journaled as a fresh effect row with its own
token. Since migration 0061 the table's key is a unique index over the rows
that are not known unsent, so the retry sits next to its unsent first
attempt. The lookup stores its absence record (the kind and the expected
object SHA) in that row's receipt column, which 0061 admits on a known-unsent
row only. `BeginPublicationEffect` admits the second row only for a tree or
commit whose single earlier row carries that record and the identical
request digest; a pre-send seal never unlocks a retry.
`RecordPublicationEffectAbsent` refuses a kind that already has two rows, so
there is never a third attempt. A branch, pull request or republish keeps
its single attempt. Evidence, proofs and reconciliation read only the rows
that are not known unsent, so a retried effect contributes one receipt. A
lookup that finds the object records the receipt the response would have
given (the [content-addressed exception](publication-reconciliation.md#principle-exception-a-content-addressed-lookup)).

An unresolved effect of a failed request can later be resolved only by
[reconciliation](publication-reconciliation.md) through `ResolvePublicationEffect`.
Once the claim has settled, a read-only forge observation re-derives the
journaled request. It records either an observed receipt (the effect exists
exactly) or a known no-send. A no-send needs positive evidence of absence from
the forge, never an error from the original call: a `404` for a
content-addressed tree or commit while the parent commit stays readable, or an
empty pull request list while the head branch still points at the planned
commit. A missing branch never counts, because a ref can be created and then
deleted, and the journal refuses a branch no-send. The request itself stays
failed.

This is one of the narrow, named exceptions to the rule that an observation never
manufactures a missing receipt (the others are
[merge reconciliation](merge-reconciliation.md#principle-exception-an-observed-merge-receipt)
and the [content-addressed lookup](publication-reconciliation.md#principle-exception-a-content-addressed-lookup)
above). It applies only when all of these hold:

- the effect is uncertain;
- its request is already `failed`;
- the settle window has passed;
- the observation is read-only and exactly matches the journaled planned digest;
- the receipt is marked `observed: true`.

Such a receipt is never accepted where a live receipt is required (see the
[principle exception](publication-reconciliation.md#principle-exception-an-observed-receipt)).

Completion requires all four receipts and matching commit/branch/PR evidence.
Its proof explicitly does not authorize merge or deployment. No model content,
credentials or HTTP response body is stored in an effect receipt.

## Validation

`python3 tools/validate_runtime.py --provider podman --output /tmp/publication-validation`
runs the real PostgreSQL concurrency, role isolation, expiry and lost-COMMIT
fixtures. The fault proxy drops actual PostgreSQL COMMIT acknowledgements for
claim, intent, acknowledgement and completion. These tests create no GitHub PR
and do not prove the autonomous E2E.
