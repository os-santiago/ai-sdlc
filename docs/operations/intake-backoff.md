# Intake backoff and its reset

The intake scans the installed repository's issues on a cursor, one per
repository and intake configuration. A scan that does not complete keeps the
cursor's watermark, so the next scan starts again from the same point. It
also backs off, so a failing forge or a cluster without egress is not hit
every few seconds (issue
[#1108](https://github.com/os-santiago/ai-sdlc/issues/1108)).

## Backoff

After `n` consecutive incomplete scans, the next scan waits `30 s × 2^min(n,6)`:
1, 2, 4, 8 and 16 minutes, then 32 minutes after every later failure. A GitHub
`Retry-After` or rate-limit reset longer than that delay sets the wait instead,
up to 24 hours. A complete scan sets the failure count back to 0, and the next scan
runs after the configured poll interval.

A transient failure is retried sooner: when GitHub answered `5xx` or the
request did not complete (the `-status-5xx`, `-transport` and
`-transport-timeout` steps below), the next scan waits at most one poll
interval (`pollSeconds`), however many failures came before. Such a blip
usually clears within seconds, and the issue evidence that in-flight work
relies on is only refreshed by a complete scan: with the exponential backoff
two `5xx` answers in a row aged it for minutes after GitHub had recovered, and
stopped generation (`execution-authority-snapshot-stale`) and verification
(`candidate-import-fence`) runs. Retrying at the poll interval asks GitHub no
more often than a healthy installation does. The failure count still grows,
and an explicit `Retry-After` longer than one minute is still honoured; the
forge's default one-minute floor for an answer without one is not applied.
A DNS failure (a node without egress), a rate limit (`403`, `429`), any other
refusal, an oversized or invalid response and a database failure keep the
exponential backoff. In-flight stages size their wait for fresh evidence on
this retry: see
[bounded wait for stale evidence](executor-failure-diagnostics.md#bounded-wait-for-stale-evidence).

Each incomplete scan logs one bounded line. It never includes a URL, a
credential or issue content:

```text
intake scan incomplete at list-dns; cursor retained (failures 6, next scan in 32m0s)
```

The step names where the scan stopped. When the forge refused the request,
the step also names the cause:

| Step suffix | Cause |
| --- | --- |
| `-dns` | the GitHub host name did not resolve: on a local cluster the nodes usually have no egress at all |
| `-transport` | the request did not complete: connection refused or reset, network unreachable, TLS or client timeout |
| `-bound` | a response or page exceeded its reviewed size or page bound |
| `-invalid-response` | a response did not decode or failed validation |
| `-status-403`, `-status-429`, `-status-4xx`, `-status-5xx` | GitHub answered with that status class |
| `-timeout` | the scan's 90-second bound ended |

For example, `list-dns` means the issue list could not resolve GitHub, and
`snapshot-base-transport` means the base branch read did not complete.

The first complete scan after failures logs `intake scan complete; backoff
cleared`. The doctor's [intake-cursor](doctor.md#intake-cursor) check reads
these lines.

## Reset the backoff

Once the cause is fixed (for example, cluster egress restored, see
[local evaluation troubleshooting](local-evaluation-troubleshooting.md)),
the intake would still wait out its backoff, up to 32 minutes (longer after
a GitHub `Retry-After`), before it scans again. Make the next scan due now from the intake's own pod. The image has no
shell: the command runs the intake binary with its own database identity and
prints no credential.

```bash
# Select the installation's own cluster: the installer does not change your
# default kubectl context (the doctor's remedy prints this command filled in).
cluster=ai-sdlc-quarkus
kubectl --kubeconfig "${XDG_STATE_HOME:-$HOME/.local/state}/ai-sdlc/$cluster/kubeconfig" --context "kind-$cluster" \
  -n ai-sdlc-runtime exec deploy/ai-sdlc-intake -- /component reset-backoff \
  --actor <operator> --note "kind egress restored with podman network reload"
```

It prints `ai-sdlc.intake-backoff-reset/v1` JSON:

```json
{
  "version": "ai-sdlc.intake-backoff-reset/v1",
  "repository": "example-org/project",
  "recorded": true,
  "failuresBefore": 6,
  "nextPollBefore": "2026-12-09T02:16:00Z",
  "resetAt": "2026-12-09T01:46:10Z"
}
```

The next scan runs within seconds. It is an ordinary scan: the reset does not
touch the watermark, any recorded revision or GitHub.

- **Idempotent.** A cursor that is already due and has no failure is not reset
  again. The answer then has `recorded: false` and no `resetAt`, and nothing
  is journaled.
- **Refusals.** The reset refuses when the intake has no cursor yet, because
  it has never scanned with this configuration. It also refuses while a scan
  holds the cursor's lease, because that scan's completion writes the next
  poll. Retry after the scan ends, at most two minutes. An invalid actor or
  note is refused before any change.
- **Audited.** A reset is one immutable row of `intake_backoff_resets`
  (migration 0068). The row holds the cursor (repository and configuration
  digest), the actor (`[A-Za-z0-9][A-Za-z0-9._@-]{0,99}`), the note (1 to 500
  bytes, no control characters), the failure count and next poll it replaced,
  and the database time. It is written in the same transaction as the cursor
  update. Only the intake role may insert or read it, and no role may update
  or delete it. This row is the journal the command guarantees. RBAC limits
  the `kubectl exec` to whoever may exec into the intake pod. The cluster
  records the exec itself only when API server auditing is enabled with a
  policy that covers `pods/exec`. The local kind installation does not enable
  auditing, so there only the row records the reset.

## Upgrade impact

Migration 0068 adds the empty `intake_backoff_resets` table, its owner
policies and, through role provisioning, the intake's insert-only grant. It is
admitted by its own reviewed configuration-fence list
(`store.IntakeBackoffMigrations`): no historical record changes meaning, and
a reset is never in-flight work. An intake that runs before the migration has
no reset subcommand. Its backoff and scans work as before.
