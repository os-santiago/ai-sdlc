// Package candidate represents bounded, unvalidated changes. A delta is data,
// never evidence that tests passed or permission to publish a change.
package candidate

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

const Version = "ai-sdlc.candidate-delta/v1"
const MaxChanges = 64
const MaxBytes = 2 * 1024 * 1024

var ErrInvalid = errors.New("invalid or oversized unvalidated candidate delta")

// StepBudgetExitCode is the executor launcher's exit code for a generation
// that SCC ended on its tool-step budget (SCC's exit 22, BUDGET_EXCEEDED),
// established by the launcher's own clock rather than by SCC's output. Such a
// run's workspace is exported like a clean exit when it holds a change.
const StepBudgetExitCode = 25

// TimeBudgetExitCode is the executor launcher's exit code for a generation
// that SCC ended with its exit 22 (BUDGET_EXCEEDED) once its time budget had
// elapsed on the launcher's own clocks: the time budget, or a step budget
// reached at the same moment, which the launcher cannot tell apart. Either
// way the generation ended on a budget, not on an error, so its workspace is
// exported like a step-budget run's when the claim still has room for it.
const TimeBudgetExitCode = 26

// BudgetExitCode reports whether code is one of the launcher's budget exit
// codes, whose workspace is exported for independent verification.
func BudgetExitCode(code int32) bool {
	return code == StepBudgetExitCode || code == TimeBudgetExitCode
}

// LivelockExitCode is SCC's exit 23 (engine.SCCLivelock): SCC stopped the
// generation because it repeated identical actions. The launcher passes it
// through unchanged; it is SCC's own code, distinct from the launcher's budget
// codes (25, 26), and no other exit maps to it. Like a step-budget run, the
// workspace holds what its completed tool steps wrote (the launcher kills
// SCC's process group before it exits), so a livelocked run's workspace is
// exported, when it holds a change, for independent verification.
const LivelockExitCode = 23

// UnbuiltFinalEditExitCode is the executor launcher's exit code for a
// generation that SCC ended cleanly (exit 0) while, with generator tools
// offered, the final candidate changed a declared module's files after the
// last passing build_test run of that module, or no passing run covered it,
// and the generation had no budget left to build it (issue #1097). The
// launcher asks the generator to build first while its step, time and tool
// budgets allow; this code is what remains. It is the launcher's own code,
// outside SCC's documented codes and apart from the budget and model-failure
// codes. The workspace holds a finished generation's change, so it is
// exported and captured like a clean exit's, labeled unbuilt-final-edit.
const UnbuiltFinalEditExitCode = 28

// ExportedExitCode reports whether a nonzero worker exit code ends a
// generation whose workspace is still exported for independent verification:
// the launcher's budget codes (BudgetExitCode), SCC's livelock code and the
// launcher's unbuilt-final-edit code.
func ExportedExitCode(code int32) bool {
	return BudgetExitCode(code) || code == LivelockExitCode || code == UnbuiltFinalEditExitCode
}

// ModelFailureExitCode is the executor launcher's exit code for a generation
// it stopped on the controller's request (executor.Stop) after the model call
// SCC was waiting for failed at the provider or its deadline (#1054). SCC was
// blocked on that call, which no response ever answers, so the workspace holds
// what its completed tool steps wrote; the launcher kills SCC's process group
// before it exits. It is the launcher's own code, outside SCC's documented
// codes and apart from the budget codes. Unlike ExportedExitCode it is not
// exported on its own: the controller exports it only when it requested the
// stop itself, after that model call failed, and the store captures it only
// with that failed call's durable state (store.CaptureLifecycleCandidate).
const ModelFailureExitCode = 27

// NoChangeExitCode is SCC's exit code for a run that ended cleanly without
// mutating the workspace (engine.SCCNoChanges). The executor reports it as a
// nonzero worker exit, so the attempt stops before export.
const NoChangeExitCode = 10

// GenerationNoChangeStage is the enumerated stop of an initial generation
// (attempt 1, neither a verification, review nor external review repair)
// whose generator finished cleanly without proposing a change (SCC exit
// NoChangeExitCode, issue #1327). Nothing is exported and the lane ends; the
// worker log, its metric and the flow console name it instead of the bare
// worker exit code. A verification repair that ends the same way is
// repair-no-change (repair.NoChangeStage).
const GenerationNoChangeStage = "generation-no-change"

// SyntaxInvalidExitCode is the executor launcher's exit code for a
// generation whose final candidate holds a changed file that does not parse
// (issue #1831): a Python, Go, JSON or YAML file the language's reference
// parser refuses, which the base version of that file did not (the syntax
// gate, executor syntax_check.go). The launcher feeds the parser's file, line
// and message back to the same generation while its budgets allow; this code
// is what remains. It is the launcher's own code, outside SCC's documented
// codes and apart from every exported code: the workspace is never exported,
// captured or verified, so a syntax error spends no verification attempt and
// no verification repair.
const SyntaxInvalidExitCode = 29

// GenerationSyntaxStage is the enumerated stop of a generation that exited
// with SyntaxInvalidExitCode. The worker log, its metric and the flow console
// name it, with the first unparseable file and its line.
const GenerationSyntaxStage = "generation-syntax"

// TimeBudgetSyntaxExitCode is the executor launcher's exit code for a
// generation that ended on its time budget (TimeBudgetExitCode) and whose
// final candidate the syntax gate then refused (issue #1865). SCC checks its
// time only between steps, so a run can end in the middle of a multi-step
// edit and leave a changed file that does not parse: the cause is the
// budget, the unparseable file its symptom. Like SyntaxInvalidExitCode the
// workspace is never exported, captured or verified; only the stop's name
// keeps the cause (EngineBudgetSecondsStage), with the same file and line.
const TimeBudgetSyntaxExitCode = 30

// StepBudgetSyntaxExitCode is the same code for a generation that ended on
// its step budget (StepBudgetExitCode): EngineBudgetStepsStage.
const StepBudgetSyntaxExitCode = 31

// EngineBudgetSecondsStage is the enumerated stop of a generation that
// exited with TimeBudgetSyntaxExitCode.
const EngineBudgetSecondsStage = "engine-budget-seconds"

// EngineBudgetStepsStage is the enumerated stop of a generation that exited
// with StepBudgetSyntaxExitCode.
const EngineBudgetStepsStage = "engine-budget-steps"

// SyntaxRefusedExitCode reports whether code is one of the launcher's exit
// codes for a final candidate the syntax gate refused: SyntaxInvalidExitCode,
// TimeBudgetSyntaxExitCode or StepBudgetSyntaxExitCode. None is exported.
func SyntaxRefusedExitCode(code int32) bool {
	return SyntaxRefusedStage(code) != ""
}

// SyntaxRefusedStage is the enumerated stop of a syntax-refused exit code
// (SyntaxRefusedExitCode), or "" for any other code: a budget that ended the
// generation names the stop by that budget, every other end is
// GenerationSyntaxStage.
func SyntaxRefusedStage(code int32) string {
	switch code {
	case SyntaxInvalidExitCode:
		return GenerationSyntaxStage
	case TimeBudgetSyntaxExitCode:
		return EngineBudgetSecondsStage
	case StepBudgetSyntaxExitCode:
		return EngineBudgetStepsStage
	}
	return ""
}

// SyntaxRefusedExit is the launcher's exit code for a generation that would
// have exited with code and whose final candidate the syntax gate refused:
// TimeBudgetSyntaxExitCode for TimeBudgetExitCode, StepBudgetSyntaxExitCode
// for StepBudgetExitCode, and SyntaxInvalidExitCode for every other code.
func SyntaxRefusedExit(code int32) int32 {
	switch code {
	case TimeBudgetExitCode:
		return TimeBudgetSyntaxExitCode
	case StepBudgetExitCode:
		return StepBudgetSyntaxExitCode
	}
	return SyntaxInvalidExitCode
}

// GenerationEndedStepBudget is the bounded marker a captured candidate carries
// when its generation ended on the step budget. It is evaluation data only:
// verification, review, publication and merge never read it, and it grants
// nothing.
const GenerationEndedStepBudget = "step-budget"

// GenerationEndedTimeBudget is the same marker for a generation that ended on
// its time budget (TimeBudgetExitCode).
const GenerationEndedTimeBudget = "time-budget"

// GenerationEndedLivelock is the same marker for a generation SCC ended on
// its livelock detection (LivelockExitCode).
const GenerationEndedLivelock = "livelock"

// GenerationEndedModelFailure is the same marker for a generation the
// launcher stopped after its model call failed (ModelFailureExitCode).
const GenerationEndedModelFailure = "model-failure"

// GenerationEndedUnbuiltFinalEdit is the same marker for a generation that
// finished with an edit no passing build_test run covered
// (UnbuiltFinalEditExitCode).
const GenerationEndedUnbuiltFinalEdit = "unbuilt-final-edit"

// GenerationEnded is the marker of an exported nonzero exit code
// (ExportedExitCode, or ModelFailureExitCode), or "" for any other.
func GenerationEnded(code int32) string {
	switch code {
	case StepBudgetExitCode:
		return GenerationEndedStepBudget
	case TimeBudgetExitCode:
		return GenerationEndedTimeBudget
	case LivelockExitCode:
		return GenerationEndedLivelock
	case ModelFailureExitCode:
		return GenerationEndedModelFailure
	case UnbuiltFinalEditExitCode:
		return GenerationEndedUnbuiltFinalEdit
	}
	return ""
}

type Identity struct {
	Mode   uint32 `json:"mode"`
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}
type Change struct {
	Path   string                `json:"path"`
	Before *Identity             `json:"before"`
	After  *workspacebundle.File `json:"after"`
}
type Delta struct {
	Version             string   `json:"version"`
	SourceSHA           string   `json:"sourceSHA"`
	SourceTreeSHA256    string   `json:"sourceTreeSHA256"`
	CandidateTreeSHA256 string   `json:"candidateTreeSHA256"`
	Changes             []Change `json:"changes"`
}

func identity(f workspacebundle.File) Identity {
	return Identity{f.Mode, len(f.Data), workspacebundle.Digest(f.Data)}
}
func clone(f workspacebundle.File) workspacebundle.File {
	f.Data = append([]byte{}, f.Data...)
	return f
}
func (d Delta) valid() bool {
	if d.Version != Version || !workspacebundle.ValidSourceSHA(d.SourceSHA) ||
		!workspacebundle.ValidDigest(d.SourceTreeSHA256) || !workspacebundle.ValidDigest(d.CandidateTreeSHA256) ||
		d.SourceTreeSHA256 == d.CandidateTreeSHA256 || len(d.Changes) < 1 || len(d.Changes) > MaxChanges {
		return false
	}
	previous := ""
	for _, change := range d.Changes {
		if !workspacebundle.ValidPath(change.Path) || change.Path <= previous || (change.Before == nil && change.After == nil) {
			return false
		}
		previous = change.Path
		if change.Before != nil && ((change.Before.Mode != 0644 && change.Before.Mode != 0755) || change.Before.Bytes < 0 || change.Before.Bytes > workspacebundle.MaxFileBytes || !workspacebundle.ValidDigest(change.Before.SHA256)) {
			return false
		}
		if change.After != nil {
			if change.After.Path != change.Path || (workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: d.SourceSHA, Files: []workspacebundle.File{*change.After}}).Validate() != nil {
				return false
			}
			if change.Before != nil && *change.Before == identity(*change.After) {
				return false
			}
		}
	}
	return true
}

func Encode(d Delta) ([]byte, error) {
	if !d.valid() {
		return nil, ErrInvalid
	}
	raw, err := json.Marshal(d)
	if err != nil || len(raw) > MaxBytes {
		return nil, ErrInvalid
	}
	return raw, nil
}
func Decode(raw []byte) (Delta, error) {
	var d Delta
	if len(raw) == 0 || len(raw) > MaxBytes || authority.DecodeStrict(raw, &d) != nil || !d.valid() {
		return Delta{}, ErrInvalid
	}
	// Persist one canonical representation, including sorted changes and exact
	// JSON field shape. Duplicate keys/unknown fields were already rejected.
	canonical, err := Encode(d)
	if err != nil || !bytes.Equal(canonical, raw) {
		return Delta{}, ErrInvalid
	}
	return d, nil
}

func Build(source, result workspacebundle.Bundle) (Delta, error) {
	if source.Validate() != nil || result.Validate() != nil || source.SourceSHA != result.SourceSHA {
		return Delta{}, ErrInvalid
	}
	d := Delta{Version: Version, SourceSHA: source.SourceSHA}
	d.SourceTreeSHA256, _ = source.TreeDigest()
	d.CandidateTreeSHA256, _ = result.TreeDigest()
	before, after := map[string]workspacebundle.File{}, map[string]workspacebundle.File{}
	paths := map[string]bool{}
	for _, f := range source.Files {
		before[f.Path] = f
		paths[f.Path] = true
	}
	for _, f := range result.Files {
		after[f.Path] = f
		paths[f.Path] = true
	}
	ordered := make([]string, 0, len(paths))
	for path := range paths {
		ordered = append(ordered, path)
	}
	sort.Strings(ordered)
	for _, path := range ordered {
		a, aok := before[path]
		b, bok := after[path]
		if aok && bok && a.Mode == b.Mode && bytes.Equal(a.Data, b.Data) {
			continue
		}
		change := Change{Path: path}
		if aok {
			id := identity(a)
			change.Before = &id
		}
		if bok {
			copied := clone(b)
			change.After = &copied
		}
		d.Changes = append(d.Changes, change)
		if len(d.Changes) > MaxChanges {
			return Delta{}, ErrInvalid
		}
	}
	if _, err := Encode(d); err != nil {
		return Delta{}, ErrInvalid
	}
	return d, nil
}

// Apply independently reconstructs every file and mode from the exact base.
// It never reads a filesystem or runs repository-supplied commands.
func Apply(source workspacebundle.Bundle, d Delta) (workspacebundle.Bundle, error) {
	if source.Validate() != nil || source.SourceSHA != d.SourceSHA {
		return workspacebundle.Bundle{}, ErrInvalid
	}
	if _, err := Encode(d); err != nil {
		return workspacebundle.Bundle{}, ErrInvalid
	}
	tree, _ := source.TreeDigest()
	if tree != d.SourceTreeSHA256 {
		return workspacebundle.Bundle{}, ErrInvalid
	}
	files := map[string]workspacebundle.File{}
	for _, f := range source.Files {
		files[f.Path] = clone(f)
	}
	for _, change := range d.Changes {
		old, exists := files[change.Path]
		if (change.Before == nil && exists) || (change.Before != nil && (!exists || *change.Before != identity(old))) {
			return workspacebundle.Bundle{}, ErrInvalid
		}
		if change.After == nil {
			delete(files, change.Path)
		} else {
			files[change.Path] = clone(*change.After)
		}
	}
	result := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: source.SourceSHA, Files: []workspacebundle.File{}}
	for _, f := range files {
		result.Files = append(result.Files, f)
	}
	sort.Slice(result.Files, func(i, j int) bool { return result.Files[i].Path < result.Files[j].Path })
	tree, err := result.TreeDigest()
	if err != nil || tree != d.CandidateTreeSHA256 {
		return workspacebundle.Bundle{}, ErrInvalid
	}
	return result, nil
}
