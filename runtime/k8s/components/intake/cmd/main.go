package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/service"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// concurrentLanes reports whether the installation turned off one lane per
// repository (docs/operations/repository-lanes.md). It is on by default.
func concurrentLanes() bool { return os.Getenv("AI_SDLC_INTAKE_CONCURRENT_LANES") == "true" }

// repositoryReadiness reports whether the repository readiness gate is on
// (docs/operations/repository-readiness.md). It is on by default; "off"
// turns it off. It never holds a repository whose manifest declares no
// repository-tests verification and no maven-build-test tool.
func repositoryReadiness() bool { return os.Getenv("AI_SDLC_INTAKE_REPOSITORY_READINESS") != "off" }

// dependencyDispositions reports whether the dependency disposition gate is
// on (issue #1732 stage 3, docs/architecture/vulnerability-intake.md). It is
// off by default; the chart sets "true" only with generator tools on, since
// the worker runs the disposition PipelineRun under that grant.
func dependencyDispositions() bool {
	return os.Getenv("AI_SDLC_INTAKE_DEPENDENCY_DISPOSITIONS") == "true"
}

// holdLines are the bounded log lines of a scan's repository lane holds: one
// line per hold that began in this scan (a renewed hold is not logged again),
// one per held issue recorded for admission only and one per hold released
// because admission refused the issue (issue #1355), and one line when the
// lane check could not run. They name issue numbers
// and the fixed reason only, never issue content.
func holdLines(result intake.ScanResult) []string {
	var lines []string
	for _, h := range result.Holds {
		if !h.Fresh {
			continue
		}
		if h.Reason == store.LaneHoldDispositionPending || h.Reason == store.LaneHoldNotAffected {
			lines = append(lines, fmt.Sprintf("intake held issue #%d: %s (base revision %s)", h.Issue, h.Reason, h.Base))
			continue
		}
		if h.Reason == store.LaneHoldNotReady {
			lines = append(lines, fmt.Sprintf("intake held issue #%d: %s cause=%s (base revision %s)", h.Issue, store.LaneHoldNotReady, h.Cause, h.Base))
			continue
		}
		lines = append(lines, fmt.Sprintf("intake held issue #%d: %s (lane of issue #%d is not terminal)", h.Issue, store.LaneHoldReason, h.Blocker))
	}
	for _, n := range result.Queued {
		lines = append(lines, fmt.Sprintf("intake recorded held issue #%d for admission only; it is dispatched once the hold ends and admission accepted it", n))
	}
	for _, n := range result.Redelivered {
		lines = append(lines, fmt.Sprintf("intake recorded issue #%d again as a new generation: the release manager superseded its stranded pull request", n))
	}
	for _, n := range result.Refused {
		lines = append(lines, fmt.Sprintf("intake released issue #%d: admission refused it, so it does not wait for the lane", n))
	}
	for _, w := range result.ReadinessWarnings {
		lines = append(lines, fmt.Sprintf("warning: intake recorded issue #%d without a ready repository: %s (base revision %s)", w.Issue, w.Warning, w.Base))
	}
	for _, r := range result.ReadinessInherited {
		lines = append(lines, fmt.Sprintf("intake recorded issue #%d: readiness-inherited from base revision %s (base revision %s is still checked)", r.Issue, r.Inherited, r.Base))
	}
	if result.ReadinessUnavailable > 0 {
		lines = append(lines, fmt.Sprintf("warning: intake repository readiness gate unavailable; recorded %d issue transitions without it", result.ReadinessUnavailable))
	}
	for _, d := range result.Dispositions {
		if d.Reason == store.DispositionNotAffected {
			lines = append(lines, fmt.Sprintf("intake ended issue #%d at intake: dependency disposition not affected; no execution request is created", d.Issue))
			continue
		}
		lines = append(lines, fmt.Sprintf("intake released issue #%d to generation: dependency disposition %s", d.Issue, d.Reason))
	}
	if result.DispositionUnavailable > 0 {
		lines = append(lines, fmt.Sprintf("warning: intake dependency disposition gate unavailable; recorded %d issue transitions without it", result.DispositionUnavailable))
	}
	if result.DispositionsSuperseded > 0 {
		lines = append(lines, fmt.Sprintf("intake superseded %d open dependency dispositions whose issue is no longer eligible", result.DispositionsSuperseded))
	}
	if result.HoldReleaseFailed {
		lines = append(lines, "warning: intake could not release repository lane holds it no longer renews; the next complete scan retries")
	}
	if result.LaneCheckUnavailable > 0 {
		lines = append(lines, fmt.Sprintf("warning: intake repository lane check unavailable, one lane per repository not enforced; recorded %d issue transitions without it", result.LaneCheckUnavailable))
	}
	return lines
}

// authorizationLines counts a scan's unavailable authorization reads
// (ai_sdlc_intake_authorization_unavailable_total), advances the per-issue
// streaks and sets ai_sdlc_intake_authorization_unavailable_issues, and
// returns the bounded log lines: one warning per skipped issue, one line per
// deferred issue, and one more when an issue reaches
// intake.AuthorizationAlertScans. They name the
// issue number and the fixed reason only.
func authorizationLines(result intake.ScanResult, streaks *intake.AuthorizationStreaks, complete bool) []string {
	var lines []string
	for _, u := range result.AuthorizationUnavailable {
		metrics.IntakeAuthorizationUnavailable(u.Reason, 1)
		lines = append(lines, fmt.Sprintf("warning: intake skipped issue #%d: authorization unavailable (%s); its hold and disposition stay until a scan reads it", u.Issue, u.Reason))
	}
	for _, issue := range result.AuthorizationDeferred {
		lines = append(lines, fmt.Sprintf("intake deferred issue #%d: its head changed after the snapshot skipped its authorization reads; the next scan reads them", issue))
	}
	alerts, alerting := streaks.Observe(result, complete)
	for _, u := range alerts {
		lines = append(lines, fmt.Sprintf("warning: intake could not read the authorization of issue #%d in %d scans in a row (%s); see docs/operations/metrics.md#intake-authorization", u.Issue, intake.AuthorizationAlertScans, u.Reason))
	}
	metrics.IntakeAuthorizationUnavailableIssues(alerting)
	return lines
}

// scanIncompleteLine is the bounded log line of an incomplete scan: its step
// (intake.ScanStep) and, when the cursor recorded it, the consecutive
// failures and the delay before the next scan. It names no URL, credential
// or issue content.
func scanIncompleteLine(err error) string {
	line := "intake scan incomplete at " + intake.ScanStep(err) + "; cursor retained"
	if failures, delay, ok := intake.ScanBackoff(err); ok {
		line += fmt.Sprintf(" (failures %d, next scan in %s)", failures, delay.Round(time.Second))
	}
	return line
}

// runOperator runs the operator subcommand (backoff.go) with the pod's own
// database credential, authority and intake configuration.
func runOperator(args []string) error {
	if !bootstrap.IntakeEnabled() {
		return errors.New("intake is not enabled in this runtime mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	component, err := bootstrap.Open(ctx, "intake")
	if err != nil {
		return err
	}
	defer component.DB.Close()
	policy, _, err := component.Authority()
	if err != nil {
		return err
	}
	config, err := intake.LoadConfig(os.Getenv("AI_SDLC_INTAKE_CONFIG_PATH"), policy.Repository)
	if err != nil {
		return err
	}
	return operate(ctx, args, intake.Poller{DB: component.DB, Config: config, Authority: component.Authority}, os.Stdout)
}

func main() {
	if operatorCommand(os.Args[1:]) {
		if err := runOperator(os.Args[1:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	component, err := bootstrap.Open(context.Background(), "intake")
	if err != nil {
		log.Fatal(err)
	}
	defer component.DB.Close()
	if bootstrap.IntakeEnabled() {
		policy, _, err := component.Authority()
		if err != nil {
			log.Fatal(err)
		}
		config, err := intake.LoadConfig(os.Getenv("AI_SDLC_INTAKE_CONFIG_PATH"), policy.Repository)
		if err != nil {
			log.Fatal(err)
		}
		path := os.Getenv("AI_SDLC_GITHUB_CREDENTIAL_PATH")
		if _, err := forge.Load(path, policy.Repository); err != nil {
			log.Fatal(err)
		}
		// failing is true after an incomplete scan, so the first complete
		// scan after it says the backoff ended (the doctor's intake-cursor
		// check reads these lines; docs/operations/intake-backoff.md).
		failing := false
		concurrent := concurrentLanes()
		if concurrent {
			log.Print("intake records concurrent lanes: one lane per repository is off")
		}
		gate := repositoryReadiness()
		dispositions := dependencyDispositions()
		if dispositions {
			log.Print("intake dependency disposition gate is on")
		}
		if !gate {
			log.Print("intake repository readiness gate is off")
		}
		// The base-branch head's readiness is requested at start, so the
		// doctor has a result after install or restore, then every
		// intake.ReadinessRefresh only while the previous scan recorded or
		// held an issue (one forge call each): a quiet repository spends no
		// CI on a base branch that moves.
		var headRequested time.Time
		active, headFailed := false, false
		// The per-issue unavailable authorization streaks live across
		// scans in this process (a restart resets them).
		streaks := &intake.AuthorizationStreaks{}
		stop := bootstrap.Periodic(5*time.Second, func(ctx context.Context) {
			current, _, err := component.Authority()
			if err != nil || current.Freeze {
				return
			}
			client, err := forge.Load(path, current.Repository)
			if err != nil {
				log.Print("intake credential unavailable")
				return
			}
			// With the gate on, the forge client's authorship reads decide
			// which eligible issues are authorized dependency advisories
			// (internal/intake/authorization.go).
			poller := intake.Poller{DB: component.DB, Config: config, Source: client, Authority: component.Authority, ConcurrentLanes: concurrent, Readiness: gate, Dispositions: dispositions}
			// A failed request is retried at the next refresh even while
			// the repository is quiet; the request is bounded so a blocked
			// journal or forge never delays the scan.
			if gate && intake.HeadReadinessDue(headRequested, time.Now(), active || headFailed) {
				headRequested = time.Now()
				headCtx, cancel := context.WithTimeout(ctx, headReadinessTimeout)
				r, err := poller.RequestHeadReadiness(headCtx)
				cancel()
				headFailed = err != nil && !errors.Is(err, intake.ErrReadinessNotApplicable)
				if line := headReadinessLine(r, err); line != "" {
					log.Print(line)
				}
			}
			result, err := poller.PollScan(ctx, time.Now())
			active = result.Recorded > 0 || len(result.Holds) > 0
			for _, line := range holdLines(result) {
				log.Print(line)
			}
			metrics.IntakeLaneCheckUnavailable(result.LaneCheckUnavailable)
			for _, w := range result.ReadinessWarnings {
				metrics.IntakeReadinessFailOpen(w.Warning, 1)
			}
			metrics.IntakeReadinessFailOpen("gate-unavailable", result.ReadinessUnavailable)
			metrics.IntakeReadinessInherited(len(result.ReadinessInherited))
			if result.Scanned {
				for _, line := range authorizationLines(result, streaks, err == nil) {
					log.Print(line)
				}
			}
			if err != nil {
				failing = true
				log.Print(scanIncompleteLine(err))
				return
			}
			// A poll whose cursor was not due scanned nothing: the backoff
			// continues, so it never clears failing.
			if !result.Scanned {
				return
			}
			// A failed hold release leaves the count unknown: the gauge
			// keeps its previous value and the failure is counted.
			if result.DispositionSweepFailed && dispositions {
				log.Print("warning: intake could not supersede open dependency dispositions it no longer observes; the next complete scan retries")
			}
			if result.HoldReleaseFailed {
				metrics.IntakeHoldReleaseFailed()
			} else {
				// Every active hold was renewed by this complete scan (the
				// others were released), so its holds count them by reason.
				byReason := map[string]int{}
				for _, h := range result.Holds {
					byReason[h.Reason]++
				}
				for _, reason := range metrics.IntakeHoldReasons {
					metrics.IntakeHeld(reason, byReason[reason])
				}
			}
			n := result.Recorded
			if failing {
				failing = false
				log.Print("intake scan complete; backoff cleared")
			}
			if n > 0 {
				log.Printf("intake recorded %d issue transitions", n)
			}
		})
		defer stop()
	}
	err = service.RunWithReadiness(service.Metadata{Name: "intake", Responsibility: "observe authorized GitHub issues and emit durable signed snapshots", Consumes: []string{"GitHub issues"}, Produces: []string{"IssueObserved.v1"}}, component.Ready)
	if err != nil {
		log.Fatal(err)
	}
}

// headReadinessTimeout bounds the proactive request of the base-branch
// head's readiness (one forge call and one journal transaction), so the scan
// that follows it always runs.
const headReadinessTimeout = 30 * time.Second

// headReadinessLine is the log line of the proactive readiness request of
// the base-branch head, or "" when readiness does not apply. It names the
// base revision and the record's fixed state and cause only, and
// effective=<cause> when the record is not not-ready itself but its
// effective result is a not-ready cause (a re-check in flight, or one that
// ended in error): issues stay held under it.
func headReadinessLine(r store.Readiness, err error) string {
	switch {
	case errors.Is(err, intake.ErrReadinessNotApplicable):
		return ""
	case err != nil:
		return "warning: intake could not request the base-branch head's repository readiness; the next refresh retries"
	}
	line := "intake repository readiness of base revision " + r.BaseRevision + ": " + r.State
	if r.Cause != "" {
		line += " cause=" + r.Cause
	}
	if r.State != store.ReadinessNotReady && slices.Contains(store.ReadinessCauses, r.EffectiveResult) {
		line += " effective=" + r.EffectiveResult
	}
	return line
}
