package execution_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// stopAtWriter completes every effect before stopAt as a forge that answers
// exactly would (both fence calls, the planned object). At stopAt it passes
// the pre-send fence (the intent is journaled, so the request may have been
// sent) and then fails with a bounded writer class, as publication.Writer
// does for a lost or refused request. It has no network transport at all.
type stopAtWriter struct {
	stopAt, class string
	sent          []string
}

func (w *stopAtWriter) step(ctx context.Context, f publication.WriteFence, kind string) error {
	w.sent = append(w.sent, kind)
	digest := authority.Digest([]byte(kind))
	if e := f(ctx, digest); e != nil {
		return e
	}
	if kind == w.stopAt {
		return publication.StopError(w.class)
	}
	return f(ctx, digest)
}

func (w *stopAtWriter) CreateTree(ctx context.Context, f publication.WriteFence, p publication.TreePlan) (string, error) {
	return p.ExpectedTreeSHA, w.step(ctx, f, "tree")
}
func (w *stopAtWriter) CreateCommit(ctx context.Context, f publication.WriteFence, p publication.TreePlan, parent string, date time.Time) (string, error) {
	return strings.Repeat("a", 40), w.step(ctx, f, "commit")
}
func (w *stopAtWriter) CreateBranch(ctx context.Context, f publication.WriteFence, p publication.TreePlan, sha string) error {
	return w.step(ctx, f, "branch")
}
func (w *stopAtWriter) CreatePullRequest(ctx context.Context, f publication.WriteFence, p publication.TreePlan, source, sha, digest string) (publication.PublishedPullRequest, error) {
	return publication.PublishedPullRequest{}, w.step(ctx, f, "pull-request")
}

// The controller names the stage and the writer's bounded class of a stopped
// forge write (publicationflow.DiagnosticStage), for each of the four
// effects, through the real controller and journal, with a different class
// per stage. The stop leaves
// the effect uncertain, so publication is quarantined.
func TestPublicationControllerReportsTheWriterStopClass(t *testing.T) {
	for _, c := range []struct{ stage, class string }{
		{"tree", "status-422"}, {"commit", publication.StopTransport}, {"branch", "status-5xx"}, {"pull-request", publication.StopMismatch},
	} {
		stage := c.stage
		t.Run(stage, func(t *testing.T) {
			f := execution.NewQueuedPublicationTestFixture(t)
			ctx := context.Background()
			writer := &stopAtWriter{stopAt: stage, class: c.class}
			fetches := 0
			runtime := publicationflow.Runtime{DB: f.DB, Writer: writer,
				Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil },
				Review: func() (publicationflow.ReviewPolicy, error) {
					return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
				},
				Fetch: func(_ context.Context, repo, sha string) (workspacebundle.Bundle, error) {
					fetches++
					if repo != f.Policy.Repository || sha != f.Source.SourceSHA {
						return workspacebundle.Bundle{}, errors.New("unplanned source")
					}
					return f.Source, nil
				}}
			state, e := runtime.PollOnce(ctx)
			var stopped publicationflow.ControllerError
			if state != "publication-stopped" || !errors.As(e, &stopped) || stopped.Stage != stage || stopped.Class != c.class {
				t.Fatal("stop", state, e)
			}
			if got := publicationflow.DiagnosticStage(e); got != stage+"-"+c.class {
				t.Fatal("diagnostic stage", got)
			}
			if fetches != 1 || writer.sent[len(writer.sent)-1] != stage {
				t.Fatal("controller did not reach the stage", fetches, writer.sent)
			}
			var reason string
			if e := f.Admin.Pool.QueryRow(`SELECT reason FROM publication_requests WHERE id=$1 AND state='failed'`, f.PublicationID).Scan(&reason); e != nil || reason != "uncertain" {
				t.Fatal("stopped request", reason, e)
			}
			if blocked, e := f.DB.PublicationBlocked(ctx); e != nil || !blocked {
				t.Fatal("uncertain effect did not quarantine", e)
			}
		})
	}
	// A source the hook cannot read stops before any claim or write.
	t.Run("source", func(t *testing.T) {
		f := execution.NewQueuedPublicationTestFixture(t)
		writer := &stopAtWriter{stopAt: "tree"}
		runtime := publicationflow.Runtime{DB: f.DB, Writer: writer,
			Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil },
			Review: func() (publicationflow.ReviewPolicy, error) {
				return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
			},
			Fetch: func(context.Context, string, string) (workspacebundle.Bundle, error) {
				return workspacebundle.Bundle{}, errors.New("source unavailable")
			}}
		state, e := runtime.PollOnce(context.Background())
		if state != "publication-stopped" || publicationflow.DiagnosticStage(e) != "source" || len(writer.sent) != 0 {
			t.Fatal("source stop", state, e, writer.sent)
		}
		var queued string
		if e := f.Admin.Pool.QueryRow(`SELECT state FROM publication_requests WHERE id=$1`, f.PublicationID).Scan(&queued); e != nil || queued != "queued" {
			t.Fatal("request claimed without a source", queued, e)
		}
	})
}
