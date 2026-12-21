package mergegate

import (
	"context"
	"strconv"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailure"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// failedRun is one check run's structured output, as the forge reports it
// (GET /repos/{owner}/{repo}/check-runs/{id}). Only these fields are read;
// a job log is never requested.
type failedRun struct {
	ID         int64
	Name       string
	Status     string
	Conclusion string
	HeadSHA    string `json:"head_sha"`
	App        struct{ ID int64 }
	Output     struct {
		Summary          *string `json:"summary"`
		AnnotationsCount *int    `json:"annotations_count"`
	}
}

type annotation struct {
	Path      string `json:"path"`
	StartLine *int   `json:"start_line"`
	Level     string `json:"annotation_level"`
	Title     *string
	Message   *string
}

// FailedChecks reads the structured evidence of the required checks that
// failed for good on the expected head, for CI-failure repair
// (docs/operations/ci-failure-repair.md): for each required check of the
// reviewed policy whose runs the gate judges failed (requiredFailed, in
// policy order), the newest failed run's conclusion and, for the first
// cifailure.MaxChecks, its output summary and its annotations (path, start line,
// level, title and message; one page of at most
// cifailure.MaxAnnotationsRead, none when the run has more). It reads only
// documented check-run fields, never a job log, with the merge gate's
// read-only client and permissions (checks: read). The pull request must be
// open at the expected head before and after the read; any other shape, an
// unavailable read, or no failed required check, is refused.
func (c *Client) FailedChecks(ctx context.Context, e Expected, p Policy) ([]cifailure.RawCheck, error) {
	if c == nil || c.http == nil || !project.Supported(c.repository) || p.Repository != c.repository || e.Repository != c.repository || !workspacebundle.ValidSourceSHA(e.HeadSHA) || !p.valid() {
		return nil, ErrGate
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	failed, _, err := c.failedRequired(ctx, e, p, false)
	if err != nil {
		return nil, ErrGate
	}
	out := []cifailure.RawCheck{}
	for _, f := range failed {
		if len(out) >= cifailure.MaxChecks {
			// Beyond the detail bound: named with its conclusion only, so
			// the evidence reports the drop (cifailure.Build truncates it)
			// without another read.
			out = append(out, cifailure.RawCheck{Name: f.required.Context, Conclusion: f.newest.Conclusion, Annotations: []cifailure.RawAnnotation{}})
			continue
		}
		check, err := c.failedRun(ctx, e, f.required, f.newest)
		if err != nil {
			return nil, ErrGate
		}
		out = append(out, check)
	}
	if c.Current(ctx, e) != nil || ctx.Err() != nil {
		return nil, ErrGate
	}
	return out, nil
}

// FailedRun names the newest run of one required check that failed for
// good on the expected head: the check's context and app, the run's ID (for
// GitHub Actions also the job's ID) and its completion time.
type FailedRun struct {
	Context     string
	AppID       int64
	ID          int64
	CompletedAt time.Time
}

// FailedRuns lists, in policy order, the newest run of every required check
// of the reviewed policy that failed for good on the expected head
// (requiredFailed), for the infrastructure re-run classification
// (internal/checkretry, issue #1358), with the checks digest of the one
// snapshot they were taken from (Observation.ChecksSHA256): a caller binds
// the classification to the observation it decides on by that digest, so a
// failed run replaced while the logs were read is never decided on with an
// earlier observation. Like FailedChecks it reads only the pull request, the
// native policy and the head's checks, with the gate's read-only client;
// the pull request must be open at the expected head before and after. No
// failed required check, or any other shape, is refused.
func (c *Client) FailedRuns(ctx context.Context, e Expected, p Policy) ([]FailedRun, string, error) {
	if c == nil || c.http == nil || !project.Supported(c.repository) || p.Repository != c.repository || e.Repository != c.repository || !workspacebundle.ValidSourceSHA(e.HeadSHA) || !p.valid() {
		return nil, "", ErrGate
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	failed, digest, err := c.failedRequired(ctx, e, p, true)
	if err != nil {
		return nil, "", ErrGate
	}
	out := []FailedRun{}
	for _, f := range failed {
		at, err := time.Parse(time.RFC3339, f.newest.CompletedAt)
		if err != nil {
			return nil, "", ErrGate
		}
		out = append(out, FailedRun{Context: f.required.Context, AppID: f.required.AppID, ID: f.newest.ID, CompletedAt: at.UTC()})
	}
	if c.Current(ctx, e) != nil || ctx.Err() != nil {
		return nil, "", ErrGate
	}
	return out, digest, nil
}

type failedRequiredRun struct {
	required RequiredCheck
	newest   checkRun
}

// failedRequired returns, in policy order, each required check that failed
// for good with its newest run. With statuses set it judges one snapshot of
// the head's checks (snapshot: the check runs and the commit statuses) and
// returns its digest, which FailedRuns binds to; otherwise it reads only the
// check runs (FailedChecks). The pull request must be open at the expected
// head first; none failed is refused.
func (c *Client) failedRequired(ctx context.Context, e Expected, p Policy, statuses bool) ([]failedRequiredRun, string, error) {
	if c.Current(ctx, e) != nil {
		return nil, "", ErrGate
	}
	_, required, _, err := c.nativePolicy(ctx, p)
	if err != nil {
		return nil, "", ErrGate
	}
	var names map[string][]checkRun
	digest := ""
	if statuses {
		s, err := c.snapshot(ctx, e.HeadSHA, required)
		if err != nil || !s.state.Failed {
			return nil, "", ErrGate
		}
		names, digest = s.names, s.digest
	} else if _, names, err = c.headRuns(ctx, e.HeadSHA); err != nil {
		return nil, "", ErrGate
	}
	out := []failedRequiredRun{}
	for _, expected := range required {
		group := names[expected.Context]
		if len(group) == 0 || group[0].App.ID != expected.AppID || !requiredFailed(group) {
			continue
		}
		out = append(out, failedRequiredRun{required: expected, newest: newestRun(group)})
	}
	if len(out) == 0 {
		return nil, "", ErrGate
	}
	return out, digest, nil
}

// FailedNonRequiredRuns lists, sorted by check name, the newest run of
// every check that is not required and failed for good on the expected
// head (the gate's Observation.NonRequiredCheckFailed, issue #1502), for the
// infrastructure classification of a strictChecks wait, with the checks
// digest of the one snapshot they were taken from, as FailedRuns does. The
// runs, the judgement and the digest all come from that one read of the
// check runs and commit statuses: it is refused unless that snapshot is in
// the state the gate reports as NonRequiredCheckFailed (every required check
// passed, every commit status passed and every other check passed or failed
// for good). FailedRun.Context is then the check's name and AppID its app.
func (c *Client) FailedNonRequiredRuns(ctx context.Context, e Expected, p Policy) ([]FailedRun, string, error) {
	if c == nil || c.http == nil || !project.Supported(c.repository) || p.Repository != c.repository || e.Repository != c.repository || !workspacebundle.ValidSourceSHA(e.HeadSHA) || !p.valid() {
		return nil, "", ErrGate
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if c.Current(ctx, e) != nil {
		return nil, "", ErrGate
	}
	_, required, _, err := c.nativePolicy(ctx, p)
	if err != nil {
		return nil, "", ErrGate
	}
	s, err := c.snapshot(ctx, e.HeadSHA, required)
	if err != nil || !s.state.NonRequiredFailed {
		return nil, "", ErrGate
	}
	failed, ok := nonRequiredFailed(s.names, required)
	if !ok {
		return nil, "", ErrGate
	}
	out := []FailedRun{}
	for _, name := range failed {
		newest := newestRun(s.names[name])
		at, err := time.Parse(time.RFC3339, newest.CompletedAt)
		if err != nil {
			return nil, "", ErrGate
		}
		out = append(out, FailedRun{Context: name, AppID: newest.App.ID, ID: newest.ID, CompletedAt: at.UTC()})
	}
	if c.Current(ctx, e) != nil || ctx.Err() != nil {
		return nil, "", ErrGate
	}
	return out, s.digest, nil
}

// newestRun is the run requiredFailed judged: the newest by completion time,
// then ID.
func newestRun(group []checkRun) checkRun {
	var newest checkRun
	var newestAt time.Time
	for _, r := range group {
		at, _ := time.Parse(time.RFC3339, r.CompletedAt)
		if newest.ID == 0 || at.After(newestAt) || (at.Equal(newestAt) && r.ID > newest.ID) {
			newest, newestAt = r, at
		}
	}
	return newest
}

// failedRun reads one failed run's output and annotations.
func (c *Client) failedRun(ctx context.Context, e Expected, expected RequiredCheck, listed checkRun) (cifailure.RawCheck, error) {
	id := strconv.FormatInt(listed.ID, 10)
	var run failedRun
	if c.read(ctx, c.repoPath("/check-runs/"+id), nil, &run) != nil || run.ID != listed.ID || run.Name != expected.Context || run.HeadSHA != e.HeadSHA || run.App.ID != expected.AppID ||
		run.Status != "completed" || run.Conclusion != listed.Conclusion || run.Output.AnnotationsCount == nil || *run.Output.AnnotationsCount < 0 {
		return cifailure.RawCheck{}, ErrGate
	}
	check := cifailure.RawCheck{Name: expected.Context, Conclusion: run.Conclusion, Total: *run.Output.AnnotationsCount, Annotations: []cifailure.RawAnnotation{}}
	if run.Output.Summary != nil {
		check.Summary = *run.Output.Summary
	}
	// More annotations than one page: none is read (a second page would
	// need pagination, which every read refuses); the evidence reports the
	// drop.
	if check.Total == 0 || check.Total > cifailure.MaxAnnotationsRead {
		return check, nil
	}
	var annotations []annotation
	if c.read(ctx, c.repoPath("/check-runs/"+id+"/annotations?per_page="+strconv.Itoa(cifailure.MaxAnnotationsRead)), nil, &annotations) != nil || annotations == nil || len(annotations) > check.Total {
		return cifailure.RawCheck{}, ErrGate
	}
	for _, a := range annotations {
		raw := cifailure.RawAnnotation{Path: a.Path, Level: a.Level}
		if a.StartLine != nil {
			raw.StartLine = *a.StartLine
		}
		if a.Title != nil {
			raw.Title = *a.Title
		}
		if a.Message != nil {
			raw.Message = *a.Message
		}
		check.Annotations = append(check.Annotations, raw)
	}
	return check, nil
}
