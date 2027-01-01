package verificationflow

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

// cleanupAfter is a failed cleanup that followed a stop at stage. It unwraps
// only to the cleanup failure, so a refusal it follows still counts as
// uncertain, as before.
type cleanupAfter struct {
	cause  error
	stage  string
	detail string // the stop's container detail (testsDetailOf), kept for the log
}

func (e cleanupAfter) Error() string { return e.cause.Error() }
func (e cleanupAfter) Unwrap() error { return e.cause }

// DiagnosticStage is bounded controller metadata, never API or candidate output.
func DiagnosticStage(err error) string {
	var after cleanupAfter
	if errors.As(err, &after) && knownStage(after.stage) && after.stage != "cleanup" {
		return "cleanup-after-" + after.stage
	}
	var controlled ControllerError
	if errors.As(err, &controlled) && knownStage(controlled.Stage) {
		if reason := podtransport.RuntimeClassStopReason(err); controlled.Stage == "sandbox-runtime-class" && reason != "" {
			return controlled.Stage + "-" + reason
		}
		return controlled.Stage
	}
	// A refusal is a correct verdict on the candidate, not a controller
	// fault: name it, with its reason only when that is a known constant.
	var refused DecisionError
	if errors.As(err, &refused) {
		if refused.Infrastructure() {
			// Not a verdict: the reason names what the operator must fix.
			return refused.Reason
		}
		if refused.AlreadySatisfied() {
			// A recorded refusal, but its reason names an outcome, not a
			// defect of the candidate (issue #1100).
			return refused.Reason
		}
		if refusalReason(refused.Reason) {
			return "refused-" + refused.Reason
		}
		return "refused"
	}
	return "unknown"
}

// sourceStage names a source failure. Each stops the run like any other
// source failure; the name tells an operator what to do: wait for the forge's
// rate limit, or repair the installation's read credential (rejected by the
// forge, or missing, malformed or bound to another repository). A credential
// failure never falls back to an anonymous read.
func sourceStage(err error) string {
	switch {
	case sourcefetch.RateLimited(err):
		return "source-rate-limited"
	case sourcefetch.CredentialRejected(err):
		return "source-credential-rejected"
	case sourcefetch.CredentialInvalid(err):
		return "source-credential-invalid"
	}
	return "source"
}

// refusalReason bounds the decision reasons the log may name: the repository
// test rules and the candidate baseline.
func refusalReason(reason string) bool {
	switch reason {
	case "incomplete-evidence", "invalid-delta", "harness-changed", "test-deleted", "no-test-change", "uncertain",
		"candidate-failed", "no-cross-report", "regression", "no-failing-test", "baseline-failing",
		SecretRefusal, "candidate-analysis", project.OutOfPublicationScope, project.DeltaTooLarge, project.AlreadySatisfied,
		project.ModuleMismatch:
		return true
	}
	return false
}

// stopDecision is the decide reason recorded with a stop (store
// StopVerificationWithDecision): the refusal's reason when the stop is a
// decision refusal ("comparison-failed") and the reason is a known constant,
// the infrastructure reason when the stop is the uncertain stop of an
// infrastructure decision (repositorytests.InfrastructureReason, schema 69,
// issue #1092), otherwise none. An uncertain stop never names a refusal's
// decision, even when a refusal preceded it (its claim lapsed before the
// refusal was recorded).
func stopDecision(reason string, refused DecisionError) string {
	switch {
	case reason == "comparison-failed" && refusalReason(refused.Reason):
		return refused.Reason
	case reason == "uncertain" && refused.Infrastructure():
		return refused.Reason
	}
	return ""
}

// stopDetail is the already-satisfied detail recorded with a refusal's stop
// record (store.VerificationStopDetail, schema 79, issue #1371): the
// independent reviewer's outcome and the evidence kind of a
// "no-failing-test" refusal that an unconfirmed already-satisfied decision
// led to (unconfirmedAlreadySatisfied), or of a confirmed already-satisfied
// refusal; the same values reviewDetail prints in the stop log. Any other
// stop records none. Stop feedback reads it to tell the author that tests
// for the criteria already pass on the current code.
func stopDetail(reason string, refused DecisionError) store.VerificationStopDetail {
	if reason != "comparison-failed" || (refused.Reason != "no-failing-test" && refused.Reason != repositorytests.AlreadySatisfied) {
		return store.VerificationStopDetail{}
	}
	detail := store.VerificationStopDetail{}
	switch refused.Review {
	case ReviewConfirmed, ReviewDisagreed, ReviewUncertain, ReviewNotAsked:
		detail.Review = refused.Review
	default:
		return store.VerificationStopDetail{}
	}
	switch refused.Evidence {
	case repositorytests.EvidenceNewTests, repositorytests.EvidenceModifiedFiles:
		detail.Evidence = refused.Evidence
	}
	return detail
}

// verificationStopper records a plain stop (store.DB).
type verificationStopper interface {
	StopVerificationWithDetail(ctx context.Context, c store.VerificationClaim, reason, decision string, detail store.VerificationStopDetail) error
}

// stopVerification records a stop without a failure record: a decision
// refusal with its decide reason (and its already-satisfied detail,
// stopDetail), an infrastructure stop with its reason, or
// any other stop. A refusal or infrastructure stop that can no longer be
// recorded with its decision (the claim lapsed between the check and the
// update) is recorded again as a plain uncertain stop, without a decision.
// On a schema before 69 the store's savepoint swallows the refused record
// insert instead, so the stop commits with its reason but its whole stop
// record — the stop time as well as the decision — is absent, exactly as
// for every stop before 0050: readers fall back to the request's recorded
// times.
func stopVerification(ctx context.Context, db verificationStopper, claim store.VerificationClaim, reason string, refused DecisionError) {
	decision := stopDecision(reason, refused)
	if db.StopVerificationWithDetail(ctx, claim, reason, decision, stopDetail(reason, refused)) != nil && (reason != "uncertain" || decision != "") {
		_ = db.StopVerificationWithDetail(ctx, claim, "uncertain", "", store.VerificationStopDetail{})
	}
}

// RefusalDetail is the bounded detail of a secret refusal for the stop log,
// for example "rule=github-token class=code", or "" for any other error. It
// never carries the matched text or the path.
func RefusalDetail(err error) string {
	var refused DecisionError
	if !errors.As(err, &refused) || refused.Reason != SecretRefusal ||
		!secretscan.KnownRule(refused.Secret.Rule) || !secretscan.KnownClass(refused.Secret.PathClass) {
		return ""
	}
	return "rule=" + refused.Secret.Rule + " class=" + refused.Secret.PathClass
}

// killDetail is the bounded detail of an infrastructure kill stop (issue
// #1303, #1832): the killed run, its repetition, and the last observed
// progress percentage when known, for example
// "run=baseline repetition=1 progress=49%", or "" for any other error.
func killDetail(err error) string {
	var refused DecisionError
	if !errors.As(err, &refused) || (refused.Reason != repositorytests.VerificationTimeout && refused.Reason != repositorytests.VerificationOutOfMemory) ||
		refused.Repetition < 1 || refused.Repetition > 3 {
		return ""
	}
	switch refused.Run {
	case repositorytests.RunBaseline, repositorytests.RunCross, repositorytests.RunCandidate:
		detail := "run=" + refused.Run + " repetition=" + strconv.Itoa(refused.Repetition)
		if refused.Progress != nil && *refused.Progress >= 0 && *refused.Progress <= 100 {
			detail += " progress=" + strconv.Itoa(*refused.Progress) + "%"
		}
		return detail
	}
	return ""
}

// analysisDetail is the bounded detail of a candidate-analysis refusal
// (issue #1872): each new analysis failure's manifest index and exit code,
// for example "analysis=commands[0]:exit=1,commands[1]:exit=1", or "" for
// any other error. Only integers from the evidence; never command output.
func analysisDetail(err error) string {
	var refused DecisionError
	if !errors.As(err, &refused) || refused.Reason != repositorytests.CandidateAnalysis || len(refused.Analysis) == 0 ||
		len(refused.Analysis) > project.MaxAnalysisCommands {
		return ""
	}
	parts := make([]string, 0, len(refused.Analysis))
	for _, a := range refused.Analysis {
		if a.Command < 0 || a.Command >= project.MaxAnalysisCommands || a.ExitCode < 1 || a.ExitCode > 255 {
			return ""
		}
		parts = append(parts, "commands["+strconv.Itoa(a.Command)+"]:exit="+strconv.Itoa(a.ExitCode))
	}
	return "analysis=" + strings.Join(parts, ",")
}

// harnessDetail is the bounded detail of a harness-changed refusal, for
// example "harness=dependency-key-file", or "" for any other error.
func harnessDetail(err error) string {
	var refused DecisionError
	if !errors.As(err, &refused) || refused.Reason != "harness-changed" {
		return ""
	}
	switch refused.Harness {
	case repositorytests.HarnessGlob, repositorytests.HarnessDependencyKeyFile:
		return "harness=" + refused.Harness
	}
	return ""
}

// testsStop is a repository-tests run stop (a ControllerError) with the
// container role and condition of the observation that failed (see
// podtransport.TestsDetail). It unwraps to the ControllerError, so the stop,
// its stage and its metric are exactly as before; the detail only refines
// the stop log.
type testsStop struct {
	cause  error
	detail string
}

func (e testsStop) Error() string { return e.cause.Error() }
func (e testsStop) Unwrap() error { return e.cause }

// withTestsDetail attaches the failed observation's container detail, when
// it has one, to the stop it caused.
func withTestsDetail(stop ControllerError, observed error) error {
	if detail := podtransport.TestsDetail(observed); detail != "" {
		return testsStop{cause: stop, detail: detail}
	}
	return stop
}

// TestsStopForTest is the stop the controller returns at stage for a failed
// repository-tests observation, for other packages' end-to-end log tests.
func TestsStopForTest(stage string, observed error) error {
	return withTestsDetail(ControllerError{stage}, observed)
}

// testsDetailOf returns the container detail a stop carries, or "".
func testsDetailOf(err error) string {
	var stop testsStop
	if errors.As(err, &stop) {
		return stop.detail
	}
	return ""
}

// StopDetail is the bounded detail the stop log appends to the stage: a
// secret refusal's rule and path class (RefusalDetail), a harness-changed
// refusal's kind (harnessDetail), a candidate-analysis refusal's failed
// command indexes and exit codes (analysisDetail), an infrastructure kill stop's run
// (killDetail), or, for a stage
// ending in observe-container, observe-service or observe-phase (also after a failed
// cleanup), the container role and condition, for example "tests:oom-killed"
// in "tests-observe-container tests:oom-killed", or with the runner's own
// failure code, "tests:exit-nonzero:services-not-ready". Otherwise "". Every
// value is a known constant; no pod-provided text is ever included (a runner
// code is accepted only when it exactly matches the enumeration).
func StopDetail(err error) string {
	if detail := RefusalDetail(err); detail != "" {
		return detail
	}
	if detail := harnessDetail(err); detail != "" {
		return detail
	}
	if detail := analysisDetail(err); detail != "" {
		return detail
	}
	if detail := reviewDetail(err); detail != "" {
		return detail
	}
	if detail := killDetail(err); detail != "" {
		return detail
	}
	stage := DiagnosticStage(err)
	if !strings.HasSuffix(stage, "-observe-container") && !strings.HasSuffix(stage, "-observe-service") && !strings.HasSuffix(stage, "-observe-phase") {
		return ""
	}
	detail := testsDetailOf(err)
	var after cleanupAfter
	if errors.As(err, &after) {
		detail = after.detail
	}
	if !podtransport.KnownTestsDetail(detail) {
		return ""
	}
	return detail
}

// RunDiagnostic is one failed repository-tests run's operator-only detail:
// Text is its output excerpt, untrusted repository text sanitized by the
// runner and again by runDiagnostics. Failed is set instead for the cross
// run, which never carries an excerpt (repositorytests.Diagnoses): the
// sorted digests of the tests its report shows failed — digests, never
// names, and bounded by MaxTests — so an operator can confirm a
// "no-failing-test" refusal (issues #1317, #1321): which tests failed on
// the base code with the candidate's test files and the summary discarded
// as noise.
type RunDiagnostic struct {
	Run        string // baseline, cross or candidate
	Repetition int    // 1-based, for the candidate's repeated runs
	ExitCode   int
	Text       string   // the output excerpt
	Failed     []string // the cross run's failed test digests, sorted
	// CollectionErrors is how many of Failed are pytest collection errors
	// (repositorytests.Run.CollectionErrorModules, issue #1870): a test module
	// that did not import on the base code. A count, never a name.
	CollectionErrors int
}

// stopMarker is the phrase stop lines carry, in any case and spacing.
var stopMarker = regexp.MustCompile(`(?i)stopped\s+safely`)

// maxListedFailures bounds the failed= line: it lists at most this many
// digests, then how many more, so one log record stays small (MaxTests
// digests could otherwise make it about 530 KB at 8192 cases).
const maxListedFailures = 16

// maxRunDiagnostics bounds the excerpts of one refusal: the baseline, the
// cross run and every candidate repetition.
const maxRunDiagnostics = 1 + 1 + 3

// compareRuns is the repository-tests controller's results and comparison
// stages: it collects every run's result lines in run order (collect also
// renews and fences), decides, and returns the decision, each run's result
// digest by ledger kind, and, for a refusal recorded under current
// authority, the DecisionError with the failed runs' operator-only excerpts.
// setStage follows the stage the controller reports on a stop.
func compareRuns(v project.Verification, changes []repositorytests.Change, collect func(run string) ([]repositorytests.Run, []byte, error),
	fence func() error, setStage func(string)) (repositorytests.Decision, map[string]string, error) {
	return compareRunsWith(v, changes, repositorytests.Policy{}, false, collect, fence, setStage)
}

// compareRunsWith is compareRuns under the installation's verification
// policy; overlay reports that the candidate runs mounted a sealed
// dependency overlay (repositorytests.Evidence.Overlay).
func compareRunsWith(v project.Verification, changes []repositorytests.Change, policy repositorytests.Policy, overlay bool,
	collect func(run string) ([]repositorytests.Run, []byte, error), fence func() error, setStage func(string)) (repositorytests.Decision, map[string]string, error) {
	setStage("results")
	results := map[string][]repositorytests.Run{}
	logs := map[string]string{}
	for _, run := range repositorytests.RunNames() {
		runs, raw, e := collect(run)
		if e != nil || len(runs) == 0 {
			return repositorytests.Decision{}, nil, ControllerError{"results"}
		}
		results[run], logs[repositorytests.LedgerKind(run)] = runs, authority.Digest(raw)
	}
	setStage("comparison")
	decision := repositorytests.DecideWith(v, repositorytests.Evidence{Baseline: results[repositorytests.RunBaseline][0], Cross: results[repositorytests.RunCross][0],
		Candidate: results[repositorytests.RunCandidate], Changes: changes, Overlay: overlay}, policy)
	if !decision.Passed {
		// A refusal is recorded only under current authority.
		if fence() != nil {
			return decision, nil, ControllerError{"authority"}
		}
		refused := decisionRefusal(decision.Reason, v, results)
		if decision.Reason == "harness-changed" {
			// The log names which kind of harness change it was: a
			// dependency key file whose change is not an accepted version
			// update reads very differently from a changed harness glob.
			refused.Harness = repositorytests.HarnessKind(v, changes)
		}
		if decision.Reason == repositorytests.VerificationTimeout || decision.Reason == repositorytests.VerificationOutOfMemory {
			// The log names which run was killed and its progress (issues #1303, #1832).
			_, refused.Run, refused.Repetition = repositorytests.InfrastructureStop(repositorytests.Evidence{Baseline: results[repositorytests.RunBaseline][0],
				Cross: results[repositorytests.RunCross][0], Candidate: results[repositorytests.RunCandidate]})
			if runs := results[refused.Run]; refused.Repetition >= 1 && refused.Repetition <= len(runs) {
				killed := runs[refused.Repetition-1]
				if killed.Progress != nil {
					p := *killed.Progress
					refused.Progress = &p
				} else if p, ok := repositorytests.DiagnosticProgress(killed.Diagnostic); ok {
					refused.Progress = &p
				}
			}
		}
		// Only a candidate failure (every repetition agreed on the exit code
		// and test statuses, or Decide would have said uncertain) carries a
		// failure summary, and only one its runner was asked for and that is
		// well formed.
		// The summary is taken from the first candidate repetition. Entries
		// with a manifest secret or a credential-shaped part are dropped
		// again here (the runner already drops them).
		if failure := results[repositorytests.RunCandidate][0].Failure; decision.Reason == store.VerificationFailureReason && failure != nil && repositorytests.ValidFailureSummary(*failure) {
			filtered := repositorytests.FilterFailureSummary(*failure, repositorytests.SecretLiterals(v.Env))
			refused.Failure, refused.CandidateResultSHA256 = &filtered, logs[repositorytests.LedgerKind(repositorytests.RunCandidate)]
		} else if repair.MissingTestsRefusal(decision.Reason) {
			// A missing-tests refusal carries the empty summary: its repair
			// (only with verification repair enabled; failureToRecord) gets
			// fixed feedback, never anything read from the runs.
			empty := failuresummary.Empty()
			refused.Failure, refused.CandidateResultSHA256 = &empty, logs[repositorytests.LedgerKind(repositorytests.RunCandidate)]
		} else if decision.Reason == repositorytests.CandidateAnalysis {
			// The operator log names each new analysis failure's command
			// index and exit code (issue #1872). With failure summaries
			// the refusal also carries the analysis summary its repair
			// reads (only with verification repair enabled;
			// failureToRecord): the same commands and exit codes, and the
			// known tool's locations in files the candidate changed.
			baseline, first := results[repositorytests.RunBaseline][0], results[repositorytests.RunCandidate][0]
			refused.Analysis = repositorytests.AnalysisExits(v, baseline, first)
			if summary, ok := repositorytests.AnalysisSummary(v, baseline, first, changes, repositorytests.SecretLiterals(v.Env)); ok {
				refused.Failure, refused.CandidateResultSHA256 = &summary, logs[repositorytests.LedgerKind(repositorytests.RunCandidate)]
			}
		} else if decision.Reason == repositorytests.AlreadySatisfied {
			// No failure record (so never repaired as it stands), but the
			// candidate result digest an unconfirmed stop of modified-file
			// evidence needs to record the repairable "no-failing-test"
			// (unconfirmedAlreadySatisfied, issue #1337), and the evidence
			// kind that decides it.
			refused.CandidateResultSHA256 = logs[repositorytests.LedgerKind(repositorytests.RunCandidate)]
			refused.Evidence = decision.Summary.AlreadySatisfiedEvidence
		}
		return decision, nil, refused
	}
	return decision, logs, nil
}

// decisionRefusal is the refusal of a failed decision, with the failed runs'
// operator-only excerpts.
func decisionRefusal(reason string, v project.Verification, results map[string][]repositorytests.Run) DecisionError {
	return DecisionError{Reason: reason, Diagnostics: runDiagnostics(v, results)}
}

// runDiagnostics collects the failed runs' operator-only detail, in run
// order: the output excerpts of the runs the runner diagnoses, sanitized
// again with the manifest's secret-named env values, and the cross run's
// failed test digests. Only the runs the runner diagnoses carry an
// excerpt: the cross run never has one, and one there is ignored.
func runDiagnostics(v project.Verification, results map[string][]repositorytests.Run) []RunDiagnostic {
	literals := repositorytests.SecretLiterals(v.Env)
	var out []RunDiagnostic
	for _, name := range repositorytests.RunNames() {
		if !repositorytests.Diagnoses(name) {
			// The cross run reports no excerpt; its failed test digests
			// name a "no-failing-test" refusal's discarded evidence
			// (issue #1321).
			for i, run := range results[name] {
				if failed := failedTests(run.Tests); len(failed) > 0 && len(out) < maxRunDiagnostics {
					out = append(out, RunDiagnostic{Run: name, Repetition: i + 1, ExitCode: run.ExitCode, Failed: failed,
						CollectionErrors: len(run.CollectionErrorModules)})
				}
			}
			continue
		}
		for i, run := range results[name] {
			if run.ExitCode == 0 || len(out) == maxRunDiagnostics {
				continue
			}
			if text := repositorytests.SanitizeDiagnostic(run.Diagnostic, literals); text != "" {
				out = append(out, RunDiagnostic{Run: name, Repetition: i + 1, ExitCode: run.ExitCode, Text: text})
			}
		}
	}
	return out
}

// failedTests returns, sorted, the digests of a run's failed tests.
func failedTests(tests map[string]string) []string {
	var out []string
	for id, status := range tests {
		if status == repositorytests.Fail {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// OperatorDiagnostics renders a refusal's run details as log lines, one per
// failed run, for example
//
//	run=baseline repetition=1 exitCode=1 output="[ERROR] ...\n..."
//	run=cross repetition=1 exitCode=1 failed="<digest> <digest>"
//	run=cross repetition=1 exitCode=1 failed="<16 digests> (+N more)"
//	run=cross repetition=1 exitCode=2 failed="<digest>" collectionErrors=1
//
// The excerpt and the digest list are Go-quoted, so each stays on one line
// and cannot forge another log record. Any other error
// has none. The lines never say "stopped safely", not even inside the
// excerpt, so tools that collect stop lines into reports
// (tools/evaluation/run_battery.py) never pick up repository output.
func OperatorDiagnostics(err error) []string {
	var refused DecisionError
	if !errors.As(err, &refused) {
		return nil
	}
	lines := make([]string, 0, len(refused.Diagnostics))
	for _, d := range refused.Diagnostics {
		if len(d.Failed) > 0 {
			listed := d.Failed
			suffix := ""
			if len(listed) > maxListedFailures {
				suffix = " (+" + strconv.Itoa(len(listed)-maxListedFailures) + " more)"
				listed = listed[:maxListedFailures]
			}
			line := "run=" + d.Run + " repetition=" + strconv.Itoa(d.Repetition) + " exitCode=" + strconv.Itoa(d.ExitCode) +
				" failed=" + strconv.Quote(strings.Join(listed, " ")+suffix)
			if d.CollectionErrors > 0 {
				// Issue #1870: which failures are test modules that did
				// not import on the base code, by count.
				line += " collectionErrors=" + strconv.Itoa(d.CollectionErrors)
			}
			lines = append(lines, line)
			continue
		}
		lines = append(lines, "run="+d.Run+" repetition="+strconv.Itoa(d.Repetition)+" exitCode="+strconv.Itoa(d.ExitCode)+
			" output="+strconv.Quote(stopMarker.ReplaceAllString(d.Text, "stopped-safely")))
	}
	return lines
}

// createStop names which step of creating a verification resource failed.
// Every value still stops the run the same way; it only refines the log.
type createStop struct{ step string }

func (e createStop) Error() string { return verification.ErrVerification.Error() }

func createStage(stage string, err error) string {
	var stop createStop
	if errors.As(err, &stop) {
		return stage + "-" + stop.step
	}
	return stage
}

// testsStage refines a repository-tests run stage with the bounded
// observation or import step that failed, for example
// candidate-import-transfer-timeout.
func testsStage(stage string, err error) string {
	if step := podtransport.TestsStep(err); step != "" {
		return stage + "-" + step
	}
	return stage
}

func knownStage(stage string) bool {
	// A renewal or fence stop names its cause (issue #1861).
	if base, ok := renewalBase(stage); ok {
		return renewalStageBase(base)
	}
	switch stage {
	case "source-rate-limited", "source-credential-rejected", "source-credential-invalid", "sandbox-runtime-class", "runs-deadline", "runs-renew", "runs-context",
		verificationWindowStage, string(stopDependencyKey), string(stopDependencyUnavailable), "already-satisfied-review-renew":
		return true
	}
	if base, step, ok := strings.Cut(stage, "-"); ok {
		switch base {
		case "config", "baseline", "candidate", "reference", "tests":
			switch step {
			case "fence", "ledger", "create", "acknowledge":
				return true
			}
			if reason, ok := strings.CutPrefix(step, "refused-"); ok && podtransport.KnownCreateRefusal(reason) {
				return true
			}
		}
		switch base {
		case "baseline", "candidate", "tests":
			// Repository-tests run steps.
			switch step {
			case "import-renew", "import-fence", "unimported-success":
				return true
			}
			return podtransport.KnownTestsStep(step)
		}
		return false
	}
	switch stage {
	case "configuration", "authority", "request", "claim", "source", "recipe", "config", "baseline", "candidate", "reference", "tests", "results", "comparison", "cleanup", "commit", "expiry", "queue", "rejection":
		return true
	}
	return false
}
