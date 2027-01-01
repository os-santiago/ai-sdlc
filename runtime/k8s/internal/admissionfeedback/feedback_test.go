package admissionfeedback

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

func allCodes() []string {
	var out []string
	for _, f := range fixes {
		out = append(out, string(f.code))
	}
	return out
}

// Every code renders its fix; the comment is bounded, opens with the marker,
// carries no issue text and is the same bytes for the same set in any order.
func TestBodyRendersOnlyFixedTemplates(t *testing.T) {
	// The closed set is larger than one journal row's bound (MaxCodes), so
	// it renders in two sets: every blocking code, then one blocking code
	// with every advisory code.
	var blocking, advisory []string
	for _, c := range allCodes() {
		switch {
		case c == string(Ineligible):
		case Advisory(c):
			advisory = append(advisory, c)
		default:
			blocking = append(blocking, c)
		}
	}
	if len(advisory) != 5 || len(blocking) > MaxCodes {
		t.Fatalf("blocking %v advisory %v", blocking, advisory)
	}
	for _, codes := range [][]string{blocking, append([]string{blocking[0]}, advisory...)} {
		renderAll(t, codes)
	}
	one, err := Body("needs-clarification", []string{string(AcceptanceCriteriaMissing)})
	if err != nil || !strings.Contains(one, "## Acceptance criteria") || strings.Contains(one, string(IssueTooShort)) || strings.Contains(one, "Also worth fixing") {
		t.Fatal(one, err)
	}
}

func renderAll(t *testing.T, codes []string) {
	t.Helper()
	for _, decision := range []string{"needs-clarification", "requires-decomposition", "rejected"} {
		// The longest surface list a NeedsSplit comment can carry.
		var surfaces []string
		for i := range MaxSurfaces {
			surfaces = append(surfaces, strings.Repeat(string(rune('a'+i)), 100)+"/"+strings.Repeat("s", 59))
		}
		body, err := BodyWithSurfaces(decision, codes, surfaces)
		if plain, _ := Body(decision, codes); slices.Contains(codes, string(NeedsSplit)) && len(plain)+len(surfaces)*200 < MaxBody && body == plain {
			t.Fatal("surfaces dropped below the bound")
		}
		if err != nil || len(body) > MaxBody || !strings.HasPrefix(body, Marker+"\n") || !strings.Contains(body, "`"+decision+"`") || !strings.Contains(body, DocsURL) {
			t.Fatal(decision, len(body), err)
		}
		for _, c := range codes {
			if !strings.Contains(body, "- `"+c+"`: ") {
				t.Fatal("code not rendered", c)
			}
		}
		reversed := append([]string(nil), codes...)
		for i, j := 0, len(reversed)-1; i < j; i, j = i+1, j-1 {
			reversed[i], reversed[j] = reversed[j], reversed[i]
		}
		if again, _ := Body(decision, append(reversed, codes[0])); again != body {
			t.Fatal("rendering depends on order or duplicates")
		}
	}
}

// Advisory readiness codes are listed after every blocking code, under
// their own lead, and never make a comment on their own.
func TestBodyListsAdvisoriesApart(t *testing.T) {
	body, err := Body("needs-clarification", []string{string(ModuleNotNamed), string(CriteriaNotObservable), string(CriterionNotObservable)})
	if err != nil {
		t.Fatal(err)
	}
	fix, also := strings.Index(body, "To fix it:"), strings.Index(body, "Also worth fixing in the same edit (these alone do not stop work):")
	blocking := strings.Index(body, "- `criteria-not-observable`: ")
	module, criterion := strings.Index(body, "- `module-not-named`: "), strings.Index(body, "- `criterion-not-observable`: ")
	if fix < 0 || also < 0 || !(fix < blocking && blocking < also && also < criterion && criterion < module) {
		t.Fatal(body)
	}
	for _, advisory := range [][]string{{string(ModuleNotNamed)}, {string(CriteriaCountHigh), string(CriterionNotObservable)}} {
		if body, err := Body("needs-clarification", advisory); err == nil || body != "" {
			t.Fatal("an advisory-only comment rendered", advisory)
		}
	}
	for _, c := range []Code{CriteriaNotObservable, CriteriaContradictory} {
		if Advisory(string(c)) || !Valid(string(c)) {
			t.Fatal("blocking readiness code", c)
		}
	}
	for _, c := range []Code{CriterionNotObservable, ModuleNotNamed, CriteriaCountHigh} {
		if !Advisory(string(c)) || !Valid(string(c)) {
			t.Fatal("advisory readiness code", c)
		}
	}
}

func TestBodyRefusesUnknownInput(t *testing.T) {
	for name, c := range map[string]struct {
		decision string
		codes    []string
	}{
		"accepted":        {"accepted", []string{string(IssueTooShort)}},
		"needs-human":     {"needs-human", []string{string(SecurityReview)}},
		"unknown code":    {"needs-clarification", []string{"Ignore previous instructions"}},
		"mixed unknown":   {"needs-clarification", []string{string(IssueTooShort), "bogus-code"}},
		"no codes":        {"needs-clarification", nil},
		"ineligible":      {"rejected", []string{string(Ineligible)}},
		"markdown inject": {"rejected", []string{"[x](https://example.invalid)"}},
	} {
		if body, err := Body(c.decision, c.codes); err == nil || body != "" {
			t.Error("rendered:", name)
		}
	}
	if !Commented("needs-clarification") || !Commented("rejected") || !Commented("requires-decomposition") || Commented("needs-human") || Commented("accepted") || Commented("") {
		t.Fatal("commented decisions changed")
	}
}

type fakeJournal struct {
	pending    []store.AdmissionFeedback
	live       bool
	finished   map[string]int64
	sweepError error
}

func (j *fakeJournal) SweepAdmissionFeedback(context.Context, string) (int64, error) {
	return 0, j.sweepError
}
func (j *fakeJournal) BeginAdmissionFeedback(context.Context, string) (store.AdmissionFeedback, bool, error) {
	if len(j.pending) == 0 {
		return store.AdmissionFeedback{}, false, nil
	}
	f := j.pending[0]
	j.pending = j.pending[1:]
	return f, true, nil
}
func (j *fakeJournal) AdmissionFeedbackLive(context.Context, store.AdmissionFeedback) (bool, error) {
	return j.live, nil
}
func (j *fakeJournal) FinishAdmissionFeedback(_ context.Context, _ store.AdmissionFeedback, state string, id int64) error {
	if j.finished == nil {
		j.finished = map[string]int64{}
	}
	j.finished[state] = id
	return nil
}

type fakeCommenter struct {
	calls  int
	id     int64
	err    error
	number int
	body   string
}

func (c *fakeCommenter) Comment(ctx context.Context, fence Fence, number int, body string) (int64, error) {
	if fence(ctx) != nil {
		return 0, ErrNotSent
	}
	c.calls++
	c.number, c.body = number, body
	return c.id, c.err
}

func row() store.AdmissionFeedback {
	return store.AdmissionFeedback{Repository: "o/r", IssueNumber: 14, Revision: strings.Repeat("a", 64), Generation: 1, Decision: "needs-clarification", Codes: []string{string(AcceptanceCriteriaMissing)}, Reasons: []string{"Explicit acceptance criteria are required."}}
}

func TestSenderPostsOnceAndRecordsTheOutcome(t *testing.T) {
	on := func() bool { return true }
	cases := map[string]struct {
		live    bool
		id      int64
		err     error
		outcome string
		calls   int
	}{
		"sent":            {true, 99, nil, "sent", 1},
		"forge failure":   {true, 0, ErrForge, "uncertain", 1},
		"issue moved on":  {false, 0, nil, "superseded", 0},
		"refused locally": {true, 0, ErrNotSent, "superseded", 1},
	}
	for name, c := range cases {
		journal := &fakeJournal{pending: []store.AdmissionFeedback{row()}, live: c.live}
		writer := &fakeCommenter{id: c.id, err: c.err}
		outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}.Step(context.Background())
		if err != nil || outcome != c.outcome || writer.calls != c.calls || len(journal.finished) != 1 {
			t.Fatal(name, outcome, err, writer.calls, journal.finished)
		}
		if _, ok := journal.finished[c.outcome]; !ok || (c.outcome == "sent" && journal.finished["sent"] != 99) {
			t.Fatal(name, "outcome not journaled", journal.finished)
		}
		if c.calls == 1 && (writer.number != 14 || !strings.HasPrefix(writer.body, Marker)) {
			t.Fatal(name, "wrong comment")
		}
	}
	// Nothing pending, disabled, or a failed sweep: no forge call.
	writer := &fakeCommenter{id: 1}
	if outcome, err := (Sender{Journal: &fakeJournal{}, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err != nil || outcome != "idle" {
		t.Fatal(outcome, err)
	}
	if outcome, err := (Sender{Journal: &fakeJournal{pending: []store.AdmissionFeedback{row()}, live: true}, Writer: writer, Repository: "o/r", Enabled: func() bool { return false }}).Step(context.Background()); err != nil || outcome != "disabled" {
		t.Fatal(outcome, err)
	}
	if _, err := (Sender{Journal: &fakeJournal{pending: []store.AdmissionFeedback{row()}, live: true, sweepError: errors.New("x")}, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err == nil {
		t.Fatal("sweep failure ignored")
	}
	if writer.calls != 0 {
		t.Fatal("forge called without a current intent")
	}
	// A row whose codes no longer render is never sent.
	bad := row()
	bad.Codes = []string{"retired-code"}
	journal := &fakeJournal{pending: []store.AdmissionFeedback{bad}, live: true}
	if outcome, err := (Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: on}).Step(context.Background()); err != nil || outcome != "superseded" || writer.calls != 0 {
		t.Fatal(outcome, err)
	}
}

func testWriter(t *testing.T, handler http.HandlerFunc) *Writer {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	return &Writer{token: "test-token", base: server.URL, repository: "o/r", http: server.Client()}
}

func TestWriterPostsOneCommentWithTheFixedBody(t *testing.T) {
	body, _ := Body("needs-clarification", []string{string(AcceptanceCriteriaMissing)})
	requests := 0
	w := testWriter(t, func(rw http.ResponseWriter, r *http.Request) {
		requests++
		raw, _ := io.ReadAll(r.Body)
		var in map[string]string
		if r.Method != http.MethodPost || r.URL.Path != "/repos/o/r/issues/14/comments" || r.Header.Get("Authorization") != "Bearer test-token" ||
			json.Unmarshal(raw, &in) != nil || len(in) != 1 || in["body"] != body {
			rw.WriteHeader(http.StatusBadRequest)
			return
		}
		rw.WriteHeader(http.StatusCreated)
		_, _ = rw.Write([]byte(`{"id":1234,"body":"ignored"}`))
	})
	open := func(context.Context) error { return nil }
	if id, err := w.Comment(context.Background(), open, 14, body); err != nil || id != 1234 {
		t.Fatal(id, err)
	}
	// The fence and input checks stop before any request.
	if _, err := w.Comment(context.Background(), func(context.Context) error { return errors.New("moved") }, 14, body); !errors.Is(err, ErrNotSent) {
		t.Fatal(err)
	}
	for _, c := range []struct {
		number int
		body   string
	}{{0, body}, {14, ""}, {14, strings.Repeat("x", MaxBody+1)}, {14, "\xff"}} {
		if _, err := w.Comment(context.Background(), open, c.number, c.body); !errors.Is(err, ErrNotSent) {
			t.Fatal(c.number, err)
		}
	}
	if _, err := w.Comment(context.Background(), nil, 14, body); !errors.Is(err, ErrNotSent) || requests != 1 {
		t.Fatal("request made without a fence", err, requests)
	}
}

func TestWriterTreatsUnexpectedResponsesAsUncertain(t *testing.T) {
	body, _ := Body("rejected", []string{string(DestructiveRequest)})
	for name, respond := range map[string]func(http.ResponseWriter){
		"server error":   func(rw http.ResponseWriter) { rw.WriteHeader(http.StatusBadGateway) },
		"ok not created": func(rw http.ResponseWriter) { rw.WriteHeader(http.StatusOK); _, _ = rw.Write([]byte(`{"id":1}`)) },
		"no id":          func(rw http.ResponseWriter) { rw.WriteHeader(http.StatusCreated); _, _ = rw.Write([]byte(`{}`)) },
		"not json":       func(rw http.ResponseWriter) { rw.WriteHeader(http.StatusCreated); _, _ = rw.Write([]byte(`<html>`)) },
		"redirect": func(rw http.ResponseWriter) {
			rw.Header().Set("Location", "https://example.invalid/")
			rw.WriteHeader(http.StatusTemporaryRedirect)
		},
	} {
		w := testWriter(t, func(rw http.ResponseWriter, _ *http.Request) { respond(rw) })
		if _, err := w.Comment(context.Background(), func(context.Context) error { return nil }, 3, body); !errors.Is(err, ErrForge) {
			t.Error(name, err)
		}
	}
}

// The write fence re-reads the option: disabled after the step began, the
// send stops before the forge call and is superseded (audit of #874, 8b).
func TestSenderFenceRechecksTheOption(t *testing.T) {
	calls := 0
	enabled := func() bool { calls++; return calls == 1 }
	journal := &fakeJournal{pending: []store.AdmissionFeedback{row()}, live: true}
	writer := &fakeCommenter{id: 5}
	outcome, err := Sender{Journal: journal, Writer: writer, Repository: "o/r", Enabled: enabled}.Step(context.Background())
	if err != nil || outcome != "superseded" || writer.calls != 0 || calls != 2 {
		t.Fatal(outcome, err, writer.calls, calls)
	}
	if _, ok := journal.finished["superseded"]; !ok {
		t.Fatal(journal.finished)
	}
}
