package flowevent

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

func valid() Event {
	return Event{Version: Version, ID: NewID("x"), Time: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC), Component: "worker",
		Repository: "os-santiago/ai-sdlc-sample", Issue: 196, WorkItem: "8f9a2c1e-3b4d-4e5f-8a6b-7c8d9e0f1a2b", Attempt: 2,
		Stage: "execution", Step: "stop", Kind: KindStoppedSafely, Work: WorkAutomated, Diagnostic: "worker-exit-22", DurationMs: 1000,
		Attributes: map[string]string{"phase": "start-ready", "exitCode": "22"}}
}

func TestValidateAcceptsTheContractAndRejectsEverythingElse(t *testing.T) {
	if err := valid().Validate(); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Event){
		"version":          func(e *Event) { e.Version = "ai-sdlc.flow-event/v4" },
		"previous version": func(e *Event) { e.Version = PreviousVersion },
		"legacy version":   func(e *Event) { e.Version = LegacyVersion },
		"no work":          func(e *Event) { e.Work = "" },
		"wrong work":       func(e *Event) { e.Work = WorkGenerative },
		"unknown work":     func(e *Event) { e.Work = "manual" },
		"automated call":   func(e *Event) { e.Step, e.Diagnostic = "model-call", "" },
		"id":               func(e *Event) { e.ID = "not-an-id" },
		"time":             func(e *Event) { e.Time = time.Time{} },
		"stage":            func(e *Event) { e.Stage = "rollout" },
		"outer stage":      func(e *Event) { e.Stage = "deploy" },
		"component":        func(e *Event) { e.Component = "verifier" },
		"kind":             func(e *Event) { e.Kind = "succeeded" },
		"repository":       func(e *Event) { e.Repository = "Not/Valid Repo" },
		"work item":        func(e *Event) { e.WorkItem = "x" },
		"no lane":          func(e *Event) { e.Issue, e.WorkItem = 0, "" },
		"diagnostic":       func(e *Event) { e.Diagnostic = "Worker exit: see prompt" },
		"step":             func(e *Event) { e.Step = strings.Repeat("a", 81) },
		"attribute key":    func(e *Event) { e.Attributes = map[string]string{"prompt": "x"} },
		"attribute value":  func(e *Event) { e.Attributes = map[string]string{"reason": "contains spaces and text"} },
		"attribute count": func(e *Event) {
			e.Attributes = map[string]string{"phase": "a", "exitCode": "1", "reason": "r", "decision": "d", "risk": "r", "status": "s", "changes": "1", "modelCalls": "1", "sequence": "1"}
		},
		"negative latency": func(e *Event) { e.LatencyMs = -1 },
		"attempt":          func(e *Event) { e.Attempt = 1001 },
	}
	for name, mutate := range cases {
		e := valid()
		mutate(&e)
		if err := e.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), "prompt") || strings.Contains(err.Error(), "spaces") {
			t.Errorf("%s error echoes the rejected value", name)
		}
	}
}

// Generative work is exactly a model call of generation or review, or the
// captured candidate; every other step, in every stage, is automated.
func TestClassifyIsGenerativeOnlyForModelWork(t *testing.T) {
	generative := map[string]bool{"execution/model-call": true, "review/model-call": true, "execution/candidate": true}
	steps := []string{"model-call", "candidate", "tool-call", "claim", "queued", "pod", "config", "verdict", "stop", "cleanup", "lease", "round", "child", "reply", "resolve", "reconciled", "observed", "decision", "work-item", ""}
	for _, stage := range Stages {
		for _, step := range steps {
			want := WorkAutomated
			if generative[stage+"/"+step] {
				want = WorkGenerative
			}
			if got := Classify(stage, step); got != want {
				t.Errorf("Classify(%s, %s) = %s, want %s", stage, step, got, want)
			}
		}
	}
	if got := GenerativeSteps(); strings.Join(got, ",") != "execution/candidate,execution/model-call,review/model-call" {
		t.Fatal("generative steps", got)
	}
	// The external review stage is v2 only and owned by the release manager.
	e := valid()
	e.Stage, e.Component, e.Step, e.Kind, e.Diagnostic, e.Attributes = "external-review", "release-manager", "round", KindStarted, "", map[string]string{"round": "1", "childAttempt": "2"}
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
}

// A recorded v1 line decodes as the same fact in v2 form, classified on read;
// a v1 line using anything v1 did not have is refused.
func TestDecodeUpgradesLegacyEventsAndRefusesV2FieldsInThem(t *testing.T) {
	call := `{"version":"ai-sdlc.flow-event/v1","id":"` + NewID("call") + `","time":"2026-11-25T12:00:01Z","component":"worker","issue":1,"stage":"execution","step":"model-call","kind":"progressed","attributes":{"sequence":"1"}}`
	pod := `{"version":"ai-sdlc.flow-event/v1","id":"` + NewID("pod") + `","time":"2026-11-25T12:00:00Z","component":"worker","issue":1,"stage":"execution","step":"pod","kind":"progressed"}`
	events, err := Decode(strings.NewReader(call + "\n" + pod + "\n"))
	if err != nil || len(events) != 2 {
		t.Fatal(events, err)
	}
	if events[0].Version != Version || events[0].Work != WorkAutomated || events[0].ID != NewID("pod") || events[1].Work != WorkGenerative || events[1].ID != NewID("call") {
		t.Fatal("legacy events not upgraded", events)
	}
	for name, input := range map[string]string{
		"work in v1":         strings.Replace(pod, `"kind"`, `"work":"automated","kind"`, 1),
		"v2 stage in v1":     strings.Replace(strings.Replace(pod, `"execution"`, `"external-review"`, 1), `"worker"`, `"release-manager"`, 1),
		"v2 attribute in v1": strings.Replace(call, `"sequence"`, `"round"`, 1),
		"v2 without work":    strings.Replace(pod, "flow-event/v1", "flow-event/v2", 1),
		"v2 wrong work":      strings.Replace(strings.Replace(call, "flow-event/v1", "flow-event/v2", 1), `"kind"`, `"work":"automated","kind"`, 1),
	} {
		if _, err := Decode(strings.NewReader(input)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// The outer-loop stages (v3) are owned by the delivery controller only, and
// carry the module, revision, image, rollout and rollback attributes.
func TestOuterStagesBelongToTheDeliveryController(t *testing.T) {
	for _, stage := range OuterStages {
		e := valid()
		e.Stage, e.Component, e.Step, e.Kind, e.Diagnostic = stage, "delivery-controller", "rollout", KindFailed, "rolled-back"
		e.Attributes = map[string]string{"module": "rest-villains", "revision": "0123456789ab", "image": "abcdef012345", "rollout": "timeout", "rollback": "succeeded"}
		if err := e.Validate(); err != nil || ComponentOf(stage) != "delivery-controller" || Classify(stage, e.Step) != WorkAutomated {
			t.Fatal(stage, err)
		}
		e.Component = "release-manager"
		if e.Validate() == nil {
			t.Fatal("another component owns", stage)
		}
	}
	if strings.Join(Stages[len(Stages)-4:], ",") != strings.Join(OuterStages, ",") {
		t.Fatal("outer stages are not last in flow order")
	}
}

// A recorded v2 line decodes as the same fact in v3 form, id unchanged; a v2
// line using a v3 stage or attribute is refused.
func TestDecodeUpgradesPreviousEventsAndRefusesV3FieldsInThem(t *testing.T) {
	merge := `{"version":"ai-sdlc.flow-event/v2","id":"` + NewID("merge") + `","time":"2026-11-25T12:00:00Z","component":"release-manager","issue":1,"stage":"merge","step":"verdict","kind":"completed","work":"automated","attributes":{"round":"1"}}`
	events, err := Decode(strings.NewReader(merge + "\n"))
	if err != nil || len(events) != 1 || events[0].Version != Version || events[0].ID != NewID("merge") || events[0].Work != WorkAutomated || events[0].Attributes["round"] != "1" {
		t.Fatal("previous event not upgraded", events, err)
	}
	for name, input := range map[string]string{
		"v3 stage in v2":           strings.Replace(strings.Replace(merge, `"merge"`, `"deploy"`, 1), `"release-manager"`, `"delivery-controller"`, 1),
		"v3 attribute in v2":       strings.Replace(merge, `"round"`, `"module"`, 1),
		"v3 modules in v2":         strings.Replace(merge, `"round"`, `"modules"`, 1),
		"v3 count in v2":           strings.Replace(merge, `"round"`, `"moduleCount"`, 1),
		"v3 generationEnded in v2": strings.Replace(merge, `"round"`, `"generationEnded"`, 1),
		"v2 without work":          strings.Replace(merge, `"work":"automated",`, "", 1),
	} {
		if _, err := Decode(strings.NewReader(input)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// The same line as v3 is the current contract.
	current := strings.Replace(strings.Replace(strings.Replace(merge, "flow-event/v2", "flow-event/v3", 1), `"merge"`, `"deploy"`, 1), `"release-manager"`, `"delivery-controller"`, 1)
	if _, err := Decode(strings.NewReader(current)); err != nil {
		t.Fatal(err)
	}
}

// generationEnded is a v3 attribute of a captured candidate (#1028): how its
// generation ended when it was not a clean exit. A console that predates it
// rejects it as an unknown attribute, which is why recorded v2 lines carrying
// it are refused above.
func TestGenerationEndedIsAV3CandidateAttribute(t *testing.T) {
	e := valid()
	e.Step, e.Kind, e.Work, e.Diagnostic = "candidate", KindCompleted, WorkGenerative, ""
	e.Attributes = map[string]string{"exitCode": "23", "trace": "n35.r22.l0.s6.q0.e5t0.b0.h0.o2.x2", "generationEnded": "livelock"}
	if err := e.Validate(); err != nil {
		t.Fatal(err)
	}
}

// The schema's closed attribute set (spec/flow-event.schema.json
// attributes.propertyNames) is this package's attributeKeys: they must not
// drift apart.
func TestSchemaAttributeEnumMatchesAttributeKeys(t *testing.T) {
	raw, err := os.ReadFile("../../../../spec/flow-event.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties struct {
			Attributes struct {
				PropertyNames struct {
					Enum []string `json:"enum"`
				} `json:"propertyNames"`
			} `json:"attributes"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	got := schema.Properties.Attributes.PropertyNames.Enum
	sort.Strings(got)
	want := AttributeKeys()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("schema attribute enum %v != attributeKeys %v", got, want)
	}
}

func TestDecodeRejectsUnknownFieldsDuplicatesAndOversizedLines(t *testing.T) {
	good := `{"version":"ai-sdlc.flow-event/v3","id":"` + NewID("a") + `","time":"2026-11-25T12:00:00Z","component":"intake","issue":1,"stage":"intake","kind":"completed","work":"automated"}`
	events, err := Decode(strings.NewReader("# comment\n\n" + good + "\n"))
	if err != nil || len(events) != 1 {
		t.Fatal(events, err)
	}
	for name, input := range map[string]string{
		"unknown field": strings.Replace(good, `"kind"`, `"output":"model text","kind"`, 1),
		"duplicate":     good + "\n" + good,
		"invalid":       strings.Replace(good, `"intake","issue"`, `"worker","issue"`, 1),
		"trailing":      good + good,
		"oversized":     `{"x":"` + strings.Repeat("a", MaxLineBytes) + `"}`,
	} {
		if _, err := Decode(strings.NewReader(input)); err == nil {
			t.Errorf("%s accepted", name)
		} else if strings.Contains(err.Error(), "model text") {
			t.Errorf("%s error echoes content", name)
		}
	}
}

// The committed battery fixture is a v1 recording: it still decodes, and
// every event comes back classified.
func TestCommittedFixtureIsValidOrderedAndCoversEveryKind(t *testing.T) {
	file, err := os.Open("../../components/flow-console/fixtures/evaluation-batteries-29-30.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	events, err := Decode(file)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for i, e := range events {
		seen[e.Kind] = true
		seen[e.Work] = true
		if i > 0 && e.Time.Before(events[i-1].Time) {
			t.Fatal("fixture not ordered")
		}
	}
	for kind := range kinds {
		if !seen[kind] {
			t.Errorf("fixture lacks kind %s", kind)
		}
	}
	if !seen[WorkGenerative] || !seen[WorkAutomated] {
		t.Error("fixture not classified")
	}
}

func TestNewIDIsStableAndSeparatesParts(t *testing.T) {
	if NewID("a", "b") != NewID("a", "b") || NewID("ab") == NewID("a", "b") || len(NewID()) != 24 {
		t.Fatal("unstable or ambiguous ids")
	}
}
