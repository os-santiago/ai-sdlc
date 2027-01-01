package checkretry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
)

const fixtureRepository = "os-santiago/homedir"

func fixtureExpected() mergegate.Expected {
	return mergegate.Expected{Repository: fixtureRepository, PullRequest: 42, HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), TreeSHA: strings.Repeat("c", 40), Branch: "ai-sdlc/issue-3-" + strings.Repeat("d", 32)}
}

type forgeFixture struct {
	logs        map[int64]string // job ID -> fixture log file
	jobStatus   int
	jobBody     string // body of a refused job read
	jobHeaders  map[string]string
	rerunStatus int
	rerunBody   string // body of a refused re-run
	attempt     int64  // run_attempt of the jobs and runs (default 1)
	runStatus   string // status of the workflow runs (default completed)
	checkRun    int    // status of the check run probe (default 200)
	redirect    string // overrides the log redirect target
	calls       []string
	reruns      []string
	auth        []string // Authorization header of each log download
}

// serve starts the API and the log host. The log host is the only other
// host the client may reach.
func (f *forgeFixture) serve(t *testing.T) *Client {
	t.Helper()
	resetScans()
	t.Cleanup(resetScans)
	logs := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		raw, err := os.ReadFile("testdata/" + strings.TrimPrefix(r.URL.Path, "/"))
		if err != nil {
			w.WriteHeader(404)
			return
		}
		w.Write(raw)
	}))
	t.Cleanup(logs.Close)
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer "+strings.Repeat("x", 40) {
			t.Error("unauthenticated API call")
		}
		prefix := "/repos/" + fixtureRepository
		switch {
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, prefix+"/actions/runs/") && strings.HasSuffix(r.URL.Path, "/rerun-failed-jobs"):
			f.reruns = append(f.reruns, r.URL.Path)
			status := f.rerunStatus
			if status == 0 {
				status = 201
			}
			w.WriteHeader(status)
			if f.rerunBody != "" {
				w.Write([]byte(f.rerunBody))
				return
			}
			w.Write([]byte("{}"))
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/logs"):
			id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix+"/actions/jobs/"), "/logs"), 10, 64)
			target := logs.URL + "/" + f.logs[id]
			if f.redirect != "" {
				target = f.redirect
			}
			w.Header().Set("Location", target)
			w.WriteHeader(302)
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, prefix+"/actions/jobs/"):
			if f.jobStatus != 0 {
				for k, v := range f.jobHeaders {
					w.Header().Set(k, v)
				}
				w.WriteHeader(f.jobStatus)
				w.Write([]byte(f.jobBody))
				return
			}
			id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, prefix+"/actions/jobs/"), 10, 64)
			json.NewEncoder(w).Encode(map[string]any{"id": id, "run_id": 900 + id%2, "run_attempt": f.runAttempt(), "head_sha": strings.Repeat("a", 40), "status": "completed", "conclusion": "failure",
				"check_run_url": "https://api.github.com/repos/" + fixtureRepository + "/check-runs/" + strconv.FormatInt(id, 10), "name": "build", "steps": []any{}})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, prefix+"/actions/runs/"):
			id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, prefix+"/actions/runs/"), 10, 64)
			status := f.runStatus
			if status == "" {
				status = "completed"
			}
			json.NewEncoder(w).Encode(map[string]any{"id": id, "head_sha": strings.Repeat("a", 40), "status": status, "run_attempt": f.runAttempt()})
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, prefix+"/check-runs/"):
			if f.checkRun != 0 {
				w.WriteHeader(f.checkRun)
				return
			}
			id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, prefix+"/check-runs/"), 10, 64)
			json.NewEncoder(w).Encode(map[string]any{"id": id, "app": map[string]any{"id": ActionsAppID}})
		default:
			t.Error("unexpected call", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(api.Close)
	c, err := New(forge.Credential{Version: 1, Mode: "gh-cli", Host: "github.com", Repository: fixtureRepository, ActorID: 42, ActorLogin: "fixture", Token: strings.Repeat("x", 40)})
	if err != nil {
		t.Fatal(err)
	}
	c.base = api.URL
	roots := api.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	c.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots
	c.download.Transport.(*http.Transport).TLSClientConfig.RootCAs = logs.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	c.logHosts = []string{".0.0.1"}
	return c
}

func resetScans() {
	scans.Lock()
	scans.byJob = map[string]scanned{}
	scans.Unlock()
}

func (f *forgeFixture) runAttempt() int64 {
	if f.attempt == 0 {
		return 1
	}
	return f.attempt
}

func runs(ids ...int64) []mergegate.FailedRun {
	out := []mergegate.FailedRun{}
	for i, id := range ids {
		out = append(out, mergegate.FailedRun{Context: "build-" + strconv.Itoa(i), AppID: ActionsAppID, ID: id, CompletedAt: time.Date(2026, 12, 16, 18, 4, i, 0, time.UTC)})
	}
	return out
}

// The 429 fixture is an infrastructure failure: the job and its log are
// read, the log download carries no credential, and the re-run names the
// job's workflow run.
func TestClassifyRateLimitAndRerun(t *testing.T) {
	f := &forgeFixture{logs: map[int64]string{7: "ryuk-429.log"}}
	c := f.serve(t)
	got, err := c.Classify(context.Background(), fixtureExpected(), runs(7))
	if err != nil || got.Signature != "registry-rate-limit" || !got.RunsCompleted || len(got.Runs) != 1 || got.Runs[0] != (mergegate.RunAttempt{RunID: 901, Attempt: 1}) || !got.CompletedAt.Equal(time.Date(2026, 12, 16, 18, 4, 0, 0, time.UTC)) {
		t.Fatal(got, err)
	}
	for _, a := range f.auth {
		if a != "" {
			t.Fatal("credential sent to the log host")
		}
	}
	if err := c.Rerun(context.Background(), got); err != nil || len(f.reruns) != 1 || f.reruns[0] != "/repos/"+fixtureRepository+"/actions/runs/901/rerun-failed-jobs" {
		t.Fatal(f.reruns, err)
	}
}

// A test failure has no signature, and is never re-run.
func TestClassifyTestFailureIsNotInfrastructure(t *testing.T) {
	f := &forgeFixture{logs: map[int64]string{7: "test-failure.log"}}
	c := f.serve(t)
	got, err := c.Classify(context.Background(), fixtureExpected(), runs(7))
	if err != nil || got.Infrastructure() || got.Cause != CauseNoSignature {
		t.Fatal(got, err)
	}
	if c.Rerun(context.Background(), got) == nil || len(f.reruns) != 0 {
		t.Fatal("re-ran a candidate failure")
	}
}

// Every failed required run must fail on infrastructure: one test failure
// among them keeps the refusal.
func TestClassifyNeedsEveryRun(t *testing.T) {
	f := &forgeFixture{logs: map[int64]string{7: "ryuk-429.log", 8: "test-failure.log"}}
	c := f.serve(t)
	if got, err := c.Classify(context.Background(), fixtureExpected(), runs(7, 8)); err != nil || got.Infrastructure() {
		t.Fatal(got, err)
	}
	f.logs[8] = "artifact-transfer.log"
	resetScans() // a fixture job's log changed: not a GitHub job
	got, err := c.Classify(context.Background(), fixtureExpected(), runs(7, 8))
	if err != nil || got.Signature != "registry-rate-limit" || len(got.Runs) != 2 {
		t.Fatal(got, err)
	}
}

// A check of another app, or too many failed checks, is not classified and
// nothing is read.
func TestClassifyRefusesOtherAppsAndTooMany(t *testing.T) {
	f := &forgeFixture{logs: map[int64]string{}}
	c := f.serve(t)
	other := runs(7)
	other[0].AppID = 1
	if got, err := c.Classify(context.Background(), fixtureExpected(), other); err != nil || got.Cause != CauseNotActions {
		t.Fatal(got, err)
	}
	if got, err := c.Classify(context.Background(), fixtureExpected(), runs(1, 2, 3, 4, 5)); err != nil || got.Cause != CauseTooMany {
		t.Fatal(got, err)
	}
	if len(f.calls) != 0 {
		t.Fatal(f.calls)
	}
}

// A refused read or re-run is ErrPermission (the caller degrades to the
// refusal of today with a diagnostic); a redirect to an unknown host is
// never followed.
func TestPermissionAndRedirectRefusals(t *testing.T) {
	f := &forgeFixture{logs: map[int64]string{7: "ryuk-429.log"}, jobStatus: 403, jobBody: `{"message":"Resource not accessible by integration"}`}
	c := f.serve(t)
	if _, err := c.Classify(context.Background(), fixtureExpected(), runs(7)); !errors.Is(err, ErrPermission) {
		t.Fatal(err)
	}
	f.jobStatus = 0
	f.redirect = "https://example.com/ryuk-429.log"
	if _, err := c.Classify(context.Background(), fixtureExpected(), runs(7)); !errors.Is(err, ErrUnavailable) || len(f.auth) != 0 {
		t.Fatal(err)
	}
	f.redirect = ""
	got, err := c.Classify(context.Background(), fixtureExpected(), runs(7))
	if err != nil || !got.Infrastructure() {
		t.Fatal(got, err)
	}
	f.rerunStatus, f.rerunBody = 403, `{"message":"Resource not accessible by integration"}`
	if err := c.Rerun(context.Background(), got); !errors.Is(err, ErrPermission) {
		t.Fatal(err)
	}
	f.rerunStatus = 500
	if err := c.Rerun(context.Background(), got); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

// A job on another head, or not the check run, is refused.
func TestClassifyRefusesForeignJob(t *testing.T) {
	f := &forgeFixture{logs: map[int64]string{7: "ryuk-429.log"}}
	c := f.serve(t)
	moved := fixtureExpected()
	moved.HeadSHA = strings.Repeat("e", 40)
	if _, err := c.Classify(context.Background(), moved, runs(7)); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

// M2: a workflow run with a job still in progress is classified with
// RunsCompleted false and is never re-run (GitHub refuses rerun-failed-jobs
// of a run that has not completed); a 403 or 409 of the re-run that names no
// permission or rate limit is ErrRefused, not a permission diagnostic, a
// 403 of a run that cannot be re-run is ErrNotRetryable, and a
// rate-limited 403 or 429 is ErrRateLimited.
func TestRunNotCompletedAndRefusalCauses(t *testing.T) {
	f := &forgeFixture{logs: map[int64]string{7: "ryuk-429.log"}, runStatus: "in_progress"}
	c := f.serve(t)
	got, err := c.Classify(context.Background(), fixtureExpected(), runs(7))
	if err != nil || !got.Infrastructure() || got.RunsCompleted {
		t.Fatal(got, err)
	}
	if err := c.Rerun(context.Background(), got); !errors.Is(err, ErrUnavailable) || len(f.reruns) != 0 {
		t.Fatal("re-ran a workflow run in progress", err)
	}
	f.runStatus = ""
	if got, err = c.Classify(context.Background(), fixtureExpected(), runs(7)); err != nil || !got.RunsCompleted {
		t.Fatal(got, err)
	}
	for _, refused := range []struct {
		status int
		body   string
		want   error
	}{
		{403, `{"message":"This workflow run is not completed"}`, ErrRefused},
		{409, `{"message":"conflict"}`, ErrRefused},
		// Issue #1502: CodeQL default setup (a dynamic run) cannot be
		// re-run through the API; waiting never changes that.
		{403, `{"message":"This workflow run cannot be retried"}`, ErrNotRetryable},
		{403, `{"message":"This workflow run cannot be retried","documentation_url":"https://docs.github.com/rest/actions/workflow-runs#re-run-failed-jobs-from-a-workflow-run"}`, ErrNotRetryable},
		{403, `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`, ErrRateLimited},
		{429, `{}`, ErrRateLimited},
		{403, `{"message":"Must have admin rights to Repository."}`, ErrPermission},
		{401, `{"message":"Bad credentials"}`, ErrPermission},
		{422, `{}`, ErrUnavailable},
	} {
		f.rerunStatus, f.rerunBody = refused.status, refused.body
		if err := c.Rerun(context.Background(), got); !errors.Is(err, refused.want) {
			t.Errorf("%d %s: %v, want %v", refused.status, refused.body, err, refused.want)
		}
	}
	// The primary rate limit of a read: 403 with an exhausted remaining
	// count is no permission diagnostic.
	resetScans()
	f.jobStatus, f.jobBody, f.jobHeaders = 403, `{"message":"API rate limit exceeded"}`, map[string]string{"X-RateLimit-Remaining": "0"}
	if _, err := c.Classify(context.Background(), fixtureExpected(), runs(7)); !errors.Is(err, ErrRateLimited) {
		t.Fatal(err)
	}
	f.jobBody, f.jobHeaders = `{}`, map[string]string{"Retry-After": "60"}
	if _, err := c.Classify(context.Background(), fixtureExpected(), runs(7)); !errors.Is(err, ErrRateLimited) {
		t.Fatal(err)
	}
}

// L3: a 404 of the job read on a private repository is the missing Actions
// read permission when the job's check run is readable and reported by
// GitHub Actions; with no such check run the job is missing.
func TestHiddenJobIsPermission(t *testing.T) {
	f := &forgeFixture{logs: map[int64]string{7: "ryuk-429.log"}, jobStatus: 404, jobBody: `{"message":"Not Found"}`}
	c := f.serve(t)
	if _, err := c.Classify(context.Background(), fixtureExpected(), runs(7)); !errors.Is(err, ErrPermission) {
		t.Fatal(err)
	}
	f.checkRun = 404
	if _, err := c.Classify(context.Background(), fixtureExpected(), runs(7)); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
}

// The re-run's own failure is told from the run that was re-run by GitHub's
// run attempt, not by a clock.
func TestClassificationAfterRecordedAttempt(t *testing.T) {
	recorded := []mergegate.RunAttempt{{RunID: 901, Attempt: 1}}
	for _, c := range []struct {
		runs []mergegate.RunAttempt
		want bool
	}{
		{[]mergegate.RunAttempt{{RunID: 901, Attempt: 1}}, false},
		{[]mergegate.RunAttempt{{RunID: 901, Attempt: 2}}, true},
		{[]mergegate.RunAttempt{{RunID: 901, Attempt: 2}, {RunID: 900, Attempt: 1}}, true},
		{[]mergegate.RunAttempt{{RunID: 901, Attempt: 2}, {RunID: 901, Attempt: 1}}, false},
		{[]mergegate.RunAttempt{}, false},
	} {
		if got := (Classification{Runs: c.runs}).After(recorded); got != c.want {
			t.Errorf("%v: %v, want %v", c.runs, got, c.want)
		}
	}
}

// A completed failed job and its log are read once: while the controller
// waits, a later classification reads only the workflow runs, whose current
// attempt and status it reports.
func TestClassifyCachesCompletedJobs(t *testing.T) {
	f := &forgeFixture{logs: map[int64]string{7: "ryuk-429.log"}, runStatus: "in_progress"}
	c := f.serve(t)
	if _, err := c.Classify(context.Background(), fixtureExpected(), runs(7)); err != nil {
		t.Fatal(err)
	}
	f.calls, f.runStatus, f.attempt = nil, "", 2
	got, err := c.Classify(context.Background(), fixtureExpected(), runs(7))
	if err != nil || !got.RunsCompleted || len(f.calls) != 1 || f.calls[0] != "GET /repos/"+fixtureRepository+"/actions/runs/901" {
		t.Fatal(got, err, f.calls)
	}
	advanced := []mergegate.RunAttempt{{RunID: 901, Attempt: 1}}
	current := mergegate.RunAttempt{RunID: 901, Attempt: 2}
	if len(got.NotAdvanced(advanced)) != 0 || !slices.Equal(got.NotAdvanced([]mergegate.RunAttempt{current}), []mergegate.RunAttempt{current}) || len(got.NotAdvanced([]mergegate.RunAttempt{{RunID: 5, Attempt: 1}})) != 0 {
		t.Fatal("not advanced", got.Current)
	}
}

// Progress is judged per workflow run (issue #1589 review): of two recorded
// runs, one whose re-run was accepted (a newer attempt, or no longer failed
// at all) is never pending again, while the other, whose re-run the forge
// refused, stays pending on its recorded attempt.
func TestNotAdvancedIsPerWorkflowRun(t *testing.T) {
	a, b := mergegate.RunAttempt{RunID: 901, Attempt: 1}, mergegate.RunAttempt{RunID: 902, Attempt: 1}
	recorded := []mergegate.RunAttempt{a, b}
	for name, c := range map[string]struct {
		current []mergegate.RunAttempt
		want    []mergegate.RunAttempt
	}{
		"none sent":           {[]mergegate.RunAttempt{a, b}, recorded},
		"first accepted":      {[]mergegate.RunAttempt{{RunID: 901, Attempt: 2}, b}, []mergegate.RunAttempt{b}},
		"first passed":        {[]mergegate.RunAttempt{b}, []mergegate.RunAttempt{b}},
		"both accepted":       {[]mergegate.RunAttempt{{RunID: 901, Attempt: 2}, {RunID: 902, Attempt: 2}}, []mergegate.RunAttempt{}},
		"nothing failing now": {[]mergegate.RunAttempt{}, []mergegate.RunAttempt{}},
	} {
		if got := (Classification{Current: c.current}).NotAdvanced(recorded); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	if got := (Classification{Current: []mergegate.RunAttempt{a}}).NotAdvanced(nil); len(got) != 0 {
		t.Error("nothing recorded is pending", got)
	}
}

// A classification that fails still names when the failed runs completed,
// so the controller can wait out a transient error within its window.
func TestClassifyErrorKeepsCompletion(t *testing.T) {
	f := &forgeFixture{logs: map[int64]string{7: "ryuk-429.log"}, jobStatus: 502}
	c := f.serve(t)
	got, err := c.Classify(context.Background(), fixtureExpected(), runs(7))
	if !errors.Is(err, ErrUnavailable) || !got.CompletedAt.Equal(time.Date(2026, 12, 16, 18, 4, 0, 0, time.UTC)) || got.Infrastructure() {
		t.Fatal(got, err)
	}
}
