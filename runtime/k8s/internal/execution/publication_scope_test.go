package execution_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// scopeRuntime runs the real publication controller over f with fetch, a
// writer that records every write, and a count of source fetches.
func scopeRuntime(f execution.QueuedPublicationTestFixture, fetch publicationflow.SourceLoader) (publicationflow.Runtime, *stopAtWriter) {
	writer := &stopAtWriter{stopAt: "none"}
	return publicationflow.Runtime{DB: f.DB, Writer: writer,
		Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil },
		Review: func() (publicationflow.ReviewPolicy, error) {
			return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
		},
		Fetch: fetch}, writer
}

// publicationOutcome is the request's state and reason.
func publicationOutcome(t *testing.T, f execution.QueuedPublicationTestFixture) (string, string) {
	t.Helper()
	var state, reason string
	if e := f.Admin.Pool.QueryRow(`SELECT state,reason FROM publication_requests WHERE id=$1`, f.PublicationID).Scan(&state, &reason); e != nil {
		t.Fatal(e)
	}
	return state, reason
}

// A tree plan the reference recipe refuses after the fetch (here the pinned
// source no longer matches the delta's base) is deterministic too: the
// request stops at once as tree-plan-refused.
func TestPublicationTreePlanRefusalIsTerminal(t *testing.T) {
	f := execution.NewQueuedPublicationTestFixture(t)
	changed := f.Source
	changed.Files = append([]workspacebundle.File(nil), f.Source.Files...)
	for i := range changed.Files {
		if changed.Files[i].Path != "README.md" {
			changed.Files[i].Data = []byte("drifted\n")
		}
	}
	fetches := 0
	runtime, writer := scopeRuntime(f, func(context.Context, string, string) (workspacebundle.Bundle, error) {
		fetches++
		return changed, nil
	})
	ctx := context.Background()
	state, e := runtime.PollOnce(ctx)
	if state != "publication-stopped" || publicationflow.DiagnosticStage(e) != "tree-plan-refused" || fetches != 1 || len(writer.sent) != 0 {
		t.Fatal("stop", state, e, fetches, writer.sent)
	}
	if got, reason := publicationOutcome(t, f); got != "failed" || reason != store.PublicationTreePlanRefused {
		t.Fatal("request", got, reason)
	}
	if state, e = runtime.PollOnce(ctx); state != "publication-idle" || e != nil || fetches != 1 {
		t.Fatal("the refused request was retried", state, e, fetches)
	}
}

// A source fetch failure may be transient, so it is retried. A failure that
// is not a forge availability failure counts, and only
// publicationflow.MaxSourceAttempts of them in a row spanning
// publicationflow.MinSourceFailureWindow stop the request as
// source-unavailable instead of leaving it queued until it expires. Failures
// at the poll interval stay queued well past MaxSourceAttempts.
// (sourcefetch.Unavailable failures, rate limits and 5xx answers, are never
// counted: TestSourceFailureBound and TestUnavailableClassifiesForgeAvailability.)
func TestPublicationSourceRetriesAreBounded(t *testing.T) {
	f := execution.NewQueuedPublicationTestFixture(t)
	fetches := 0
	runtime, writer := scopeRuntime(f, func(context.Context, string, string) (workspacebundle.Bundle, error) {
		fetches++
		return workspacebundle.Bundle{}, errors.New("source unavailable")
	})
	clock := time.Now()
	runtime.Now = func() time.Time { return clock }
	ctx := context.Background()
	poll := func(want string) {
		t.Helper()
		state, e := runtime.PollOnce(ctx)
		if state != "publication-stopped" || publicationflow.DiagnosticStage(e) != want {
			t.Fatal("poll", fetches, state, e)
		}
	}
	// Twice the attempts at a 5 s poll interval: still queued.
	for i := 0; i < 2*publicationflow.MaxSourceAttempts; i++ {
		poll("source")
		clock = clock.Add(5 * time.Second)
	}
	if got, _ := publicationOutcome(t, f); got != "queued" {
		t.Fatal("stopped within the failure window", got)
	}
	clock = clock.Add(publicationflow.MinSourceFailureWindow)
	poll("source-exhausted")
	if got, reason := publicationOutcome(t, f); got != "failed" || reason != store.PublicationSourceUnavailable || len(writer.sent) != 0 {
		t.Fatal("request", got, reason, writer.sent)
	}
	if state, e := runtime.PollOnce(ctx); state != "publication-idle" || e != nil {
		t.Fatal("the stopped request was retried", state, e)
	}
}

// The release manager may refuse only a queued request, and only with a
// named refusal reason; the database admits exactly those reasons.
func TestRefusePublicationIsBounded(t *testing.T) {
	f := execution.NewQueuedPublicationTestFixture(t)
	ctx := context.Background()
	for _, reason := range []string{"expired", "uncertain", "free text", ""} {
		if f.DB.RefusePublication(ctx, f.PublicationID, reason) == nil {
			t.Fatal("refused with", reason)
		}
	}
	if f.DB.RefusePublication(ctx, "publication-x", store.PublicationTreePlanRefused) == nil {
		t.Fatal("refused an invalid id")
	}
	if e := f.DB.RefusePublication(ctx, f.PublicationID, store.PublicationTreePlanRefused); e != nil {
		t.Fatal(e)
	}
	if f.DB.RefusePublication(ctx, f.PublicationID, project.DeltaTooLarge) == nil {
		t.Fatal("refused a request twice")
	}
	if _, e := f.Admin.Pool.ExecContext(ctx, `UPDATE publication_requests SET reason='made-up' WHERE id=$1`, f.PublicationID); e == nil {
		t.Fatal("the schema admitted another reason")
	}
}

// Every refusal reason is recorded by the schema (migration 0058) as a
// terminal stop that leaves no effect and does not quarantine publication.
func TestEveryPublicationRefusalIsTerminal(t *testing.T) {
	for _, reason := range store.PublicationRefusals {
		t.Run(reason, func(t *testing.T) {
			f := execution.NewQueuedPublicationTestFixture(t)
			ctx := context.Background()
			if e := f.DB.RefusePublication(ctx, f.PublicationID, reason); e != nil {
				t.Fatal(e)
			}
			if got, recorded := publicationOutcome(t, f); got != "failed" || recorded != reason {
				t.Fatal("request", got, recorded)
			}
			if blocked, e := f.DB.PublicationBlocked(ctx); e != nil || blocked {
				t.Fatal("a refusal quarantined publication", e)
			}
			if next, e := f.DB.NextPublication(ctx); e != nil || next != "" {
				t.Fatal("the refused request is still queued", next, e)
			}
		})
	}
}

// The installed manifest is the one input PrepareTree reads from the
// process: while a concurrent reload leaves it unbound to the authorizing
// policy, a refused plan keeps the request queued instead of stopping it.
func TestPublicationTreePlanWithAnUnboundManifestStaysQueued(t *testing.T) {
	f := execution.NewQueuedPublicationTestFixture(t)
	other := project.Manifest{Version: project.ManifestVersion, Repository: "example/other", BaseBranch: "main",
		Publication:  project.Publication{Allow: []string{"**"}, MaxChangedFiles: 8, MaxChangedBytes: 65536, MaxFileBytes: 32768},
		Verification: &project.Verification{Command: []string{"pytest", "-q"}, Result: project.Result{ExitCode: true}, Repeat: 1}}
	fetches := 0
	runtime, writer := scopeRuntime(f, func(context.Context, string, string) (workspacebundle.Bundle, error) {
		// The reload lands between the fetch and the plan.
		fetches++
		project.SetInstalled(&other)
		return f.Source, nil
	})
	t.Cleanup(func() { project.SetInstalled(nil) })
	state, e := runtime.PollOnce(context.Background())
	if state != "publication-stopped" || publicationflow.DiagnosticStage(e) != "tree-plan" || fetches != 1 || len(writer.sent) != 0 {
		t.Fatal("stop", state, e, fetches, writer.sent)
	}
	if got, reason := publicationOutcome(t, f); got != "queued" || reason != "" {
		t.Fatal("an unbound manifest stopped the request", got, reason)
	}
}
