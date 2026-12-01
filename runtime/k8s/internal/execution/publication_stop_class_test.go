package execution_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// stopAtWriter completes every effect before stopAt as a forge that answers
// exactly would (both fence calls, the planned object), and sends stopAt
// through the real publication.Writer whose request context ends right after
// its pre-send fence passed: the writer then stops with its own bounded
// "transport" class before any connection is made, and the effect stays
// uncertain exactly as a lost request would.
type stopAtWriter struct {
	stopAt string
	real   *publication.Writer
	sent   []string
}

func (w *stopAtWriter) answer(ctx context.Context, f publication.WriteFence, kind string) error {
	w.sent = append(w.sent, kind)
	digest := authority.Digest([]byte(kind))
	if e := f(ctx, digest); e != nil {
		return e
	}
	return f(ctx, digest)
}

// lost wraps the controller's fence: the first call (the pre-send fence that
// journals the intent) runs, then the request context ends.
func (w *stopAtWriter) lost(ctx context.Context, f publication.WriteFence, kind string) (context.Context, publication.WriteFence) {
	w.sent = append(w.sent, kind)
	ctx, cancel := context.WithCancel(ctx)
	return ctx, func(c context.Context, digest string) error {
		e := f(c, digest)
		cancel()
		return e
	}
}

func (w *stopAtWriter) CreateTree(ctx context.Context, f publication.WriteFence, p publication.TreePlan) (string, error) {
	if w.stopAt == "tree" {
		ctx, f = w.lost(ctx, f, "tree")
		return w.real.CreateTree(ctx, f, p)
	}
	return p.ExpectedTreeSHA, w.answer(ctx, f, "tree")
}
func (w *stopAtWriter) CreateCommit(ctx context.Context, f publication.WriteFence, p publication.TreePlan, parent string, date time.Time) (string, error) {
	if w.stopAt == "commit" {
		ctx, f = w.lost(ctx, f, "commit")
		return w.real.CreateCommit(ctx, f, p, parent, date)
	}
	return strings.Repeat("a", 40), w.answer(ctx, f, "commit")
}
func (w *stopAtWriter) CreateBranch(ctx context.Context, f publication.WriteFence, p publication.TreePlan, sha string) error {
	if w.stopAt == "branch" {
		ctx, f = w.lost(ctx, f, "branch")
		return w.real.CreateBranch(ctx, f, p, sha)
	}
	return w.answer(ctx, f, "branch")
}
func (w *stopAtWriter) CreatePullRequest(ctx context.Context, f publication.WriteFence, p publication.TreePlan, source, sha, digest string) (publication.PublishedPullRequest, error) {
	ctx, f = w.lost(ctx, f, "pull-request")
	return w.real.CreatePullRequest(ctx, f, p, source, sha, digest)
}

// The controller names the stage and the writer's bounded class of a stopped
// forge write (publicationflow.DiagnosticStage), for each of the four
// effects, through the real controller, journal and writer. The stop leaves
// the effect uncertain, so publication is quarantined.
func TestPublicationControllerReportsTheWriterStopClass(t *testing.T) {
	for _, stage := range []string{"tree", "commit", "branch", "pull-request"} {
		t.Run(stage, func(t *testing.T) {
			f := execution.NewQueuedPublicationTestFixture(t)
			ctx := context.Background()
			real, e := publication.NewWriter(forge.Credential{Version: 1, Mode: "gh-cli", Host: "github.com", Repository: f.Policy.Repository, ActorID: 1, ActorLogin: "fixture", Token: strings.Repeat("x", 40)})
			if e != nil {
				t.Fatal("writer", e)
			}
			writer := &stopAtWriter{stopAt: stage, real: real}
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
			if state != "publication-stopped" || !errors.As(e, &stopped) || stopped.Stage != stage || stopped.Class != publication.StopTransport {
				t.Fatal("stop", state, e)
			}
			if got := publicationflow.DiagnosticStage(e); got != stage+"-transport" {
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
