package checkretry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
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
	rerunStatus int
	redirect    string // overrides the log redirect target
	calls       []string
	reruns      []string
	auth        []string // Authorization header of each log download
}

// serve starts the API and the log host. The log host is the only other
// host the client may reach.
func (f *forgeFixture) serve(t *testing.T) *Client {
	t.Helper()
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
				w.WriteHeader(f.jobStatus)
				return
			}
			id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, prefix+"/actions/jobs/"), 10, 64)
			json.NewEncoder(w).Encode(map[string]any{"id": id, "run_id": 900 + id%2, "head_sha": strings.Repeat("a", 40), "status": "completed", "conclusion": "failure",
				"check_run_url": "https://api.github.com/repos/" + fixtureRepository + "/check-runs/" + strconv.FormatInt(id, 10), "name": "build", "steps": []any{}})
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
	if err != nil || got.Signature != "registry-rate-limit" || len(got.WorkflowRuns) != 1 || got.WorkflowRuns[0] != 901 || !got.CompletedAt.Equal(time.Date(2026, 12, 16, 18, 4, 0, 0, time.UTC)) {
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
	got, err := c.Classify(context.Background(), fixtureExpected(), runs(7, 8))
	if err != nil || got.Signature != "registry-rate-limit" || len(got.WorkflowRuns) != 2 {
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
	f := &forgeFixture{logs: map[int64]string{7: "ryuk-429.log"}, jobStatus: 403}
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
	f.rerunStatus = 403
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
