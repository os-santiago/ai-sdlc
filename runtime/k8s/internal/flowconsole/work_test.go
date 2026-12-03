package flowconsole

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// workJournal is one attempt that generated with two Tekton tool runs, was
// verified, reviewed and published, then went through an external review
// round whose child generation (attempt 2) was republished, with replies,
// a resolution and a merge.
func workJournal(base time.Time) store.FlowJournal {
	at := func(seconds int) *time.Time { t := base.Add(time.Duration(seconds) * time.Second); return &t }
	item := "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b"
	link := store.FlowLink{WorkItem: item, Attempt: 1, Repository: "example/app"}
	child := store.FlowLink{WorkItem: item, Attempt: 2, Repository: "example/app"}
	status := 200
	changes, calls := 3, 2
	return store.FlowJournal{
		ObservedAt: base.Add(3 * time.Hour),
		Intake:     []store.FlowIntake{{Repository: "example/app", Issue: 41, Generation: 1, ObservedAt: base.Add(-time.Minute)}},
		Admissions: []store.FlowAdmission{{Repository: "example/app", Issue: 41, Decision: "accepted", Risk: "low", CreatedAt: base.Add(-50 * time.Second), UpdatedAt: base.Add(-40 * time.Second)}},
		WorkItems:  []store.FlowWorkItem{{UUID: item, Repository: "example/app", Issues: []int{41}, Status: "ready", CreatedAt: base.Add(-30 * time.Second)}},
		Executions: []store.FlowExecution{
			{ID: "execution-1", FlowLink: link, State: "stopped", StopReason: "candidate-captured", CreatedAt: base, UpdatedAt: *at(600), LifecycleAt: at(5), Changes: &changes, ModelCalls: &calls, CandidateAt: at(600)},
			{ID: "execution-2", FlowLink: child, State: "stopped", StopReason: "candidate-captured", CreatedAt: *at(4000), UpdatedAt: *at(4300), LifecycleAt: at(4005), CandidateAt: at(4300)},
		},
		ExecutionEffects: []store.FlowEffect{{Parent: "execution-1", Kind: "pod", CreatedAt: *at(6), CompletedAt: at(20)}},
		ModelCalls: []store.FlowModelCall{
			{Parent: "execution-1", Sequence: 1, State: "committed", Status: &status, InputBytes: 100, Finished: at(60), WindowStart: *at(5)},
			{Parent: "execution-1", Sequence: 2, State: "committed", Status: &status, InputBytes: 100, Finished: at(500), WindowStart: *at(5)},
			{Parent: "execution-2", Sequence: 1, State: "committed", Status: &status, InputBytes: 100, Finished: at(4200), WindowStart: *at(4005)},
		},
		ToolCalls: []store.FlowToolCall{
			{Parent: "execution-1", Sequence: 1, State: "failed", CreatedAt: *at(70), FinishedAt: at(250)},
			{Parent: "execution-1", Sequence: 2, State: "passed", CreatedAt: *at(300), FinishedAt: at(480)},
			{Parent: "execution-1", Sequence: 3, State: "error", CreatedAt: *at(510), FinishedAt: at(520)},
			{Parent: "execution-2", Sequence: 1, State: "abandoned", CreatedAt: *at(4100), FinishedAt: at(4150)},
			// Still running: no event until it finishes.
			{Parent: "execution-2", Sequence: 2, State: "started", CreatedAt: *at(4160)},
		},
		Verifications: []store.FlowVerdict{{ID: "verification-1", FlowLink: link, State: "passed", Cleanup: "complete", CreatedAt: *at(610), ExpiresAt: base.Add(time.Hour), Candidate: "execution-1"}},
		Reviews:       []store.FlowVerdict{{ID: "review-1", FlowLink: link, State: "passed", Cleanup: "complete", CreatedAt: *at(700), ExpiresAt: base.Add(time.Hour), Candidate: "execution-1"}},
		ReviewModelCalls: []store.FlowModelCall{
			{Parent: "review-1", Sequence: 1, State: "committed", InputBytes: 100, CreatedAt: at(710), Finished: at(760)},
		},
		Publications: []store.FlowVerdict{
			{ID: "publication-1", FlowLink: link, State: "published", CreatedAt: *at(800), ExpiresAt: base.Add(time.Hour), FinishedAt: at(820), Candidate: "execution-1"},
			{ID: "publication-2", FlowLink: child, State: "published", CreatedAt: *at(4400), ExpiresAt: base.Add(2 * time.Hour), FinishedAt: at(4420), Candidate: "execution-2"},
		},
		ReviewRounds: []store.FlowReviewRound{
			{ID: "external-repair-1", FlowLink: link, Publication: "publication-1", Round: 1, State: "pushed", DeadlineAt: base.Add(2 * time.Hour), CreatedAt: *at(3900), FinishedAt: at(4420), Republication: "publication-2", ChildAttempt: 2, ChildCreatedAt: at(3990)},
			{ID: "external-repair-2", FlowLink: link, Publication: "publication-1", Round: 2, State: "expired", DeadlineAt: base.Add(3 * time.Hour), CreatedAt: *at(5000), FinishedAt: at(6000)},
			{ID: "external-repair-3", FlowLink: link, Publication: "publication-9", Round: 1, State: "planned", DeadlineAt: base.Add(2 * time.Hour), CreatedAt: *at(6100)},
			// Planned and still within its deadline: in flight, not blocked.
			{ID: "external-repair-4", FlowLink: link, Publication: "publication-8", Round: 1, State: "planned", DeadlineAt: base.Add(4 * time.Hour), CreatedAt: *at(6200)},
		},
		ReviewReplies: []store.FlowReviewReply{
			{FlowLink: link, Publication: "publication-1", Thread: "PRRT_a", Round: 1, Kind: "addressed", State: "sent", Resolve: true, ResolveState: "resolved", CreatedAt: *at(4430), FinishedAt: at(4431), ResolveStartedAt: at(4432)},
			// A second resolved thread of the same publication, journaled at the
			// same instant: its reply and resolve keep their own ids.
			{FlowLink: link, Publication: "publication-1", Thread: "PRRT_b", Round: 1, Kind: "addressed", State: "sent", Resolve: true, ResolveState: "resolved", CreatedAt: *at(4430), FinishedAt: at(4431), ResolveStartedAt: at(4432)},
			{FlowLink: link, Publication: "publication-1", Thread: "PRRT_c", Kind: "not-applicable", Code: "outdated", State: "sent", Resolve: true, ResolveState: "uncertain", CreatedAt: *at(4433), FinishedAt: at(4434), ResolveStartedAt: at(4435)},
			{FlowLink: link, Publication: "publication-1", Thread: "PRRT_d", Kind: "not-applicable", Code: "not-reproduced", State: "uncertain", CreatedAt: *at(4436), FinishedAt: at(4437)},
			// Intent: the forge call's outcome is not recorded yet.
			{FlowLink: link, Publication: "publication-1", Thread: "PRRT_e", Round: 1, Kind: "addressed", State: "intent", CreatedAt: *at(4438)},
		},
		Merges: []store.FlowVerdict{{ID: "merge-1", FlowLink: child, State: "merged", CreatedAt: *at(4500), ExpiresAt: base.Add(2 * time.Hour), FinishedAt: at(4520), Candidate: "execution-2"}},
	}
}

func byStep(events []flowevent.Event) map[string][]flowevent.Event {
	out := map[string][]flowevent.Event{}
	for _, e := range events {
		out[e.Stage+"/"+e.Step+"/"+e.Kind] = append(out[e.Stage+"/"+e.Step+"/"+e.Kind], e)
	}
	return out
}

// Every derived event carries its work class, and only model calls of
// generation and review and the captured candidate are generative.
func TestEveryDerivedEventIsClassified(t *testing.T) {
	j := workJournal(time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC))
	// One delivered module after the merge: the outer-loop stages.
	j.Deliveries, j.DeliveryEffects = deliveredJournal(j.ObservedAt.Add(-time.Hour), 41, "rest-villains")
	events := Derive(j, DeriveOptions{})
	generative := map[string]int{}
	stages := map[string]bool{}
	for _, e := range events {
		if err := e.Validate(); err != nil {
			t.Fatal(err, e)
		}
		stages[e.Stage] = true
		switch e.Work {
		case flowevent.WorkGenerative:
			generative[e.Stage+"/"+e.Step]++
		case flowevent.WorkAutomated:
			if e.Step == "model-call" || e.Step == "candidate" {
				t.Fatal("model work classified automated", e)
			}
		default:
			t.Fatal("unclassified event", e)
		}
	}
	// Three generator calls, one reviewer call, two candidates.
	if len(generative) != 3 || generative["execution/model-call"] != 3 || generative["review/model-call"] != 1 || generative["execution/candidate"] != 2 {
		t.Fatal("generative events", generative)
	}
	for _, stage := range flowevent.Stages {
		if !stages[stage] {
			t.Error("journal stage not derived", stage)
		}
	}
}

// A finished tool run is execution / tool-call / progressed with its run
// time and state; failed tests are a result, not a degradation; an errored
// or abandoned run is also degraded; a started run has no event yet.
func TestToolCallsAreAutomatedExecutionSteps(t *testing.T) {
	base := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	steps := byStep(Derive(workJournal(base), DeriveOptions{}))
	runs := steps["execution/tool-call/progressed"]
	if len(runs) != 4 {
		t.Fatal("tool runs", runs)
	}
	got := map[string]int64{}
	for _, e := range runs {
		if e.Work != flowevent.WorkAutomated || e.Component != "worker" || e.Diagnostic != "" {
			t.Fatal("tool run event", e)
		}
		got[e.Attributes["status"]+"/"+e.Attributes["sequence"]+"/"+string(rune('0'+e.Attempt))] = e.DurationMs
	}
	if len(got) != 4 || got["failed/1/1"] != 180000 || got["passed/2/1"] != 180000 || got["error/3/1"] != 10000 || got["abandoned/1/2"] != 50000 {
		t.Fatal("tool runs", got)
	}
	degraded := steps["execution/tool-call/degraded"]
	if len(degraded) != 2 || degraded[0].Diagnostic != "tool-error" || degraded[1].Diagnostic != "tool-abandoned" || !degraded[0].Time.Equal(base.Add(520*time.Second)) {
		t.Fatal("degraded tool runs", degraded)
	}
}

// An external review round is a release-manager stage on the published
// candidate's lane: planned (started), child derived, then pushed, expired
// or past its deadline; sent replies and resolutions are steps and unknown
// outcomes are degraded. Only round numbers, states and reply kinds and
// codes are carried.
func TestExternalReviewRoundsRepliesAndResolutions(t *testing.T) {
	base := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	steps := byStep(Derive(workJournal(base), DeriveOptions{}))
	check := func(key string, n int) []flowevent.Event {
		t.Helper()
		list := steps["external-review/"+key]
		if len(list) != n {
			t.Fatalf("%s: %d events, want %d: %+v", key, len(list), n, list)
		}
		for _, e := range list {
			if e.Work != flowevent.WorkAutomated || e.Component != "release-manager" || e.Attempt != 1 || e.Issue != 41 {
				t.Fatal("external review event", e)
			}
		}
		return list
	}
	if started := check("round/started", 4); started[0].Attributes["round"] != "1" || !started[0].Time.Equal(base.Add(3900*time.Second)) {
		t.Fatal("round start", started[0])
	}
	if c := check("child/progressed", 1)[0]; c.Attributes["childAttempt"] != "2" || c.Attributes["round"] != "1" || !c.Time.Equal(base.Add(3990*time.Second)) {
		t.Fatal("child derivation", c)
	}
	if c := check("round/completed", 1)[0]; c.DurationMs != 520000 || c.Attributes["status"] != "pushed" || c.Attributes["childAttempt"] != "2" {
		t.Fatal("pushed round", c)
	}
	if s := check("round/stopped-safely", 1)[0]; s.Diagnostic != "expired" || s.Attributes["round"] != "2" || s.DurationMs != 1000000 {
		t.Fatal("expired round", s)
	}
	if b := check("round/blocked", 1)[0]; b.Diagnostic != "deadline-passed" || !b.Time.Equal(base.Add(2*time.Hour)) {
		t.Fatal("overdue round", b)
	}
	replies := check("reply/progressed", 3)
	if replies[0].Attributes["reply"] != "addressed" || replies[0].Attributes["round"] != "1" || replies[2].Attributes["reply"] != "not-applicable" ||
		replies[2].Attributes["reason"] != "outdated" || replies[2].Attributes["round"] != "" {
		t.Fatal("replies", replies)
	}
	if u := check("reply/degraded", 1)[0]; u.Diagnostic != "reply-uncertain" || u.Attributes["reason"] != "not-reproduced" {
		t.Fatal("uncertain reply", u)
	}
	if r := check("resolve/progressed", 2)[0]; !r.Time.Equal(base.Add(4432 * time.Second)) {
		t.Fatal("resolution", r)
	}
	if u := check("resolve/degraded", 1)[0]; u.Diagnostic != "resolve-uncertain" {
		t.Fatal("uncertain resolution", u)
	}
	// The child's own generation, publication and the merge stay on their
	// own stages, on the child attempt.
	if len(steps["execution/candidate/completed"]) != 2 || len(steps["publication/verdict/completed"]) != 2 || len(steps["merge/verdict/completed"]) != 1 || steps["merge/verdict/completed"][0].Attempt != 2 {
		t.Fatal("child attempt stages")
	}
}

// Ids stay stable across reads and distinct across replies of one
// publication, so the hub publishes each fact once.
func TestWorkEventIdsAreStableAndDistinct(t *testing.T) {
	base := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	first, second := Derive(workJournal(base), DeriveOptions{}), Derive(workJournal(base), DeriveOptions{})
	ids := map[string]bool{}
	for i, e := range first {
		if e.ID != second[i].ID {
			t.Fatal("unstable id", e)
		}
		if ids[e.ID] {
			t.Fatal("duplicate id", e)
		}
		ids[e.ID] = true
	}
}

// /api/contract names the version, the accepted recording versions, the work
// classes and exactly the generative steps flowevent.Classify uses.
func TestContractDescribesWorkClassification(t *testing.T) {
	server := httptest.NewServer((&Server{Hub: NewHub(10, "fixture")}).Handler())
	defer server.Close()
	resp, err := http.Get(server.URL + "/api/contract")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var doc ContractDocument
	decoder := json.NewDecoder(resp.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != "ai-sdlc.flow-event/v3" || !slices.Equal(doc.Accepts, []string{"ai-sdlc.flow-event/v3", "ai-sdlc.flow-event/v2", "ai-sdlc.flow-event/v1"}) ||
		!slices.Contains(doc.Stages, "production-verify") || !slices.Contains(doc.Attributes, "module") || !slices.Contains(doc.Attributes, "rollback") ||
		!slices.Equal(doc.Work, []string{"generative", "automated"}) || !slices.Contains(doc.Stages, "external-review") || len(doc.Kinds) != 10 ||
		!slices.Contains(doc.Attributes, "round") || !slices.Contains(doc.Attributes, "reply") || !slices.Contains(doc.Attributes, "childAttempt") {
		t.Fatal("contract", doc)
	}
	if !slices.Equal(doc.Generative, []string{"execution/candidate", "execution/model-call", "review/model-call"}) {
		t.Fatal("generative steps", doc.Generative)
	}
	// The text says what LaneWork computes (#887): stage spans and steps,
	// with the model calls inside the spans, and verdict-bounded
	// publication and merge.
	if strings.Contains(doc.WorkSplit, "and the generative intervals") || !strings.Contains(doc.WorkSplit, "already holds the stage's model call intervals") ||
		!strings.Contains(doc.WorkSplit, "ends at its verdict") {
		t.Fatal("work split text", doc.WorkSplit)
	}
	for _, pair := range doc.Generative {
		stage, step, _ := strings.Cut(pair, "/")
		if flowevent.Classify(stage, step) != flowevent.WorkGenerative {
			t.Fatal("contract and classifier disagree", pair)
		}
	}
}

// A journal read without the optional grants reports journal-partial, and a
// truncated window still wins.
func TestCollectorReportsAPartialJournal(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		partial, truncated bool
		want               string
	}{{true, false, "journal-partial"}, {true, true, "window-truncated"}, {false, false, ""}} {
		hub := NewHub(10, "journal")
		collector := Collector{Hub: hub, Window: time.Hour, Limit: 10, Read: func(ctx context.Context, since time.Time, limit int) (store.FlowJournal, error) {
			return store.FlowJournal{ObservedAt: now, Partial: c.partial, Truncated: c.truncated}, nil
		}}
		if _, err := collector.Poll(context.Background(), now); err != nil {
			t.Fatal(err)
		}
		if s := hub.Status(); !s.Healthy || s.Problem != c.want {
			t.Fatal("status", c, s)
		}
	}
}
