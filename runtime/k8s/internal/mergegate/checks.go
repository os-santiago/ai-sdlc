package mergegate

import "context"

// concludedFailure is the set of check run conclusions that end a required
// check as failed: the run completed and the forge will not turn it into a
// pass without a new run. "stale" (the forge gave up on a run that never
// completed), "neutral" and "skipped" are not failures: a required check with
// one of them is not a pass for this gate either, so it keeps waiting as
// before.
var concludedFailure = map[string]bool{"failure": true, "cancelled": true, "timed_out": true, "action_required": true}

// checkState is one bounded observation of the head's checks. Ready: every
// required check passed and nothing else is pending or failed. Failed: a
// required check, from its required app, concluded as failed
// (concludedFailure) and no run of that name on the head is still pending, so
// a re-run that is queued or in progress again counts as pending.
type checkState struct {
	Ready, Failed bool
}

type checkRun struct {
	ID                       int64
	Name, Status, Conclusion string
	HeadSHA                  string `json:"head_sha"`
	App                      struct{ ID int64 }
}

func (c *Client) checks(ctx context.Context, head string, required []RequiredCheck) (checkState, string, error) {
	var runs struct {
		Total *int       `json:"total_count"`
		Runs  []checkRun `json:"check_runs"`
	}
	if c.read(ctx, c.repoPath("/commits/"+head+"/check-runs?filter=latest&per_page=100"), nil, &runs) != nil || runs.Total == nil || *runs.Total < 0 || *runs.Total > 100 || len(runs.Runs) != *runs.Total || runs.Runs == nil {
		return checkState{}, "", ErrGate
	}
	ready, failed := true, false
	names := map[string][]checkRun{}
	ids := map[int64]bool{}
	for _, r := range runs.Runs {
		if r.ID <= 0 || r.Name == "" || len(r.Name) > 256 || r.HeadSHA != head || r.App.ID <= 0 || ids[r.ID] {
			return checkState{}, "", ErrGate
		}
		if existing := names[r.Name]; len(existing) > 0 && existing[0].App.ID != r.App.ID {
			return checkState{}, "", ErrGate
		}
		names[r.Name] = append(names[r.Name], r)
		ids[r.ID] = true
		if r.Status != "completed" || (r.Conclusion != "success" && r.Conclusion != "neutral" && r.Conclusion != "skipped") {
			ready = false
		}
	}
	for _, expected := range required {
		group := names[expected.Context]
		if len(group) == 0 {
			ready = false
		}
		pending, concluded := false, false
		for _, r := range group {
			if r.App.ID != expected.AppID || r.Status != "completed" || r.Conclusion != "success" {
				ready = false
			}
			switch {
			case r.App.ID != expected.AppID:
				// A run from another app is not the required check.
			case r.Status != "completed":
				pending = true
			case concludedFailure[r.Conclusion]:
				concluded = true
			}
		}
		if concluded && !pending {
			failed = true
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
		return checkState{}, "", ErrGate
	}
	contexts := map[string]bool{}
	for _, s := range statuses.Statuses {
		if s.ID <= 0 || s.Context == "" || len(s.Context) > 256 || contexts[s.Context] {
			return checkState{}, "", ErrGate
		}
		contexts[s.Context] = true
		if s.State != "success" {
			ready = false
		}
	}
	if len(statuses.Statuses) > 0 && statuses.State != "success" {
		ready = false
	}
	return checkState{Ready: ready, Failed: failed}, digest(struct {
		Runs     []checkRun
		Statuses any
	}{runs.Runs, statuses}), nil
}
