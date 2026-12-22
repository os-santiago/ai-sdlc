package mergegate

import (
	"context"
	"sort"
	"time"
)

// concludedFailure is the set of check run conclusions that end a required
// check as failed: the run completed and the forge will not turn it into a
// pass without a new run. "cancelled" is not one: a concurrency group's
// cancel-in-progress, or a re-trigger on the same commit, can show only the
// cancelled run before its replacement exists, so it keeps waiting. "stale"
// (the forge gave up on a run that never completed), "neutral" and
// "skipped" are not failures either: a required check with one of them is
// not a pass for this gate, so it keeps waiting as before.
var concludedFailure = map[string]bool{"failure": true, "timed_out": true, "action_required": true, "startup_failure": true}

// checkState is one bounded observation of the head's checks. Ready: every
// required check passed and nothing else is pending or failed. Failed: a
// required check failed for good (requiredFailed). NonRequiredFailed: the
// head is held only by checks that are not required and failed for good
// (nonRequiredFailed), and every commit status passed (issue #1502).
//
// FailedAt is set with Failed or NonRequiredFailed: the newest completion
// time of the runs that make the head fail for good (the failed required
// checks, or the failed checks that are not required), so a caller's
// windows come from the same validated read as the flag.
type checkState struct {
	Ready, Failed, NonRequiredFailed bool
	FailedAt                         time.Time
}

// nonRequiredFailed reports whether the head's check runs are held only by
// checks that are not required and failed for good, and names them sorted:
// every required check has runs only from its required app, all completed
// and successful; every other check name either passed (each run completed
// success, neutral or skipped) or failed for good (requiredFailed: nothing
// pending, nothing succeeded, the newest run concluded as a failure); at
// least one failed for good. A check still pending, one with a pass and a
// failure, or a cancelled or stale newest run is none of these, so the gate
// keeps waiting on it as before.
func nonRequiredFailed(names map[string][]checkRun, required []RequiredCheck) ([]string, bool) {
	isRequired := map[string]bool{}
	for _, expected := range required {
		isRequired[expected.Context] = true
		group := names[expected.Context]
		if len(group) == 0 {
			return nil, false
		}
		for _, r := range group {
			if r.App.ID != expected.AppID || r.Status != "completed" || r.Conclusion != "success" {
				return nil, false
			}
		}
	}
	failed := []string{}
	for name, group := range names {
		if isRequired[name] {
			continue
		}
		passed := true
		for _, r := range group {
			if r.Status != "completed" || (r.Conclusion != "success" && r.Conclusion != "neutral" && r.Conclusion != "skipped") {
				passed = false
			}
		}
		switch {
		case passed:
		case requiredFailed(group):
			failed = append(failed, name)
		default:
			return nil, false
		}
	}
	sort.Strings(failed)
	return failed, len(failed) > 0
}

// requiredFailed judges the runs of one required check name from its
// required app. The forge's latest filter keeps one run per check suite, so
// two workflows with the same job name, or one workflow fired by two
// events, both appear. The check failed for good only when no run is pending
// (a queued or in-progress re-run keeps the wait), none succeeded, and the
// newest run (by completion time, then ID) concluded as a failure
// (concludedFailure). A run without a readable completion time makes the
// judgement unknown, so it keeps waiting.
func requiredFailed(group []checkRun) bool {
	var newest checkRun
	var newestAt time.Time
	for _, r := range group {
		if r.Status != "completed" || r.Conclusion == "success" {
			return false
		}
		at, e := time.Parse(time.RFC3339, r.CompletedAt)
		if e != nil {
			return false
		}
		if newest.ID == 0 || at.After(newestAt) || (at.Equal(newestAt) && r.ID > newest.ID) {
			newest, newestAt = r, at
		}
	}
	return newest.ID != 0 && concludedFailure[newest.Conclusion]
}

type checkRun struct {
	ID                       int64
	Name, Status, Conclusion string
	HeadSHA                  string `json:"head_sha"`
	CompletedAt              string `json:"completed_at"`
	App                      struct{ ID int64 }
}

// headSnapshot is one bounded read of the head's checks: the check runs
// grouped by name, the state the gate judges from them and the commit
// statuses, and the digest of exactly those reads (Observation.ChecksSHA256).
// Every decision taken from the runs (the gate's flags, the failed runs
// listed for classification, FailedAt) comes from the same snapshot, so a
// caller can bind it to an earlier observation by the digest alone.
type headSnapshot struct {
	names  map[string][]checkRun
	state  checkState
	digest string
}

func (c *Client) checks(ctx context.Context, head string, required []RequiredCheck) (checkState, string, error) {
	s, err := c.snapshot(ctx, head, required)
	if err != nil {
		return checkState{}, "", err
	}
	return s.state, s.digest, nil
}

// headRuns reads the head's check runs once and groups them by name. The
// shape is refused unless every run is on the head, run IDs are unique and
// every run of one name comes from one app.
func (c *Client) headRuns(ctx context.Context, head string) ([]checkRun, map[string][]checkRun, error) {
	var runs struct {
		Total *int       `json:"total_count"`
		Runs  []checkRun `json:"check_runs"`
	}
	if c.read(ctx, c.repoPath("/commits/"+head+"/check-runs?filter=latest&per_page=100"), nil, &runs) != nil || runs.Total == nil || *runs.Total < 0 || *runs.Total > 100 || len(runs.Runs) != *runs.Total || runs.Runs == nil {
		return nil, nil, ErrGate
	}
	names := map[string][]checkRun{}
	ids := map[int64]bool{}
	for _, r := range runs.Runs {
		if r.ID <= 0 || r.Name == "" || len(r.Name) > 256 || r.HeadSHA != head || r.App.ID <= 0 || ids[r.ID] {
			return nil, nil, ErrGate
		}
		if existing := names[r.Name]; len(existing) > 0 && existing[0].App.ID != r.App.ID {
			return nil, nil, ErrGate
		}
		names[r.Name] = append(names[r.Name], r)
		ids[r.ID] = true
	}
	return runs.Runs, names, nil
}

func (c *Client) snapshot(ctx context.Context, head string, required []RequiredCheck) (headSnapshot, error) {
	list, names, err := c.headRuns(ctx, head)
	if err != nil {
		return headSnapshot{}, ErrGate
	}
	ready, failed := true, false
	var failedAt time.Time
	for _, r := range list {
		if r.Status != "completed" || (r.Conclusion != "success" && r.Conclusion != "neutral" && r.Conclusion != "skipped") {
			ready = false
		}
	}
	for _, expected := range required {
		group := names[expected.Context]
		if len(group) == 0 {
			ready = false
		}
		for _, r := range group {
			if r.App.ID != expected.AppID || r.Status != "completed" || r.Conclusion != "success" {
				ready = false
			}
		}
		// A group from another app is not the required check (every run
		// of one name has the same app, checked above).
		if len(group) > 0 && group[0].App.ID == expected.AppID && requiredFailed(group) {
			failed = true
			failedAt = later(failedAt, newestCompletion(group))
		}
	}
	var statuses struct {
		SHA, State string
		Total      *int `json:"total_count"`
		Statuses   []struct {
			ID             int64
			Context, State string
		}
	}
	if c.read(ctx, c.repoPath("/commits/"+head+"/status?per_page=100"), nil, &statuses) != nil || statuses.SHA != head || statuses.Total == nil || *statuses.Total < 0 || *statuses.Total > 100 || len(statuses.Statuses) != *statuses.Total || statuses.Statuses == nil {
		return headSnapshot{}, ErrGate
	}
	contexts := map[string]bool{}
	for _, s := range statuses.Statuses {
		if s.ID <= 0 || s.Context == "" || len(s.Context) > 256 || contexts[s.Context] {
			return headSnapshot{}, ErrGate
		}
		contexts[s.Context] = true
		if s.State != "success" {
			ready = false
		}
	}
	statusesPassed := true
	for _, s := range statuses.Statuses {
		if s.State != "success" {
			statusesPassed = false
		}
	}
	if len(statuses.Statuses) > 0 && statuses.State != "success" {
		ready = false
		statusesPassed = false
	}
	state := checkState{Ready: ready, Failed: failed && !ready}
	if optional, held := nonRequiredFailed(names, required); held && statusesPassed && !failed && !ready {
		state.NonRequiredFailed = true
		for _, name := range optional {
			failedAt = later(failedAt, newestCompletion(names[name]))
		}
	}
	if state.Failed || state.NonRequiredFailed {
		state.FailedAt = failedAt
	}
	return headSnapshot{names: names, state: state, digest: digest(struct {
		Runs     []checkRun
		Statuses any
	}{list, statuses})}, nil
}

// newestCompletion is the completion time of the run requiredFailed judged
// (newestRun), in UTC; zero when it cannot be read.
func newestCompletion(group []checkRun) time.Time {
	at, err := time.Parse(time.RFC3339, newestRun(group).CompletedAt)
	if err != nil {
		return time.Time{}
	}
	return at.UTC()
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
