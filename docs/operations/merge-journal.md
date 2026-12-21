# Fresh merge authority and durable outcomes

The merge journal is inactive infrastructure for the Homedir pilot. No installed
profile grants access to its tables, and it exposes no public input, controller
or GitHub mutation. The only product input remains an eligible issue.

A completed publication is historical evidence. Its expired generation,
verification, review and publication leases cannot be renewed while CI runs.
The next stage requires a new signed `merge-publication` capability owned by
`release-manager`, with an exact `auto-merge-low` ceiling and at most two minutes
of validity. The authenticated gate imposes a tighter 30-second lifetime on the
entire command and claim; no effect or completion can outlive that observation.
It binds the immutable publication record, authenticated gate
observation, repository, issue, PR, head, base, tree and branch.

Each request has one non-adoptable claim for at most 90 seconds, further capped
by the gate and command expiry. Its single external-effect intention must commit
before a transport is attempted. A missing acknowledgement quarantines
subsequent merges; only a trusted pre-send result can attest that no transport
was attempted. No HTTP retry, claim adoption or administrative replay is
provided.

A publication has at most one request that may have been sent: the partial
unique index `merge_requests_publication_attempt` (migration 0040) covers every
request whose reason is not `not-sent`, so a publication can never hold two
queued, claimed, merged, uncertain or expired requests, nor be merged twice.
`StopMerge` and `ExpireMerges` assign `not-sent` themselves, never on a caller's
word: under the request's row lock, after any concurrent effect intent has
committed, a request with no merge effect, or whose only effect is sealed
not-sent, is `not-sent`; otherwise the reason stays `uncertain` (or `expired`). A
failed request can never gain an effect afterwards, because an intent needs a
live claim. Only then may `NextMergePublication` and `QueueMerge` admit a new
request for that publication: with a fresh gate observation and signed command,
at most `store.MergeAttempts` (3) requests per publication, and only after the
latest earlier command expired at least the scheduled wait ago
(`store.MergeRetryWaits`: 30 seconds after one attempt, 2 minutes after two). `QueueMerge` takes the merge claim lock
to serialize those checks. Existing failed requests keep their recorded reason;
the migration reclassifies nothing. `RefuseMerge` records the one request that
is failed without a claim: a signed command bound to a gate that observed a
concluded failed required check, inserted and failed with reason
`required-check-failed` in one transaction under the same attempt rules
(migration 0054, [merge controller](merge-controller.md#a-required-check-failed)).
It has no effect, sends nothing and ends the publication's attempts.
`RecordInfraRetry` (migration 0080,
[infrastructure retry](merge-controller.md#infrastructure-retry)) records the
same kind of request. A `required-check-infra-retry` record of the one re-run
of a head's failed jobs is admitted once per publication and head, written
before the forge call. Its signed gate names the re-run workflow run attempts
(`infraRetryRuns`, one to four), a field the journal refuses on any other
request; a record whose gate does not match its signed command's digest is
never read. Like `not-sent` it does not end the publication and is no
attempt. A re-run that fails again is refused with `RefuseMerge`
(`required-check-failed`). `RefuseNonRequiredMerge` (migration 0089,
[a check that is not required failed](merge-controller.md#a-check-that-is-not-required-failed))
records the same kind of refusal with reason `non-required-check-infra-failure`
or `non-required-check-failed`, bound to a gate that reports
`nonRequiredCheckFailed`; the journal binds every refusal reason to its kind
of gate, and a re-run record (of required checks or of checks that are not
required) to exactly one kind. Every refusal and re-run record gate carries
the failure's completion time (`failedAt`, from the same snapshot of the
head's checks as its flag), and a ready gate never does. After the claim
has settled, [merge reconciliation](merge-reconciliation.md) may resolve the
effect of a failed request through `ResolveMergeEffect`, from a read-only forge
observation only; the request stays failed and no merged record is written.

Every authority-bearing journal boundary revalidates the receipt against the
current policy loader, including freeze and the exact autonomy ceiling. Gate
bytes and the public policy are archived; terminal reads revalidate the original
signature and gate at the database completion time.

Completion atomically records the acknowledged merge and an immutable terminal
snapshot. The database assigns its timestamp; the component cannot backdate,
update or delete it. Reading this fact does not authorize deployment or renew
merge authority. Inconsistent or missing legacy records fail closed.

Before activation, the operational controller must re-read current issue,
policy and authenticated forge observations at each effect boundary, enforce
native strict required checks and resolved review feedback, and send a single
head-conditioned merge request. Its independently reviewed installer must grant
only the columns required by that capability. Artifact build, provenance,
promotion and deployment remain separately authorized stages.
