package execution

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// This fixture enters through the signed inbox and never manufactures a claim.
func queuedPreparationFixture(t *testing.T) *preparationFixture {
	f := newFixture(t)
	adev := []byte("bounded source availability fixture\n")
	profile, _ := json.Marshal(executor.Profile{Version: executor.ProfileVersion, Model: "fixture", MaxSteps: 4, MaxSeconds: 30, MaxTokens: 1024, ADevSHA256: workspacebundle.Digest(adev)})
	f.command.ProfileSHA256 = workspacebundle.Digest(profile)
	if _, e := f.accept(f.envelope(t, f.command)); e != nil {
		t.Fatal(e)
	}
	return &preparationFixture{fixture: f, inputs: PreparationInputs{Policy: f.Material.Policy, Intake: f.Config, Profile: profile, ADev: adev}}
}
func TestSourcePreflightUnavailableNeverClaimsOrExtendsRequest(t *testing.T) {
	f := queuedPreparationFixture(t)
	ctx := context.Background()
	before, e := f.db.ReadExecution(ctx, f.command.ID())
	if e != nil {
		t.Fatal(e)
	}
	for i := 0; i < 3; i++ {
		_, e = preflightSource(ctx, f.db, f.load, f.command.ID(), func(context.Context, string, string) (workspacebundle.Bundle, error) {
			return workspacebundle.Bundle{}, errors.New("unavailable")
		})
		if DiagnosticStage(e) != "source-unavailable" {
			t.Fatalf("unexpected diagnostic %v", e)
		}
	}
	after, e := f.db.ReadExecution(ctx, f.command.ID())
	if e != nil || !after.ExpiresAt.Equal(before.ExpiresAt) {
		t.Fatal("preflight changed expiration")
	}
	if f.Count(t, `SELECT count(*) FROM execution_requests WHERE state='queued' AND claim_token IS NULL`) != 1 || f.Count(t, `SELECT count(*) FROM model_calls`) != 0 || f.Count(t, `SELECT count(*) FROM execution_effects`) != 0 {
		t.Fatal("source outage acquired execution authority or effects")
	}
	source, e := preflightSource(ctx, f.db, f.load, f.command.ID(), f.source)
	if e != nil {
		t.Fatal(e)
	}
	claim, e := Claim(ctx, f.db, f.readyPolicy, f.command.ID())
	if e != nil {
		t.Fatal(e)
	}
	if _, e = prepare(ctx, f.db, f.load, claim, func(context.Context, string, string) (workspacebundle.Bundle, error) { return source.bundle, nil }); e != nil {
		t.Fatal(e)
	}
}
func TestSourcePreflightRejectsAuthorityChangesDuringRead(t *testing.T) {
	for _, which := range []string{"generation", "policy", "profile", "adev", "config", "source", "cancel"} {
		t.Run(which, func(t *testing.T) {
			f := queuedPreparationFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, e := preflightSource(ctx, f.db, f.load, f.command.ID(), func(ctx context.Context, repo, sha string) (workspacebundle.Bundle, error) {
				b, e := f.source(ctx, repo, sha)
				switch which {
				case "generation":
					if _, e := f.Admin.Pool.Exec(`UPDATE intake_heads SET generation=2`); e != nil {
						t.Fatal(e)
					}
				case "policy":
					f.inputs.Policy.Freeze = true
				case "profile":
					f.inputs.Profile = append(f.inputs.Profile, ' ')
				case "adev":
					f.inputs.ADev = append(f.inputs.ADev, ' ')
				case "config":
					f.inputs.Intake.TriggerLabel = "changed"
				case "source":
					b.SourceSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
				case "cancel":
					cancel()
				}
				return b, e
			})
			if e == nil {
				t.Fatal("source acquisition accepted changed authority")
			}
			if f.Count(t, `SELECT count(*) FROM execution_requests WHERE state='queued' AND claim_token IS NULL`) != 1 {
				t.Fatal("read-only preflight changed request")
			}
		})
	}
}

func TestSourcePreflightRetiresRevokedHeadAndSelectsNextRequest(t *testing.T) {
	f := queuedPreparationFixture(t)
	ctx := context.Background()
	first := f.command.ID()
	f.seedReadinessSnapshot(t, f.Snapshot(2, true))
	f.command.Generation = 2
	addQueuedWorkItem(t, f)
	if _, e := f.accept(f.envelope(t, f.command)); e != nil {
		t.Fatal(e)
	}
	head, e := f.db.NextExecution(ctx)
	if e != nil || head != first {
		t.Fatal("wrong initial queue head")
	}
	calls := 0
	_, e = acquireQueuedSource(ctx, f.db, f.load, head, func(context.Context, string, string) (workspacebundle.Bundle, error) {
		calls++
		return workspacebundle.Bundle{}, nil
	})
	var revoked revokedSourceAuthority
	if !errors.As(e, &revoked) || calls != 0 {
		t.Fatal("revoked generation fetched source")
	}
	next, e := f.db.NextExecution(ctx)
	if e != nil || next != f.command.ID() {
		t.Fatal("revoked request blocked later valid work")
	}
	if _, e = acquireQueuedSource(ctx, f.db, f.load, next, f.source); e != nil {
		t.Fatal(e)
	}
	if _, e = Claim(ctx, f.db, f.readyPolicy, next); e != nil {
		t.Fatal(e)
	}
	if f.Count(t, `SELECT count(*) FROM execution_requests WHERE state='stopped' AND claim_token IS NULL`) != 1 {
		t.Fatal("old request not retired without a claim")
	}
}
func TestSourcePreflightObservationFailurePreservesTwoQueuedRequests(t *testing.T) {
	for _, kind := range []string{"source", "loader", "observation", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			f := queuedPreparationFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			first := f.command.ID()
			addQueuedWorkItem(t, f)
			if _, e := f.accept(f.envelope(t, f.command)); e != nil {
				t.Fatal(e)
			}
			before, e := f.db.ReadExecution(ctx, first)
			if e != nil {
				t.Fatal(e)
			}
			load := f.load
			fetch := f.source
			switch kind {
			case "source":
				fetch = func(context.Context, string, string) (workspacebundle.Bundle, error) {
					return workspacebundle.Bundle{}, errors.New("source unavailable")
				}
			case "loader":
				load = func(context.Context) (PreparationInputs, error) {
					return PreparationInputs{}, store.ErrObservationUnavailable
				}
			case "observation":
				if _, e := f.Admin.Pool.Exec(`REVOKE SELECT ON intake_heads FROM aisdlc_worker; REVOKE SELECT(repository,issue_number,generation,content_key) ON intake_heads FROM aisdlc_worker`); e != nil {
					t.Fatal(e)
				}
			case "cancel":
				cancel()
			}
			if _, e = acquireQueuedSource(ctx, f.db, load, first, fetch); e == nil {
				t.Fatal("unavailable observation accepted")
			}
			after, e := f.db.ReadExecution(context.Background(), first)
			if e != nil || !before.ExpiresAt.Equal(after.ExpiresAt) {
				t.Fatal("original expiry changed")
			}
			if f.Count(t, `SELECT count(*) FROM execution_requests WHERE state='queued' AND claim_token IS NULL`) != 2 {
				t.Fatal("temporary outage retired a request")
			}
		})
	}
}

func addQueuedWorkItem(t *testing.T, f *preparationFixture) {
	t.Helper()
	var plan string
	if e := f.Admin.Pool.QueryRow(`SELECT plan_id FROM work_items WHERE uuid=$1`, f.command.WorkItemID).Scan(&plan); e != nil {
		t.Fatal(e)
	}
	f.command.WorkItemID = store.NewID()
	if e := store.UpsertWorkItem(context.Background(), f.Admin.Pool, store.WorkItemRecord{PlanID: plan, ID: "second", UUID: f.command.WorkItemID, IssueNumbers: []int{3}, AcceptanceCriteria: []string{"fixture"}, Status: "ready"}); e != nil {
		t.Fatal(e)
	}
	f.seedReadinessSnapshot(t, f.Snapshot(f.command.Generation, true))
}

// Issue #1286: a generation queued while the intake evidence is only older
// than its window (intake scans failing, for example after forge 5xx) is
// not authority that was revoked. Retiring it as authority-revoked left the
// issue's newest intake revision eligible and planned with no work, so the
// issue stayed stuck until an operator re-labeled it with a scan in
// between. Stale evidence still authorizes nothing: preflight and Claim
// refuse, the request stays queued with its original expiry, and it is
// claimed once a complete scan refreshes the evidence.
func TestStaleEvidenceKeepsQueuedGenerationUntilRefreshed(t *testing.T) {
	for _, step := range []string{"preflight", "claim"} {
		t.Run(step, func(t *testing.T) {
			f := queuedPreparationFixture(t)
			ctx := context.Background()
			id := f.command.ID()
			before, e := f.db.ReadExecution(ctx, id)
			if e != nil {
				t.Fatal(e)
			}
			stale := func() {
				if _, e := f.Admin.Pool.Exec(`UPDATE intake_cursors SET watermark=clock_timestamp()-interval '10 minutes'`); e != nil {
					t.Fatal(e)
				}
			}
			var source acquiredSource
			if step == "preflight" {
				stale()
				fetched := 0
				_, e = acquireQueuedSource(ctx, f.db, f.load, id, func(context.Context, string, string) (workspacebundle.Bundle, error) {
					fetched++
					return workspacebundle.Bundle{}, nil
				})
				var revoked revokedSourceAuthority
				if e == nil || errors.As(e, &revoked) || fetched != 0 || DiagnosticStage(e) != "source-preflight-snapshot-stale" {
					t.Fatalf("stale evidence at preflight: %v (%s), fetched %d", e, DiagnosticStage(e), fetched)
				}
			} else {
				if source, e = acquireQueuedSource(ctx, f.db, f.load, id, f.source); e != nil {
					t.Fatal(e)
				}
				stale()
				if _, e = Claim(ctx, f.db, f.readyPolicy, id); !errors.Is(e, ErrAuthority) || !RetainQueued(e) {
					t.Fatalf("stale evidence at claim: %v", e)
				}
			}
			after, e := f.db.ReadExecution(ctx, id)
			if e != nil || !after.ExpiresAt.Equal(before.ExpiresAt) {
				t.Fatal("stale evidence changed the request's expiry")
			}
			if f.Count(t, `SELECT count(*) FROM execution_requests WHERE state='queued' AND claim_token IS NULL`) != 1 {
				t.Fatal("stale evidence retired or claimed the queued generation")
			}
			// A complete scan refreshes the evidence: the same request is
			// acquired and claimed.
			if _, e := f.Admin.Pool.Exec(`UPDATE intake_cursors SET watermark=clock_timestamp(); UPDATE intake_observations SET observed_at=clock_timestamp()`); e != nil {
				t.Fatal(e)
			}
			if source, e = acquireQueuedSource(ctx, f.db, f.load, id, f.source); e != nil {
				t.Fatal(e)
			}
			claim, e := Claim(ctx, f.db, f.readyPolicy, id)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = prepare(ctx, f.db, f.load, claim, func(context.Context, string, string) (workspacebundle.Bundle, error) { return source.bundle, nil }); e != nil {
				t.Fatal(e)
			}
		})
	}
}

// Stale evidence that is also changed is a revoked authorization: it is
// still retired at once. Each case keeps every evidence row present, so the
// read does return stale evidence (the repository watermark is old) and the
// refusal comes from validating it as changed, not from a missing join.
func TestStaleEvidenceWithNewerGenerationIsStillRetired(t *testing.T) {
	for _, change := range []string{"newer-generation", "withdrawn", "changed-criteria"} {
		t.Run(change, func(t *testing.T) {
			f := queuedPreparationFixture(t)
			// Seeding a newer snapshot rebinds f.command; the queued request
			// keeps its own ID.
			id := f.command.ID()
			switch change {
			case "newer-generation":
				f.seedReadinessSnapshot(t, f.Snapshot(2, true))
			case "withdrawn":
				if _, e := f.Admin.Pool.Exec(`UPDATE admissions SET decision='rejected'`); e != nil {
					t.Fatal(e)
				}
			case "changed-criteria":
				if _, e := f.Admin.Pool.Exec(`UPDATE work_items SET acceptance_criteria='["Different scope"]'`); e != nil {
					t.Fatal(e)
				}
			}
			if _, e := f.Admin.Pool.Exec(`UPDATE intake_cursors SET watermark=clock_timestamp()-interval '10 minutes'`); e != nil {
				t.Fatal(e)
			}
			c := f.command
			if ev, e := f.db.ReadExecutionEvidence(context.Background(), c.WorkItemID, c.Repository, c.IssueNumber, 60); !errors.Is(e, store.ErrRepositoryEvidenceStale) || ev.IntakeEvent == "" {
				t.Fatalf("fixture did not reach the stale-evidence branch: %v", e)
			}
			_, e := acquireQueuedSource(context.Background(), f.db, f.load, id, f.source)
			var revoked revokedSourceAuthority
			if !errors.As(e, &revoked) || f.Count(t, `SELECT count(*) FROM execution_requests WHERE state='stopped' AND stop_reason='authority-revoked' AND claim_token IS NULL`) != 1 {
				t.Fatalf("a changed authorization with stale evidence was kept: %v", e)
			}
		})
	}
}

// Audit F2: NextExecution is a global FIFO, so only repository-wide
// staleness (failing intake scans, which the next complete scan refreshes for
// every issue) keeps a request queued. One issue's old observation while the
// intake watermark is fresh (the issue is held behind a lane, deleted or
// transferred) is refreshed by no complete scan; retaining it would hold the
// queue head until its expiry, so it retires as before #1286 and the next
// request is selected.
func TestObservationOnlyStaleEvidenceIsRetired(t *testing.T) {
	for _, step := range []string{"preflight", "claim"} {
		t.Run(step, func(t *testing.T) {
			f := queuedPreparationFixture(t)
			ctx := context.Background()
			firstCommand := f.command
			first := firstCommand.ID()
			addQueuedWorkItem(t, f)
			if _, e := f.accept(f.envelope(t, f.command)); e != nil {
				t.Fatal(e)
			}
			second := f.command.ID()
			if head, e := f.db.NextExecution(ctx); e != nil || head != first {
				t.Fatal("wrong initial queue head", e)
			}
			stale := func() {
				if _, e := f.Admin.Pool.Exec(`UPDATE intake_observations SET observed_at=clock_timestamp()-interval '10 minutes'`); e != nil {
					t.Fatal(e)
				}
				c := firstCommand
				if ev, e := f.db.ReadExecutionEvidence(ctx, c.WorkItemID, c.Repository, c.IssueNumber, 60); !errors.Is(e, store.ErrEvidenceStale) || errors.Is(e, store.ErrRepositoryEvidenceStale) || ev.IntakeEvent == "" {
					t.Fatalf("fixture did not reach the observation-only stale branch: %v", e)
				}
			}
			if step == "preflight" {
				stale()
				_, e := acquireQueuedSource(ctx, f.db, f.load, first, f.source)
				var revoked revokedSourceAuthority
				if !errors.As(e, &revoked) || RetainQueued(e) {
					t.Fatalf("observation-only stale evidence at preflight was retained: %v (%s)", e, DiagnosticStage(e))
				}
			} else {
				if _, e := acquireQueuedSource(ctx, f.db, f.load, first, f.source); e != nil {
					t.Fatal(e)
				}
				stale()
				_, e := Claim(ctx, f.db, f.readyPolicy, first)
				if !errors.Is(e, ErrAuthority) || errors.Is(e, ErrSnapshotStale) || RetainQueued(e) {
					t.Fatalf("observation-only stale evidence at claim: %v", e)
				}
				if state, e := claimRefusal(ctx, f.db, first, e); state != "rejected" || !errors.Is(e, ErrAuthority) {
					t.Fatalf("claim refusal mapped to %q: %v", state, e)
				}
			}
			if f.Count(t, `SELECT count(*) FROM execution_requests WHERE state='stopped' AND stop_reason='authority-revoked' AND claim_token IS NULL`) != 1 {
				t.Fatal("observation-only stale request was not retired")
			}
			if next, e := f.db.NextExecution(ctx); e != nil || next != second {
				t.Fatal("observation-only stale request still holds the queue head", e)
			}
		})
	}
}

// The poll maps a Claim refused by repository-wide stale evidence to
// source-deferred, keeping the request queued with its expiry, and any other
// refusal to rejected, retiring it.
func TestClaimRefusalMapping(t *testing.T) {
	f := queuedPreparationFixture(t)
	ctx := context.Background()
	id := f.command.ID()
	before, e := f.db.ReadExecution(ctx, id)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = acquireQueuedSource(ctx, f.db, f.load, id, f.source); e != nil {
		t.Fatal(e)
	}
	if _, e = f.Admin.Pool.Exec(`UPDATE intake_cursors SET watermark=clock_timestamp()-interval '10 minutes'`); e != nil {
		t.Fatal(e)
	}
	_, e = Claim(ctx, f.db, f.readyPolicy, id)
	if !errors.Is(e, ErrSnapshotStale) {
		t.Fatalf("repository-wide stale claim: %v", e)
	}
	state, e := claimRefusal(ctx, f.db, id, e)
	if state != "source-deferred" || DiagnosticStage(e) != "source-preflight-snapshot-stale" {
		t.Fatalf("stale claim mapped to %q (%s)", state, DiagnosticStage(e))
	}
	if state, e = claimRefusal(ctx, f.db, id, store.ErrObservationUnavailable); state != "source-deferred" || DiagnosticStage(e) != "source-preflight-authority" {
		t.Fatalf("unavailable claim mapped to %q (%s)", state, DiagnosticStage(e))
	}
	after, e := f.db.ReadExecution(ctx, id)
	if e != nil || !after.ExpiresAt.Equal(before.ExpiresAt) || f.Count(t, `SELECT count(*) FROM execution_requests WHERE state='queued' AND claim_token IS NULL`) != 1 {
		t.Fatal("a deferred claim changed or retired the queued request", e)
	}
	if state, e = claimRefusal(ctx, f.db, id, ErrAuthority); state != "rejected" || !errors.Is(e, ErrAuthority) {
		t.Fatalf("revoked claim mapped to %q: %v", state, e)
	}
	if f.Count(t, `SELECT count(*) FROM execution_requests WHERE state='stopped' AND stop_reason='authority-revoked' AND claim_token IS NULL`) != 1 {
		t.Fatal("a revoked claim was not retired")
	}
}
