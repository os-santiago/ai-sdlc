// Package flowevent defines ai-sdlc.flow-event/v3, the read-only timeline
// contract of the flow console (docs/operations/flow-console.md). Version 2
// added the work class of every event (generative or automated), the
// external-review stage and its attributes; version 3 adds the outer-loop
// stages build, release, deploy and production-verify, owned by the
// delivery-controller, and their attributes module, revision, image, rollout
// and rollback. Recorded v1 and v2 events still decode, as the same facts in
// v3 form (v1 classified on read).
//
// A flow event is a bounded, derived observation of the autonomous flow: when
// a stage of one work item started, progressed, finished, stopped, waited or
// degraded. It deliberately carries no source code, prompts, model output,
// issue text, tokens, digests of private material or credentials. Every
// string field is either a closed vocabulary or a short name matching a fixed
// pattern, so an event can be shown, logged and recorded as a fixture without
// review of its contents. The package has no dependencies beyond the standard
// library and performs no I/O except decoding a caller-supplied reader.
package flowevent

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"time"
)

// Version is the version of every event this package produces and accepts
// from Validate.
const Version = "ai-sdlc.flow-event/v3"

// PreviousVersion is the v2 contract: the same event shape without the
// outer-loop stages and attributes. Decode accepts its recorded lines (which
// must be valid v2 events) and returns them as Version events, ids unchanged.
const PreviousVersion = "ai-sdlc.flow-event/v2"

// LegacyVersion is the earliest contract. Decode still accepts its recorded
// lines and returns them as Version events with their work class derived by
// Classify, so a v1 fixture keeps replaying.
const LegacyVersion = "ai-sdlc.flow-event/v1"

// Work classes: whether an event is a step of the generative agent (a model
// call or the capture of model output) or of the pre-built, deterministic
// automation around it (intake, admission, planning, pods, verification
// runs, Tekton tool and CI runs, publication, merge, replies, cleanup).
const (
	WorkGenerative = "generative"
	WorkAutomated  = "automated"
)

// generativeSteps is the closed set of stage/step pairs that are generative
// work. Every other event is automated. Generation and review call the model
// (an external review round's child generation is an execution attempt, so
// its calls are execution model calls), and the candidate is the captured
// model output.
var generativeSteps = map[string]bool{"execution/model-call": true, "review/model-call": true, "execution/candidate": true}

// Classify returns the work class of a stage step. It is a pure function of
// the stage and step, so a consumer can check or recompute it.
func Classify(stage, step string) string {
	if generativeSteps[stage+"/"+step] {
		return WorkGenerative
	}
	return WorkAutomated
}

// GenerativeSteps returns the generative stage/step pairs, sorted.
func GenerativeSteps() []string {
	out := make([]string, 0, len(generativeSteps))
	for k := range generativeSteps {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Limits of one event and of one decoded stream.
const (
	MaxAttributes  = 8
	MaxLineBytes   = 4096
	MaxFixtureSize = 50000
)

// Kinds, in the vocabulary an administrator reads on the timeline.
const (
	KindStarted       = "started"        // a stage began doing work (a claim or the first effect)
	KindProgressed    = "progressed"     // a bounded step inside a stage finished (an effect, a model call)
	KindCompleted     = "completed"      // the stage reached its successful terminal state
	KindFailed        = "failed"         // the stage reached a verdict against the work (for example a refused candidate)
	KindStoppedSafely = "stopped-safely" // the controller stopped the stage without a verdict (expired, revoked, uncertain)
	KindWaiting       = "waiting"        // queued and not yet claimed; diagnostic stale-wait once it waits too long
	KindRetried       = "retried"        // a later attempt of the same work item started
	KindQuarantined   = "quarantined"    // an unresolved effect or uncertain cleanup that blocks further work
	KindDegraded      = "degraded"       // the stage continued with a degraded signal (a failed model call, cleanup retries)
	KindBlocked       = "blocked"        // the stage needs a person or its lease lapsed without a terminal state
)

// Stages, in flow order. An external review round follows the publication
// it repairs and precedes the merge. The outer loop (v3) follows the merge:
// the delivery controller builds the merged revision into an image, releases
// it, deploys it and verifies production.
var Stages = []string{"intake", "admission", "planning", "execution", "verification", "review", "publication", "external-review", "merge",
	"build", "release", "deploy", "production-verify"}

// OuterStages are the v3 stages of the outer loop, in order.
var OuterStages = []string{"build", "release", "deploy", "production-verify"}

// previousStages are the stages of PreviousVersion.
var previousStages = map[string]bool{"intake": true, "admission": true, "planning": true, "execution": true, "verification": true, "review": true, "publication": true, "external-review": true, "merge": true}

// legacyStages are the stages of LegacyVersion.
var legacyStages = map[string]bool{"intake": true, "admission": true, "planning": true, "execution": true, "verification": true, "review": true, "publication": true, "merge": true}

// Components that own each stage.
var stageComponent = map[string]string{
	"intake": "intake", "admission": "admission-controller", "planning": "orchestrator",
	"execution": "worker", "verification": "verifier", "review": "verifier",
	"publication": "release-manager", "external-review": "release-manager", "merge": "release-manager",
	"build": "delivery-controller", "release": "delivery-controller", "deploy": "delivery-controller", "production-verify": "delivery-controller",
}

var kinds = map[string]bool{KindStarted: true, KindProgressed: true, KindCompleted: true, KindFailed: true, KindStoppedSafely: true,
	KindWaiting: true, KindRetried: true, KindQuarantined: true, KindDegraded: true, KindBlocked: true}

// Attribute keys are a closed set; values are short names or integers.
var attributeKeys = map[string]bool{
	"phase": true, "exitCode": true, "reason": true, "decision": true, "risk": true, "status": true,
	"changes": true, "modelCalls": true, "sequence": true, "inputBytes": true, "outputBytes": true,
	"responseStatus": true, "cleanup": true, "cleanupAttempts": true, "generation": true,
	"previousAttempt": true, "waitedMs": true, "effects": true, "source": true, "effect": true,
	// v2: external review rounds and generator tool calls.
	"round": true, "childAttempt": true, "reply": true,
	// v2: the parent kind of a repair child generation, and verification
	// repair decisions.
	"repair": true,
	// v3: the outer loop. module is the delivered module, revision the
	// merged commit and image the released digest, each as its first 12 hex
	// characters; rollout and rollback are bounded outcome names; modules lists
	// a run's module names sorted and joined by ":" and moduleCount counts
	// them.
	"module": true, "revision": true, "image": true, "rollout": true, "rollback": true,
	// v3: the modules a delivery run selected and their count (its run-start
	// event).
	"modules": true, "moduleCount": true,
	// v3: a captured candidate's generation step trace, as enumerated
	// counts only (steptrace attribute form, for example
	// n35.r22.l0.s6.q0.e5t0.b0.h0.o2.x2).
	"trace": true,
	// v3: how a captured candidate's generation ended when it was not a
	// clean exit: step-budget, time-budget, livelock, model-failure or
	// unbuilt-final-edit.
	"generationEnded": true,
	// v3: the delivery run an outer-loop module event belongs to, as the
	// first 12 hex characters of its id's hash: it tells apart the runs of
	// one module and revision (a drilled run and a later delivery of the
	// same revision).
	"run": true,
	// v3: the operator-only no-change diagnostic of an initial generation
	// that ended without proposing a change (issue #1331): its cause from a
	// fixed set and its bounded counts (nochange attribute form, for example
	// t7.p0.f0.n12.r8.l2.s2.q0.e0.b0.h0.o0.x0.d0). Neither carries model text.
	"noChange": true, "noChangeCounts": true,
	// v3: the enumerated findings of a review's request for changes (issue
	// #1504): criteria lists the failed acceptance criterion indexes,
	// ascending and joined by ":" (for example 1:3), and findings each
	// distinct category.severity pair, most severe first, joined by ":"
	// (for example criterion-unmet.blocking:missing-test.major). Neither
	// carries reviewer text.
	"criteria": true, "findings": true,
	// v3: an execution attempt's engine self-report (issue #1670; the
	// execution/engine event, flowconsole engine.go): the engine's exit
	// kind, its reported budget beside the launcher's own and whether they
	// agree, and its bounded counts, usage and time split. Unauthenticated
	// self-reports, never a decision input; status, reason and revision
	// carry the attempt's validation status and the engine commit.
	"engineExit": true, "engineBudget": true, "engineCounts": true, "engineUsage": true, "engineTime": true,
	// v3: the first unparseable changed file of a generation-syntax stop
	// (issue #1831), or of an engine-budget-seconds or engine-budget-steps
	// stop (issue #1865): its base name (a value, so never a directory) and its
	// line. Neither carries source text or a parser message.
	"syntaxFile": true, "syntaxLine": true,
	// v3: the repairs a refusal's repair budget was spent on (issue #1876):
	// the repair kinds of the refused attempt's chain, in attempt order and
	// joined by ":" (verification, review or verification:review).
	"spent": true,
}

// previousAttributeKeys are the attribute keys of PreviousVersion.
var previousAttributeKeys = map[string]bool{
	"phase": true, "exitCode": true, "reason": true, "decision": true, "risk": true, "status": true,
	"changes": true, "modelCalls": true, "sequence": true, "inputBytes": true, "outputBytes": true,
	"responseStatus": true, "cleanup": true, "cleanupAttempts": true, "generation": true,
	"previousAttempt": true, "waitedMs": true, "effects": true, "source": true, "effect": true,
	"round": true, "childAttempt": true, "reply": true, "repair": true,
}

// legacyAttributeKeys are the attribute keys of LegacyVersion.
var legacyAttributeKeys = map[string]bool{
	"phase": true, "exitCode": true, "reason": true, "decision": true, "risk": true, "status": true,
	"changes": true, "modelCalls": true, "sequence": true, "inputBytes": true, "outputBytes": true,
	"responseStatus": true, "cleanup": true, "cleanupAttempts": true, "generation": true,
	"previousAttempt": true, "waitedMs": true, "effects": true, "source": true, "effect": true,
}

// AttributeKeys returns the closed attribute key set, sorted.
func AttributeKeys() []string {
	out := make([]string, 0, len(attributeKeys))
	for k := range attributeKeys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var (
	namePattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,79}$`)
	idPattern         = regexp.MustCompile(`^[a-f0-9]{24}$`)
	workItemPattern   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	repositoryPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}/[a-z0-9][a-z0-9._-]{0,99}$`)
	valuePattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
)

// Event is one ai-sdlc.flow-event/v3 record. Optional numbers are omitted
// when unknown; zero is never used to mean "instant".
type Event struct {
	Version    string            `json:"version"`
	ID         string            `json:"id"`
	Time       time.Time         `json:"time"`
	Component  string            `json:"component"`
	Repository string            `json:"repository,omitempty"`
	Issue      int               `json:"issue,omitempty"`
	WorkItem   string            `json:"workItem,omitempty"`
	Attempt    int               `json:"attempt,omitempty"`
	Stage      string            `json:"stage"`
	Step       string            `json:"step,omitempty"`
	Kind       string            `json:"kind"`
	Work       string            `json:"work"`
	Diagnostic string            `json:"diagnostic,omitempty"`
	DurationMs int64             `json:"durationMs,omitempty"`
	LatencyMs  int64             `json:"latencyMs,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// NewID derives a stable event id from the journal identity of the fact it
// describes (table, key, kind, ...), so re-deriving the same journal rows on
// every poll yields the same ids and a consumer can de-duplicate by id.
func NewID(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:24]
}

// ComponentOf returns the component that owns a stage, or "" when unknown.
func ComponentOf(stage string) string { return stageComponent[stage] }

// IsKind reports whether kind belongs to the closed vocabulary.
func IsKind(kind string) bool { return kinds[kind] }

// IsName reports whether s is a bounded diagnostic or step name.
func IsName(s string) bool { return namePattern.MatchString(s) }

// IsValue reports whether s is an acceptable attribute value.
func IsValue(s string) bool { return valuePattern.MatchString(s) }

// IsAttribute reports whether key belongs to the closed attribute set.
func IsAttribute(key string) bool { return attributeKeys[key] }

// Validate rejects any event outside the contract. Errors name the field,
// never echo its value, so a rejected fixture line cannot leak content.
func (e Event) Validate() error {
	switch {
	case e.Version != Version:
		return errors.New("flow event: unsupported version")
	case !idPattern.MatchString(e.ID):
		return errors.New("flow event: invalid id")
	case e.Time.IsZero() || e.Time.Year() < 2000 || e.Time.Year() > 9999:
		return errors.New("flow event: invalid time")
	case stageComponent[e.Stage] == "":
		return errors.New("flow event: unknown stage")
	case e.Component != stageComponent[e.Stage]:
		return errors.New("flow event: component does not own stage")
	case !kinds[e.Kind]:
		return errors.New("flow event: unknown kind")
	case e.Work != Classify(e.Stage, e.Step):
		return errors.New("flow event: work class does not match stage and step")
	case e.Repository != "" && !repositoryPattern.MatchString(e.Repository):
		return errors.New("flow event: invalid repository")
	case e.Issue < 0 || e.Issue > 1<<30:
		return errors.New("flow event: invalid issue")
	case e.WorkItem != "" && !workItemPattern.MatchString(e.WorkItem):
		return errors.New("flow event: invalid work item")
	case e.Attempt < 0 || e.Attempt > 1000:
		return errors.New("flow event: invalid attempt")
	case e.Step != "" && !namePattern.MatchString(e.Step):
		return errors.New("flow event: invalid step")
	case e.Diagnostic != "" && !namePattern.MatchString(e.Diagnostic):
		return errors.New("flow event: invalid diagnostic")
	case e.DurationMs < 0 || e.DurationMs > 7*24*3600*1000:
		return errors.New("flow event: invalid duration")
	case e.LatencyMs < 0 || e.LatencyMs > 7*24*3600*1000:
		return errors.New("flow event: invalid latency")
	case len(e.Attributes) > MaxAttributes:
		return errors.New("flow event: too many attributes")
	case e.Issue == 0 && e.WorkItem == "":
		return errors.New("flow event: no issue or work item")
	}
	for key, value := range e.Attributes {
		if !attributeKeys[key] {
			return errors.New("flow event: unknown attribute")
		}
		if !valuePattern.MatchString(value) {
			return errors.New("flow event: invalid attribute value")
		}
	}
	return nil
}

// Lane returns the swimlane key: the issue when known, otherwise the work item.
func (e Event) Lane() string {
	if e.Issue > 0 {
		if e.Repository != "" {
			return fmt.Sprintf("%s#%d", e.Repository, e.Issue)
		}
		return fmt.Sprintf("#%d", e.Issue)
	}
	return "work-item/" + e.WorkItem
}

// Sort orders events by time, then stage order, then id: a total order, so
// replay is deterministic for equal timestamps.
func Sort(events []Event) {
	order := map[string]int{}
	for i, stage := range Stages {
		order[stage] = i
	}
	sort.SliceStable(events, func(i, j int) bool {
		a, b := events[i], events[j]
		if !a.Time.Equal(b.Time) {
			return a.Time.Before(b.Time)
		}
		if order[a.Stage] != order[b.Stage] {
			return order[a.Stage] < order[b.Stage]
		}
		return a.ID < b.ID
	})
}

// Decode reads newline-delimited events (a recorded fixture). Blank lines and
// lines starting with '#' are skipped. Unknown fields, oversized lines,
// duplicate ids and invalid events are rejected with the line number only.
// A LegacyVersion line must be a valid v1 event (v1 stages and attribute
// keys, no work field); it is returned as a Version event classified by
// Classify, with its id unchanged. A PreviousVersion line must be a valid v2
// event (v2 stages and attribute keys, its work field); it is returned as a
// Version event, id unchanged.
func Decode(r io.Reader) ([]Event, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, MaxLineBytes), MaxLineBytes)
	var events []Event
	seen := map[string]bool{}
	line := 0
	for scanner.Scan() {
		line++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 || raw[0] == '#' {
			continue
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		var e Event
		if err := decoder.Decode(&e); err != nil || decoder.More() {
			return nil, fmt.Errorf("flow event fixture line %d: malformed", line)
		}
		switch e.Version {
		case LegacyVersion:
			if err := upgradeLegacy(&e); err != nil {
				return nil, fmt.Errorf("flow event fixture line %d: %w", line, err)
			}
		case PreviousVersion:
			if err := upgradePrevious(&e); err != nil {
				return nil, fmt.Errorf("flow event fixture line %d: %w", line, err)
			}
		}
		if err := e.Validate(); err != nil {
			return nil, fmt.Errorf("flow event fixture line %d: %w", line, err)
		}
		if seen[e.ID] {
			return nil, fmt.Errorf("flow event fixture line %d: duplicate id", line)
		}
		seen[e.ID] = true
		e.Time = e.Time.UTC()
		events = append(events, e)
		if len(events) > MaxFixtureSize {
			return nil, errors.New("flow event fixture: too many events")
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("flow event fixture line %d: unreadable or oversized", line+1)
	}
	Sort(events)
	return events, nil
}

// upgradePrevious turns a v2 event into its v3 form: the same fact and id.
// v2 had neither the outer-loop stages nor their attributes.
func upgradePrevious(e *Event) error {
	if !previousStages[e.Stage] {
		return errors.New("flow event: unknown stage")
	}
	for key := range e.Attributes {
		if !previousAttributeKeys[key] {
			return errors.New("flow event: unknown attribute")
		}
	}
	e.Version = Version
	return nil
}

// upgradeLegacy turns a v1 event into its v3 form: the same fact and id, with
// the work class v1 left implicit.
func upgradeLegacy(e *Event) error {
	if e.Work != "" {
		return errors.New("flow event: work class in a v1 event")
	}
	if !legacyStages[e.Stage] {
		return errors.New("flow event: unknown stage")
	}
	for key := range e.Attributes {
		if !legacyAttributeKeys[key] {
			return errors.New("flow event: unknown attribute")
		}
	}
	e.Version, e.Work = Version, Classify(e.Stage, e.Step)
	return nil
}
