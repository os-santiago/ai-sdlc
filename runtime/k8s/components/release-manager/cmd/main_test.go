package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailure"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailureflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Only a claimed publication or merge attempt is a delivery; idle and
// standing quarantine states, polled every cycle, are not counted.
func TestDeliveriesCountOnlyAttemptOutcomes(t *testing.T) {
	for state, outcome := range map[string]string{
		"pull-request-published": "published", "publication-stopped": "publication-stopped",
		"merge-complete": "merged", "merge-stopped": "merge-stopped", mergeflow.StateRequiredCheckFailed: "required-check-failed",
		mergeflow.StateNonRequiredCheckInfraFailure: "non-required-check-infra-failure", mergeflow.StateNonRequiredCheckFailed: "non-required-check-failed",
	} {
		before, _ := metrics.Default.Sample("ai_sdlc_deliveries_total", outcome)
		countDelivery(state)
		if after, _ := metrics.Default.Sample("ai_sdlc_deliveries_total", outcome); after != before+1 {
			t.Fatal(state)
		}
	}
	for _, state := range []string{"", "publication-idle", "publication-quarantined", "publication-reconciled", "merge-quarantined", "merge-reconciled", "merge-waiting-for-checks", "merge-waiting-for-review-threads", "merge-authority-denied", "merge-pull-request-closed", "merge-pull-request-merged-outside"} {
		if deliveryOutcome(state) != "" {
			t.Fatal("standing state counted", state)
		}
	}
	for _, state := range mergeflow.WaitStates() {
		if deliveryOutcome(state) != "" {
			t.Fatal("wait counted as a delivery", state)
		}
	}
	for _, outcome := range metrics.DeliveryOutcomes {
		found := false
		for _, state := range []string{"pull-request-published", "publication-stopped", "merge-complete", "merge-stopped", mergeflow.StateRequiredCheckFailed, mergeflow.StateInfraRetry, mergeflow.StateNonRequiredCheckInfraFailure, mergeflow.StateNonRequiredCheckFailed} {
			found = found || deliveryOutcome(state) == outcome
		}
		if !found {
			t.Fatal("documented outcome never produced", outcome)
		}
	}
}

// The infrastructure retry line names only fixed values: an unknown state,
// signature or cause is "unknown", never echoed.
func TestInfraRetryLineIsBounded(t *testing.T) {
	for _, c := range []struct {
		o    mergeflow.InfraOutcome
		want string
	}{
		{mergeflow.InfraOutcome{PullRequest: 98, State: "rerun-requested", Signature: "registry-rate-limit"}, "merge infrastructure retry: rerun-requested pull_request=98 signature=registry-rate-limit"},
		{mergeflow.InfraOutcome{PullRequest: 98, State: "rerun-failed", Signature: "registry-rate-limit", Cause: "permission-actions-write"}, "merge infrastructure retry: rerun-failed pull_request=98 signature=registry-rate-limit cause=permission-actions-write"},
		{mergeflow.InfraOutcome{PullRequest: 7, State: "not-infrastructure", Cause: "no-signature"}, "merge infrastructure retry: not-infrastructure pull_request=7 cause=no-signature"},
		{mergeflow.InfraOutcome{PullRequest: 98, State: "infra-retry-exhausted", Signature: "registry-rate-limit"}, "merge infrastructure retry: infra-retry-exhausted pull_request=98 signature=registry-rate-limit"},
		{mergeflow.InfraOutcome{PullRequest: 7, State: "toomanyrequests: log text", Signature: "log text", Cause: "token"}, "merge infrastructure retry: unknown pull_request=7 signature=unknown cause=unknown"},
		// Issues #1589 and #1502: Maven Central's 429 on a check that is
		// not required, whose CodeQL default-setup run cannot be re-run.
		{mergeflow.InfraOutcome{PullRequest: 116, State: "rerun-failed", Signature: "artifact-transfer", Cause: "not-retryable", NonRequired: true}, "merge infrastructure retry: rerun-failed pull_request=116 signature=artifact-transfer cause=not-retryable checks=non-required"},
		{mergeflow.InfraOutcome{PullRequest: 116, State: "non-required-wait", Cause: "no-signature", NonRequired: true}, "merge infrastructure retry: non-required-wait pull_request=116 cause=no-signature checks=non-required"},
	} {
		if got := infraRetryLine(c.o); got != c.want {
			t.Errorf("infraRetryLine(%+v) = %q, want %q", c.o, got, c.want)
		}
	}
	for _, state := range []string{mergeflow.StateInfraRetryWaiting, mergeflow.StateNonRequiredCheckWaiting} {
		if deliveryOutcome(state) != "" {
			t.Fatal("infrastructure wait counted as a delivery", state)
		}
	}
}

// A stopped merge run names its bounded stage; nothing else is echoed.
func TestMergeStopLineNamesTheStage(t *testing.T) {
	for _, c := range []struct {
		state string
		err   error
		want  string
	}{
		{"merge-stopped", mergeflow.StopError{Stage: "gate-changed-checks"}, "merge reconciliation stopped safely: merge-stopped stage=gate-changed-checks"},
		{"merge-stopped", errors.New("forge body"), "merge reconciliation stopped safely: merge-stopped stage=unknown"},
		{"merge-stopped", mergeflow.StopError{Stage: "gate-unavailable", Exhausted: true}, "merge reconciliation stopped safely: merge-stopped stage=gate-unavailable attempts=exhausted"},
		{"merge-quarantined", mergeflow.ErrMerge, "merge reconciliation stopped safely: merge-quarantined"},
		// A gate that refused the pull request names the check (issue #1505).
		{"merge-observation-unavailable", mergeflow.ObservationError{PullRequest: 7, Gate: "head-parent-mismatch"}, "merge reconciliation stopped safely: merge-observation-unavailable pull_request=7 gate=head-parent-mismatch"},
		{"merge-observation-unavailable", mergeflow.ObservationError{PullRequest: 7, Gate: "unavailable"}, "merge reconciliation stopped safely: merge-observation-unavailable pull_request=7 gate=unavailable"},
		{"merge-observation-unavailable", mergeflow.ObservationError{PullRequest: 7, Gate: "forge body"}, "merge reconciliation stopped safely: merge-observation-unavailable pull_request=7 gate=unknown"},
		{"merge-observation-unavailable", mergeflow.ErrMerge, "merge reconciliation stopped safely: merge-observation-unavailable"},
		{"merge-stopped", mergeflow.StopError{Stage: "gate-unavailable", Gate: "checks-changed"}, "merge reconciliation stopped safely: merge-stopped stage=gate-unavailable gate=checks-changed"},
	} {
		if got := mergeStopLine(c.state, c.err); got != c.want {
			t.Errorf("mergeStopLine(%q) = %q, want %q", c.state, got, c.want)
		}
	}
}

// A wait names the pull request, every blocker and the thread count; nothing
// else is echoed, and a state that is not the reported wait adds nothing.
func TestMergeStateLineNamesTheBlockers(t *testing.T) {
	threads := &mergeflow.Wait{State: "merge-waiting-for-review-threads", PullRequest: 11, Reasons: []string{"review-threads-unresolved", "native-merge-not-ready"}, UnresolvedThreads: 1}
	for _, c := range []struct {
		state string
		wait  *mergeflow.Wait
		want  string
	}{
		{"merge-waiting-for-review-threads", threads, "merge reconciliation: merge-waiting-for-review-threads pull_request=11 reasons=review-threads-unresolved,native-merge-not-ready unresolved_threads=1"},
		{"merge-waiting-for-checks", &mergeflow.Wait{State: "merge-waiting-for-checks", PullRequest: 7, Reasons: []string{"checks-not-passed"}}, "merge reconciliation: merge-waiting-for-checks pull_request=7 reasons=checks-not-passed"},
		{"merge-reconciled", nil, "merge reconciliation: merge-reconciled"},
		{"merge-complete", threads, "merge reconciliation: merge-complete"},
		{mergeflow.StateRequiredCheckFailed, &mergeflow.Wait{State: mergeflow.StateRequiredCheckFailed, PullRequest: 22, Reasons: []string{"checks-not-passed", "native-merge-not-ready"}},
			"merge reconciliation: merge-required-check-failed pull_request=22 reasons=checks-not-passed,native-merge-not-ready"},
		// The stop names the classification that decided it (issue #1589).
		{mergeflow.StateRequiredCheckFailed, &mergeflow.Wait{State: mergeflow.StateRequiredCheckFailed, PullRequest: 16, Reasons: []string{"checks-not-passed"}, Infra: mergeflow.InfraOutcome{PullRequest: 16, State: "not-infrastructure", Cause: "no-signature"}},
			"merge reconciliation: merge-required-check-failed pull_request=16 reasons=checks-not-passed infra=not-infrastructure cause=no-signature"},
		{mergeflow.StateNonRequiredCheckInfraFailure, &mergeflow.Wait{State: mergeflow.StateNonRequiredCheckInfraFailure, PullRequest: 116, Reasons: []string{"checks-not-passed", "native-merge-not-ready"}, Infra: mergeflow.InfraOutcome{PullRequest: 116, State: "rerun-failed", Signature: "artifact-transfer", Cause: "not-retryable", NonRequired: true}},
			"merge reconciliation: merge-non-required-check-infra-failure pull_request=116 reasons=checks-not-passed,native-merge-not-ready infra=rerun-failed signature=artifact-transfer cause=not-retryable checks=non-required"},
		{mergeflow.StateRequiredCheckFailed, &mergeflow.Wait{State: mergeflow.StateRequiredCheckFailed, PullRequest: 16, Reasons: []string{"checks-not-passed"}, Infra: mergeflow.InfraOutcome{PullRequest: 16, State: "log text", Signature: "log text"}},
			"merge reconciliation: merge-required-check-failed pull_request=16 reasons=checks-not-passed infra=unknown signature=unknown"},
	} {
		if got := mergeStateLine(c.state, c.wait); got != c.want {
			t.Errorf("mergeStateLine(%q) = %q, want %q", c.state, got, c.want)
		}
	}
	if strings.Join(metrics.MergeWaitReasons, ",") != strings.Join(mergegate.Reasons, ",") {
		t.Fatal("metric reasons differ from the gate's", metrics.MergeWaitReasons)
	}
	unknown := &mergeflow.Wait{State: "merge-waiting-for-review-threads", PullRequest: 12, Reasons: []string{"review-threads-unresolved"}, UnresolvedThreadsUnknown: true}
	if got := mergeStateLine(unknown.State, unknown); got != "merge reconciliation: merge-waiting-for-review-threads pull_request=12 reasons=review-threads-unresolved unresolved_threads=unknown" {
		t.Fatal("unknown thread count", got)
	}
	if strings.Join(metrics.MergeParkReasons, ",") != strings.Join(mergeflow.ParkReasons, ",") {
		t.Fatal("metric park reasons differ from the rotation's", metrics.MergeParkReasons)
	}
	sampleMergeWait(mergeflow.WaitSummary{Reasons: map[string]int{"review-threads-unresolved": 2, "native-merge-not-ready": 1}, UnresolvedThreads: 3, Parked: map[string]int{"closed": 2}})
	if v, _ := metrics.Default.Sample("ai_sdlc_merge_parked", "closed"); v != 2 {
		t.Fatal("parked pull requests not sampled", v)
	}
	if v, _ := metrics.Default.Sample("ai_sdlc_merge_waiting", "review-threads-unresolved"); v != 2 {
		t.Fatal("thread blocker not sampled", v)
	}
	if v, _ := metrics.Default.Sample("ai_sdlc_merge_waiting", "checks-not-passed"); v != 0 {
		t.Fatal("absent blocker sampled", v)
	}
	if v, _ := metrics.Default.Sample("ai_sdlc_merge_unresolved_review_threads"); v != 3 {
		t.Fatal("thread count not sampled", v)
	}
	sampleMergeWait(mergeflow.WaitSummary{Reasons: map[string]int{}})
	if v, _ := metrics.Default.Sample("ai_sdlc_merge_waiting", "review-threads-unresolved"); v != 0 {
		t.Fatal("a finished wait kept its blocker", v)
	}
}

// The external review policy file is optional: absent means the disabled
// default; anything unreadable or invalid refuses rather than enabling.
func TestExternalReviewPolicyLoadAndLine(t *testing.T) {
	dir := t.TempDir()
	if c, e := loadExternalReviewPolicy(dir + "/absent.json"); e != nil || c.Enabled {
		t.Fatal("absent policy", c, e)
	}
	path := dir + "/policy.json"
	if e := os.WriteFile(path, []byte(`{"version":"ai-sdlc.external-review/v1","enabled":true,"actors":["coderabbitai"],"maxThreads":5,"maxRounds":1,"deadlineSeconds":2700,"resolveNotApplicable":false}`), 0o600); e != nil {
		t.Fatal(e)
	}
	if c, e := loadExternalReviewPolicy(path); e != nil || !c.Enabled {
		t.Fatal("installed policy", c, e)
	}
	for _, bad := range []string{`{"enabled":true}`, strings.Repeat(" ", 5000), "not json"} {
		if e := os.WriteFile(path, []byte(bad), 0o600); e != nil {
			t.Fatal(e)
		}
		if _, e := loadExternalReviewPolicy(path); e == nil {
			t.Fatal("invalid policy accepted", bad)
		}
	}
	got := externalReviewLine(11, externalreviewflow.Outcome{State: "plan-ready", Items: 1, NotApplicable: 2, Replied: 1})
	if got != "external review: plan-ready pull_request=11 items=1 not_applicable=2 replied=1 resolved=0 uncertain=0 person_joined=0" {
		t.Fatal(got)
	}
	if got := externalReviewLine(11, externalreviewflow.Outcome{State: "free text from somewhere"}); !strings.HasPrefix(got, "external review: unknown ") {
		t.Fatal("unbounded state echoed", got)
	}
	if !hasReason([]string{"native-merge-not-ready", "review-threads-unresolved"}, "review-threads-unresolved") || hasReason(nil, "x") {
		t.Fatal("hasReason")
	}
}

// External review planning acts only on a wait the gate holds on unresolved
// threads: never on a missing wait or one that waits for anything else.
func TestExternalReviewAppliesOnlyToThreadWaits(t *testing.T) {
	if externalReviewApplies(nil) {
		t.Fatal("nil wait")
	}
	for _, reasons := range [][]string{nil, {}, {"checks-not-passed"}, {"native-merge-not-ready", "review-changes-requested"}} {
		if externalReviewApplies(&mergeflow.Wait{Reasons: reasons}) || hasReason(reasons, "review-threads-unresolved") {
			t.Error("wait without threads applies", reasons)
		}
	}
	if !externalReviewApplies(&mergeflow.Wait{Reasons: []string{"checks-not-passed", "review-threads-unresolved"}}) {
		t.Fatal("thread wait skipped")
	}
}

type fakeSweeper struct {
	n     int64
	err   error
	calls int
}

func (f *fakeSweeper) SweepExternalReviewIntents(context.Context) (int64, error) {
	f.calls++
	return f.n, f.err
}

// The sweep runs each merge tick; a failure is counted as a stop of the
// external-review loop and never panics or blocks the merge loop.
func TestSweepExternalReviewCountsFailures(t *testing.T) {
	ok := &fakeSweeper{n: 2}
	sweepExternalReview(context.Background(), ok)
	if ok.calls != 1 {
		t.Fatal("sweep not called")
	}
	before, _ := metrics.Default.Sample("ai_sdlc_stops_total", "release-manager", "external-review", "sweep")
	sweepExternalReview(context.Background(), &fakeSweeper{err: errors.New("down")})
	if after, _ := metrics.Default.Sample("ai_sdlc_stops_total", "release-manager", "external-review", "sweep"); after != before+1 {
		t.Fatal("sweep failure not counted", before, after)
	}
}

// Wiring: every merge tick sweeps the journal before polling, and passes the
// polled wait to external review, also when the poll reports none.
func TestMergeTickSweepsThenReviewsThePolledWait(t *testing.T) {
	sweeper := &fakeSweeper{}
	order := []string{}
	want := &mergeflow.Wait{Reasons: []string{"review-threads-unresolved"}}
	var got *mergeflow.Wait
	mergeTick(context.Background(), sweeper, func(context.Context) *mergeflow.Wait {
		if sweeper.calls != 1 {
			t.Fatal("polled before the sweep")
		}
		order = append(order, "poll")
		return want
	}, func(_ context.Context, w *mergeflow.Wait) { order = append(order, "review"); got = w })
	if sweeper.calls != 1 || strings.Join(order, ",") != "poll,review" || got != want {
		t.Fatal("tick", sweeper.calls, order)
	}
	mergeTick(context.Background(), sweeper, func(context.Context) *mergeflow.Wait { return nil }, func(context.Context, *mergeflow.Wait) {})
	if sweeper.calls != 2 {
		t.Fatal("sweep skipped without a wait")
	}
}

// Wiring: the external review gate reads the policy only for a wait on
// unresolved threads, runs the step only when the policy is enabled, and
// stops safely on an invalid policy.
func TestExternalReviewGateRunsOnlyForEnabledThreadWaits(t *testing.T) {
	enabled := externalreview.Default()
	enabled.Enabled, enabled.Actors = true, []string{"coderabbitai"}
	thread := &mergeflow.Wait{Reasons: []string{"checks-not-passed", "review-threads-unresolved"}}
	for name, c := range map[string]struct {
		wait        *mergeflow.Wait
		cfg         externalreview.Config
		err         error
		reads, runs int
	}{
		"nil wait":    {nil, enabled, nil, 0, 0},
		"checks wait": {&mergeflow.Wait{Reasons: []string{"checks-not-passed"}}, enabled, nil, 0, 0},
		"thread wait": {thread, enabled, nil, 1, 1},
		"disabled":    {thread, externalreview.Default(), nil, 1, 0},
		"invalid":     {thread, externalreview.Config{}, errors.New("invalid"), 1, 0},
	} {
		reads, runs := 0, 0
		externalReviewGate(context.Background(), c.wait, func() (externalreview.Config, error) { reads++; return c.cfg, c.err },
			func(_ context.Context, w *mergeflow.Wait) {
				runs++
				if w != c.wait {
					t.Error(name, "other wait")
				}
			})
		if reads != c.reads || runs != c.runs {
			t.Errorf("%s: reads=%d runs=%d", name, reads, runs)
		}
	}
}

// Wiring: the planner's self login is the publication credential's.
func TestExternalReviewPlannerUsesTheCredentialLogin(t *testing.T) {
	p := externalReviewPlanner(nil, nil, nil, nil, forge.Credential{ActorLogin: "publisher-bot"})
	if p.Self != "publisher-bot" {
		t.Fatal("self", p.Self)
	}
}

// The CI-failure repair policy file is optional (absent: disabled) and
// strict; the log line holds a closed state and counts only.
func TestCIFailurePolicyLoadAndLine(t *testing.T) {
	dir := t.TempDir()
	if c, e := loadCIFailurePolicy(dir + "/absent.json"); e != nil || c.Enabled {
		t.Fatal("absent policy", c, e)
	}
	path := dir + "/ci-failure-repair.json"
	if e := os.WriteFile(path, []byte(`{"version":"ai-sdlc.ci-failure-repair/v1","enabled":true,"deadlineSeconds":2700}`), 0o600); e != nil {
		t.Fatal(e)
	}
	if c, e := loadCIFailurePolicy(path); e != nil || !c.Enabled {
		t.Fatal("installed policy", c, e)
	}
	for _, bad := range []string{`{"enabled":true}`, strings.Repeat(" ", 2000), "not json"} {
		if e := os.WriteFile(path, []byte(bad), 0o600); e != nil {
			t.Fatal(e)
		}
		if _, e := loadCIFailurePolicy(path); e == nil {
			t.Fatal("invalid policy accepted", bad)
		}
	}
	got := ciFailureLine(84, cifailureflow.Outcome{State: "plan-ready", Checks: 1, Annotations: 1})
	if got != "ci failure repair: plan-ready pull_request=84 checks=1 annotations=1 summaries=0 truncated=false" {
		t.Fatal(got)
	}
	if got := ciFailureLine(84, cifailureflow.Outcome{State: "VillainResourceIT failed"}); !strings.HasPrefix(got, "ci failure repair: unknown ") {
		t.Fatal("unbounded state echoed", got)
	}
}

// The step runs only for an installed, enabled policy; an invalid policy
// stops safely without running it.
func TestCIFailureGateRunsOnlyWhenEnabled(t *testing.T) {
	enabled := cifailure.Default()
	enabled.Enabled = true
	for name, c := range map[string]struct {
		cfg  cifailure.Config
		err  error
		runs int
	}{
		"enabled":  {enabled, nil, 1},
		"disabled": {cifailure.Default(), nil, 0},
		"invalid":  {cifailure.Config{}, errors.New("invalid"), 0},
	} {
		runs := 0
		ciFailureGate(context.Background(), mergeflow.Wait{PullRequest: 84}, func() (cifailure.Config, error) { return c.cfg, c.err },
			func(_ context.Context, w mergeflow.Wait) {
				runs++
				if w.PullRequest != 84 {
					t.Error(name, "other wait")
				}
			})
		if runs != c.runs {
			t.Errorf("%s: runs=%d", name, runs)
		}
	}
}

// ciFailureDisabledCount reads ai_sdlc_ci_failure_repair_steps_total for
// state="disabled" from the metrics registry (0 when absent).
func ciFailureDisabledCount(t *testing.T) int {
	t.Helper()
	w := httptest.NewRecorder()
	metrics.Default.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	m := regexp.MustCompile(`(?m)^ai_sdlc_ci_failure_repair_steps_total\{state="disabled"\} ([0-9]+)$`).FindStringSubmatch(w.Body.String())
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// The external review gate never counts a CI-failure repair decision,
// whatever its policy says (audit B2).
func TestExternalReviewGateCountsNoCIFailureState(t *testing.T) {
	before := ciFailureDisabledCount(t)
	thread := &mergeflow.Wait{Reasons: []string{"review-threads-unresolved"}}
	for _, cfg := range []externalreview.Config{externalreview.Default(), {}} {
		externalReviewGate(context.Background(), thread, func() (externalreview.Config, error) { return cfg, nil }, func(context.Context, *mergeflow.Wait) {})
	}
	if after := ciFailureDisabledCount(t); after != before {
		t.Fatal("external review gate counted a CI-failure state", before, after)
	}
}

// With the policy off, ciFailureGate counts "disabled" exactly once per
// failed-check observation and runs nothing; enabled or invalid, it counts
// no disabled decision.
func TestCIFailureGateCountsDisabledOncePerObservation(t *testing.T) {
	enabled := cifailure.Default()
	enabled.Enabled = true
	for i := 1; i <= 3; i++ {
		before := ciFailureDisabledCount(t)
		ciFailureGate(context.Background(), mergeflow.Wait{PullRequest: 84}, func() (cifailure.Config, error) { return cifailure.Default(), nil },
			func(context.Context, mergeflow.Wait) { t.Fatal("disabled step ran") })
		if after := ciFailureDisabledCount(t); after != before+1 {
			t.Fatal("disabled not counted once", i, before, after)
		}
	}
	before := ciFailureDisabledCount(t)
	ciFailureGate(context.Background(), mergeflow.Wait{}, func() (cifailure.Config, error) { return enabled, nil }, func(context.Context, mergeflow.Wait) {})
	ciFailureGate(context.Background(), mergeflow.Wait{}, func() (cifailure.Config, error) { return cifailure.Config{}, errors.New("invalid") }, func(context.Context, mergeflow.Wait) {})
	if after := ciFailureDisabledCount(t); after != before {
		t.Fatal("enabled or invalid policy counted disabled", before, after)
	}
}

// The stranded publication metric's closed label set is the journal's
// closed reason set (issue #1508), so every recorded reason is counted.
func TestMergeStrandedReasonsMatchTheJournal(t *testing.T) {
	if strings.Join(metrics.MergeStrandedReasons, ",") != strings.Join(store.StrandingReasons, ",") {
		t.Fatal("stranded reasons drifted", metrics.MergeStrandedReasons, store.StrandingReasons)
	}
}
