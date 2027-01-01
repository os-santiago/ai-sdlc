package main

import (
	"context"
	"errors"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/admissionfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/buildflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/building"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/checkretry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailure"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/cifailureflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/deploymentflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/memlimit"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergerecovery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergewriter"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/service"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/productionflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationrecovery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/readinessfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/releaseflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/releasing"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/scopefit"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/stopfeedback"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/terminalflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/terminalwriter"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

func main() {
	// The upgrade preflight's read-only inspection (issue #1674): any
	// argument is a subcommand, never the component.
	if len(os.Args) > 1 {
		if os.Args[1] != StrandingInspectionCommand {
			log.Fatal("unknown subcommand")
		}
		if e := runStrandingInspection(os.Args[2:], os.Stdout); e != nil {
			log.Fatal(e)
		}
		return
	}
	// Large workspace trees: collect before the container limit (internal/memlimit).
	memlimit.Apply()
	c, e := bootstrap.Open(context.Background(), "release-manager")
	if e != nil {
		log.Fatal(e)
	}
	defer c.DB.Close()
	metadata := service.Metadata{Name: "release-manager", Responsibility: "publish independently verified proposals under explicit authority", Consumes: []string{"publish-candidate"}, Produces: []string{"ai-sdlc.publication-proof/v1"}}
	if bootstrap.ReleaseEnabled() {
		metadata.Responsibility = "publish reviewed proposals and promote verified artifacts under finite authority"
		metadata.Consumes = append(metadata.Consumes, "promote-artifact", "record-deployment")
		metadata.Produces = append(metadata.Produces, "deploy-release", "record-production")
	}
	if !bootstrap.PublicationEnabled() {
		defer c.StartQueueSampler("outbox")()
		if e = service.RunWithReadiness(metadata, c.Ready); e != nil {
			log.Fatal(e)
		}
		return
	}
	policy := func() (authority.Policy, intake.Config, string, error) {
		p, _, e := c.Authority()
		if e != nil || !project.Supported(p.Repository) || !bootstrap.PublicationEnabled() {
			return p, intake.Config{}, "", publication.ErrPublication
		}
		_, profile, e := execution.LoadRuntime(os.Getenv("AI_SDLC_EXECUTION_CONFIG_PATH"))
		if e != nil {
			return p, intake.Config{}, "", e
		}
		config, e := intake.LoadConfig(os.Getenv("AI_SDLC_INTAKE_CONFIG_PATH"), p.Repository)
		return p, config, authority.Digest(profile), e
	}
	review := func() (publicationflow.ReviewPolicy, error) {
		config, e := reviewflow.LoadPublicInstalled("/etc/ai-sdlc/review/config.json")
		return publicationflow.ReviewPolicy{Profile: authority.Digest(config.Profile), Configuration: config.Digest()}, e
	}
	credential := func() (forge.Credential, error) {
		raw, e := execution.ReadBounded("/etc/ai-sdlc/publication/credential.json", 16384)
		if e != nil {
			return forge.Credential{}, publication.ErrPublication
		}
		var credential forge.Credential
		if authority.DecodeStrict(raw, &credential) != nil {
			return forge.Credential{}, publication.ErrPublication
		}
		p, _, e := c.Authority()
		if e != nil {
			return forge.Credential{}, publication.ErrPublication
		}
		if _, e = forge.New(credential, p.Repository); e != nil {
			return forge.Credential{}, publication.ErrPublication
		}
		return credential, nil
	}
	writer := func() (*publication.Writer, error) {
		value, e := credential()
		if e != nil {
			return nil, e
		}
		return publication.NewWriter(value)
	}
	// Pacing for read-only reconciliation of uncertain merge effects lives across polls.
	mergeReconciler := &mergerecovery.Reconciler{DB: c.DB}
	mergeRuntime := func() (mergeflow.Runtime, error) {
		value, e := credential()
		if e != nil {
			return mergeflow.Runtime{}, e
		}
		authorizing, _, _, e := policy()
		if e != nil {
			return mergeflow.Runtime{}, e
		}
		if _, e := mergegate.LoadInstalledForRepository("/etc/ai-sdlc/merge/policy.json", value.Repository, authorizing.ProjectSHA256); e != nil {
			return mergeflow.Runtime{}, e
		}
		gates, e := mergegate.New(value)
		if e != nil {
			return mergeflow.Runtime{}, e
		}
		writer, e := mergewriter.New(value)
		if e != nil {
			return mergeflow.Runtime{}, e
		}
		observer, e := mergewriter.NewReader(value)
		if e != nil {
			return mergeflow.Runtime{}, e
		}
		infra, e := checkretry.New(value)
		if e != nil {
			return mergeflow.Runtime{}, e
		}
		gatePolicy := func(projectSHA256 string) (mergegate.Policy, error) {
			return mergegate.LoadInstalledForRepository("/etc/ai-sdlc/merge/policy.json", value.Repository, projectSHA256)
		}
		return mergeflow.Runtime{DB: c.DB, Policy: policy, Review: review, Reconciler: mergeReconciler, Observer: observer, Superseder: writer,
			Identity:   func() (authority.Identity, error) { _, key, e := c.Authority(); return key, e },
			GatePolicy: gatePolicy,
			Gates:      gates, Writer: writer,
			InfraRetry: gateInfraRetry{gates: gates, client: infra, policy: func() (mergegate.Policy, error) { return gatePolicy(authorizing.ProjectSHA256) }},
			Infra:      func(o mergeflow.InfraOutcome) { log.Print(infraRetryLine(o)) }}, nil
	}
	// External review planning runs only when the installed policy enables
	// it (the file is absent by default: disabled, nothing read or written).
	externalReviewPolicy := func() (externalreview.Config, error) {
		return loadExternalReviewPolicy("/etc/ai-sdlc/merge/external-review.json")
	}
	// externalReviewRun is the enabled step: credential, manifest scope and
	// planner.
	externalReviewRun := func(ctx context.Context, wait *mergeflow.Wait) {
		value, e := credential()
		if e != nil {
			log.Print("external review stopped safely: credential")
			return
		}
		manifest, ok := project.Bound(value.Repository, wait.ProjectSHA256)
		threads, e1 := mergegate.New(value)
		writer, e2 := externalreview.NewWriter(value)
		if !ok || e1 != nil || e2 != nil {
			metrics.Stop("release-manager", "external-review", "configuration")
			log.Print("external review stopped safely: configuration")
			return
		}
		planner := externalReviewPlanner(c.DB, externalReviewPolicy, threads, writer, value)
		// Recording and handing off a round needs the installation to enable
		// the signed derivation (AI_SDLC_EXTERNAL_REVIEW); otherwise the
		// planner stops at plan-ready and records nothing.
		if bootstrap.ExternalReviewEnabled() {
			planner.Identity = c.Authority
		}
		outcome, e := planner.Step(ctx, externalreviewflow.Subject{PublicationID: wait.PublicationID, CandidateID: wait.CandidateID, Expected: wait.Expected, Scope: externalreview.ManifestScope{Manifest: manifest}})
		if e != nil {
			metrics.Stop("release-manager", "external-review", metrics.Unclassified)
			log.Print("external review stopped safely")
			return
		}
		log.Print(externalReviewLine(wait.PullRequest, outcome))
	}
	externalReviewStep := func(ctx context.Context, wait *mergeflow.Wait) {
		externalReviewGate(ctx, wait, externalReviewPolicy, externalReviewRun)
	}
	// CI-failure repair decides only when the installed policy enables it
	// (the file is absent by default: disabled, nothing read).
	ciFailurePolicy := func() (cifailure.Config, error) {
		return loadCIFailurePolicy("/etc/ai-sdlc/merge/ci-failure-repair.json")
	}
	// ciFailureRun is the enabled step: credential, the installed merge
	// policy of the publication's manifest, and the planner.
	ciFailureRun := func(ctx context.Context, wait mergeflow.Wait) {
		value, e := credential()
		if e != nil {
			metrics.Stop("release-manager", "ci-failure-repair", "credential")
			log.Print("ci failure repair stopped safely: credential")
			return
		}
		gatePolicy, e1 := mergegate.LoadInstalledForRepository("/etc/ai-sdlc/merge/policy.json", value.Repository, wait.ProjectSHA256)
		client, e2 := mergegate.New(value)
		if e1 != nil || e2 != nil {
			metrics.Stop("release-manager", "ci-failure-repair", "configuration")
			log.Print("ci failure repair stopped safely: configuration")
			return
		}
		planner := cifailureflow.Planner{Rounds: c.DB, Policy: ciFailurePolicy, Checks: gateFailedChecks{client: client, policy: gatePolicy}}
		// Recording and handing off a round needs the installation to enable
		// the signed derivation (AI_SDLC_EXTERNAL_REVIEW); otherwise the
		// planner stops at plan-ready and records nothing.
		if bootstrap.ExternalReviewEnabled() {
			planner.DB, planner.Identity = c.DB, c.Authority
		}
		outcome, e := planner.Step(ctx, cifailureflow.Subject{PublicationID: wait.PublicationID, CandidateID: wait.CandidateID, Expected: wait.Expected})
		if e != nil {
			metrics.Stop("release-manager", "ci-failure-repair", metrics.Unclassified)
			log.Print("ci failure repair stopped safely")
			return
		}
		metrics.CIFailureRepair(outcome.State)
		log.Print(ciFailureLine(wait.PullRequest, outcome))
	}
	ciFailureStep := func(ctx context.Context, wait mergeflow.Wait) {
		ciFailureGate(ctx, wait, ciFailurePolicy, ciFailureRun)
	}
	releaseMounts := releaseflow.InstalledMounts(os.Getenv("AI_SDLC_PROVENANCE_VERIFIER_IMAGE"))
	releaseMounts.Inner, releaseMounts.Identity = c.PolicyPath, c.IdentityPath
	loadRelease := func() (releasing.Configuration, error) {
		if !bootstrap.ReleaseEnabled() {
			return releasing.Configuration{}, releaseflow.ErrFlow
		}
		cfg, _, e := releaseMounts.Load("release-manager")
		return cfg, e
	}
	releaseIdentity := func() (authority.Policy, authority.Identity, error) {
		cfg, key, e := releaseMounts.Load("release-manager")
		if !bootstrap.ReleaseEnabled() || e != nil {
			return authority.Policy{}, authority.Identity{}, releaseflow.ErrFlow
		}
		return cfg.Provenance.Build.Outer, key, nil
	}
	productionIdentity := func() (authority.Policy, authority.Identity, error) {
		p, k, e := c.Authority()
		if e != nil || !bootstrap.ReleaseEnabled() {
			return authority.Policy{}, authority.Identity{}, productionflow.ErrFlow
		}
		return productionflow.LoadOuter(p, k, "/etc/ai-sdlc/outer-policy/policy.json", "release-manager")
	}
	terminalJournal := store.NewTerminalJournal(c.DB, loadRelease)
	ready := func(ctx context.Context) error {
		return releaseReadiness(ctx, c.DB,
			func(context.Context) error {
				if !bootstrap.ReleaseEnabled() {
					return nil
				}
				if _, _, e := productionIdentity(); e != nil {
					return e
				}
				_, e := loadRelease()
				return e
			},
			c.Ready,
			func(context.Context) error { _, _, _, e := policy(); return e },
			func(context.Context) error { _, e := review(); return e },
			func(context.Context) error { _, e := writer(); return e },
			func(context.Context) error {
				if !bootstrap.MergeEnabled() {
					return nil
				}
				_, e := mergeRuntime()
				return e
			})
	}
	// Pacing for read-only reconciliation of uncertain effects lives across polls.
	reconciler := &publicationrecovery.Reconciler{DB: c.DB, Policy: func() (authority.Policy, error) { p, _, _, e := policy(); return p, e }}
	stop := bootstrap.Periodic(5*time.Second, func(ctx context.Context) {
		value, e := credential()
		if e != nil {
			log.Print("publication credential unavailable")
			// The loop observed nothing: drop the series, do not keep its last value.
			metrics.ForgetQuarantined("publication")
			return
		}
		w, e := publication.NewWriter(value)
		if e != nil {
			log.Print("publication credential unavailable")
			// The loop observed nothing: drop the series, do not keep its last value.
			metrics.ForgetQuarantined("publication")
			return
		}
		observer, e := publication.NewReader(value)
		if e != nil {
			log.Print("publication credential unavailable")
			// The loop observed nothing: drop the series, do not keep its last value.
			metrics.ForgetQuarantined("publication")
			return
		}
		r := publicationflow.Runtime{DB: c.DB, Policy: policy, Review: review, Writer: w, Reconciler: reconciler, Observer: observer, Base: observer, ExternalReview: bootstrap.ExternalReviewEnabled()}
		// External review and CI-failure repair candidates are republished
		// only while an installed policy enables its feature; the
		// republisher re-reads both before its write.
		repairEnabled := func() bool {
			if cfg, e := externalReviewPolicy(); e == nil && cfg.Enabled {
				return true
			}
			cfg, e := ciFailurePolicy()
			return e == nil && cfg.Enabled
		}
		if repairEnabled() {
			if forge, e := externalreview.NewWriter(value); e == nil {
				r.Republisher = publicationflow.ForgeRepublisher{Writer: forge, Enabled: repairEnabled}
			}
		}
		state, e := r.PollOnce(ctx)
		countDelivery(state)
		if blocked, err := c.DB.PublicationBlocked(ctx); err != nil {
			metrics.ForgetQuarantined("publication")
		} else {
			metrics.Quarantined("publication", blocked)
		}
		if e != nil {
			stage := publicationflow.DiagnosticStage(e)
			if state == "publication-quarantined" {
				stage = "quarantined"
			}
			metrics.Stop("release-manager", "publication", metrics.Unclassified)
			log.Print("publication reconciliation stopped safely: " + stage)
		} else if state != "publication-idle" {
			log.Print("publication reconciliation: " + state)
		}
	})
	defer stop()
	// Admission feedback (off by default; docs/operations/admission-feedback.md)
	// posts the journaled fixed-template comment on an issue admission did not
	// start, and on an issue whose lane stopped at generation or verification
	// (stop feedback), with the publication credential this component already
	// holds.
	if bootstrap.AdmissionFeedbackEnabled() {
		stopFeedback := bootstrap.Periodic(15*time.Second, func(ctx context.Context) {
			p, _, e := c.Authority()
			if e != nil || p.Freeze {
				return
			}
			value, e := credential()
			if e != nil {
				log.Print("admission feedback stopped safely: credential")
				return
			}
			w, e := admissionfeedback.NewWriter(value)
			if e != nil {
				metrics.Stop("release-manager", "admission-feedback", "configuration")
				log.Print("admission feedback stopped safely: configuration")
				return
			}
			// A needs-split comment lists only the modules and surfaces of
			// the manifest this load's policy binds (scope fit, #1338).
			known := func(string) bool { return false }
			if manifest, ok := project.Bound(w.Repository(), p.ProjectSHA256); ok {
				if scope, ok := scopefit.FromManifest(manifest); ok {
					known = scope.Known
				}
			}
			outcome, e := admissionfeedback.Sender{Journal: c.DB, Writer: w, Repository: w.Repository(), Enabled: bootstrap.AdmissionFeedbackEnabled, Known: known}.Step(ctx)
			if e != nil {
				metrics.Stop("release-manager", "admission-feedback", metrics.Unclassified)
				log.Print("admission feedback stopped safely")
			} else if outcome != "idle" {
				log.Print("admission feedback: " + outcome)
			}
			// Stop feedback (#1327), under the same option and writer: one
			// fixed-template comment when a lane stops terminally at
			// generation or verification.
			outcome, e = stopfeedback.Sender{Journal: c.DB, Writer: w, Repository: w.Repository(), Enabled: bootstrap.AdmissionFeedbackEnabled}.Step(ctx)
			if e != nil {
				metrics.Stop("release-manager", "stop-feedback", metrics.Unclassified)
				log.Print("stop feedback stopped safely")
			} else if outcome != "idle" {
				log.Print("stop feedback: " + outcome)
			}
			// Readiness feedback (#1339), under the same option and writer:
			// one fixed-template comment per readiness hold with a
			// definitive cause.
			outcome, e = readinessfeedback.Sender{Journal: c.DB, Writer: w, Repository: w.Repository(), Enabled: bootstrap.AdmissionFeedbackEnabled}.Step(ctx)
			if e != nil {
				metrics.Stop("release-manager", "readiness-feedback", metrics.Unclassified)
				log.Print("readiness feedback stopped safely")
			} else if outcome != "idle" {
				log.Print("readiness feedback: " + outcome)
			}
		})
		defer stopFeedback()
	}
	if bootstrap.BuildEnabled() {
		loadBuild := func() (building.Configuration, authority.Identity, error) {
			p, key, e := c.Authority()
			if e != nil {
				return building.Configuration{}, key, e
			}
			i, e := buildflow.LoadCurrent("/etc/ai-sdlc/build/config.json", c.PolicyPath, "/etc/ai-sdlc/outer-policy/policy.json")
			if e != nil || i.Inner.Revision() != p.Revision() || key.Validate(i.Outer) != nil {
				return building.Configuration{}, key, buildflow.ErrBuildFlow
			}
			return i.Configuration(), key, nil
		}
		stopBuild := bootstrap.Periodic(5*time.Second, func(ctx context.Context) {
			if _, e := buildflow.DispatchMerged(ctx, c.DB, loadBuild); e != nil {
				metrics.Stop("release-manager", "merged-source-dispatch", metrics.Unclassified)
				log.Print("merged-source dispatch stopped safely")
			}
		})
		defer stopBuild()
	}
	if bootstrap.MergeEnabled() {
		// The rotation outlives each poll, so a publication whose gate stays
		// unready cannot hold later ones.
		rotation := &mergeflow.Rotation{}
		poll := func(ctx context.Context) *mergeflow.Wait {
			r, e := mergeRuntime()
			if e != nil {
				log.Print("merge credential unavailable")
				metrics.ForgetQuarantined("merge")
				metrics.ForgetMergeWaiting()
				return nil
			}
			r.Rotation = rotation
			r.RequiredCheckFailed = ciFailureStep
			var wait, stopped *mergeflow.Wait
			r.Waiting = func(w mergeflow.Wait) { wait = &w }
			r.Stopped = func(w mergeflow.Wait) { stopped = &w }
			state, e := r.PollOnce(ctx)
			countDelivery(state)
			strandingStep(ctx, c.DB, r)
			sampleMergeQuarantine(ctx, c.DB, policy)
			sampleMergeWait(rotation.Waits())
			if e != nil {
				// state is a fixed controller constant ("merge-quarantined",
				// "merge-stopped", ...); it names why the loop stopped.
				if state == "" {
					state = metrics.Unclassified
				}
				metrics.Stop("release-manager", "merge", state)
				if mergeflow.AttemptsExhausted(e) {
					metrics.MergeAttemptsExhausted()
				}
				log.Print(mergeStopLine(state, e))
			} else if state == mergeflow.StateRequiredCheckFailed || state == mergeflow.StateNonRequiredCheckInfraFailure || state == mergeflow.StateNonRequiredCheckFailed {
				log.Print(mergeStateLine(state, stopped))
			} else if state != "" {
				log.Print(mergeStateLine(state, wait))
			}
			return wait
		}
		stopMerge := bootstrap.Periodic(time.Minute, func(ctx context.Context) {
			mergeTick(ctx, c.DB, poll, externalReviewStep)
		})
		defer stopMerge()
	}
	if bootstrap.ReleaseEnabled() {
		stopTerminal := bootstrap.Periodic(5*time.Second, func(ctx context.Context) {
			value, e := credential()
			if e != nil {
				log.Print("terminal credential unavailable")
				return
			}
			w, e := terminalwriter.New(value)
			if e != nil {
				log.Print("terminal writer unavailable")
				return
			}
			controller := terminalflow.Controller{Journal: terminalJournal, Writer: w}
			if _, e = controller.RunOne(ctx); e != nil {
				metrics.Stop("release-manager", "terminal", metrics.Unclassified)
				log.Print("terminal reconciliation stopped safely")
			}
		})
		defer stopTerminal()
		stopProduction := bootstrap.Periodic(5*time.Second, func(ctx context.Context) {
			if _, e := productionflow.DispatchCompleted(ctx, c.DB, productionIdentity); e != nil {
				metrics.Stop("release-manager", "production-dispatch", metrics.Unclassified)
				log.Print("production fact dispatch stopped safely")
			}
		})
		defer stopProduction()
		stopRelease := bootstrap.Periodic(5*time.Second, func(ctx context.Context) {
			state, e := (releaseflow.Runtime{DB: c.DB, Load: loadRelease}).PollOnce(ctx)
			if e != nil {
				metrics.Stop("release-manager", "promotion", metrics.Unclassified)
				log.Print("promotion reconciliation stopped safely")
			} else if state != "promotion-idle" {
				log.Print(state)
			}
			_, e = deploymentflow.DispatchPlanned(ctx, c.DB, func() (releasing.Configuration, authority.Identity, error) {
				return releaseMounts.Load("release-manager")
			})
			if e != nil {
				metrics.Stop("release-manager", "planned-release-dispatch", metrics.Unclassified)
				log.Print("planned-release dispatch stopped safely")
			}
		})
		defer stopRelease()
	}
	defer c.StartQueueSampler("outbox", "publication")()
	e = service.RunWithReadiness(metadata, ready, func(mux *http.ServeMux) {
		inbox := delivery.Inbox{DB: c.DB, Target: "release-manager"}
		if bootstrap.ReleaseEnabled() {
			mux.Handle("POST /internal/record-deployment", inbox.Handler(releaseIdentity, "record-deployment", "/internal/record-deployment", terminalflow.InboxEffect(terminalJournal)))
			mux.Handle("POST /internal/promote-artifact", inbox.Handler(releaseIdentity, "promote-artifact", "/internal/promote-artifact", releaseflow.InboxEffect(store.NewPromotionJournal(c.DB, loadRelease))))
		}
		mux.Handle("POST /internal/publish-candidate", inbox.Handler(c.Authority, "publish-candidate", "/internal/publish-candidate", publicationflow.Effect(func() (authority.Policy, error) { p, _, e := c.Authority(); return p, e })))
	})
	if e != nil {
		log.Fatal(e)
	}
}

// releaseReadiness runs the configuration checks in order, then requires an
// unblocked publication journal.
//
// A merge quarantine does not make the release manager unready: it blocks only
// later merges, never publication or the inbox routes, and failing readiness
// removed the Service endpoints so that every publish call timed out instead
// (battery 39). The merge loop reports it as the stop "merge-quarantined" and
// the gauge ai_sdlc_quarantined{journal="merge"}.
func releaseReadiness(ctx context.Context, db *store.DB, checks ...func(context.Context) error) error {
	for _, check := range checks {
		if e := check(ctx); e != nil {
			return e
		}
	}
	blocked, e := db.PublicationBlocked(ctx)
	if e != nil || blocked {
		return publication.ErrPublication
	}
	return nil
}

// mergeStopLine is the bounded merge stop log line. A stopped claimed run also
// names its stage (mergeflow.DiagnosticStage), for example
// "merge-stopped stage=gate-changed-checks". The stage is diagnostic only: the
// journal decides whether the run sent nothing and records "not-sent" only
// then; a publication-fence stop whose seal failed, or an effect-intent stop
// whose commit landed, stays uncertain. When that not-sent request was the
// publication's last allowed attempt, the line adds "attempts=exhausted".
// A gate that could not observe or refused the pull request names the check
// (mergeflow.DiagnosticGate, issue #1505), for example
// "merge-observation-unavailable pull_request=7 gate=head-parent-mismatch" or
// "merge-stopped stage=gate-unavailable gate=checks-changed". Every value is a
// fixed constant or a number.
func mergeStopLine(state string, e error) string {
	line := "merge reconciliation stopped safely: " + state
	if state == "merge-stopped" {
		line += " stage=" + mergeflow.DiagnosticStage(e)
		if mergeflow.AttemptsExhausted(e) {
			line += " attempts=exhausted"
		}
	}
	var observation mergeflow.ObservationError
	if errors.As(e, &observation) && observation.PullRequest > 0 && observation.PullRequest <= 2147483647 {
		line += " pull_request=" + strconv.Itoa(observation.PullRequest)
	}
	if gate := mergeflow.DiagnosticGate(e); gate != "" {
		line += " gate=" + gate
	}
	return line
}

// mergeStateLine is the bounded log line of a merge poll that did not stop
// safely. A publication stopped for a failed required check
// (mergeflow.StateRequiredCheckFailed) is logged the same way, for example
// "merge reconciliation: merge-required-check-failed pull_request=22
// reasons=checks-not-passed,native-merge-not-ready".
// A wait also names the pull request, every gate blocker and, for review
// threads, their count, for example "merge reconciliation:
// merge-waiting-for-review-threads pull_request=11
// reasons=review-threads-unresolved,native-merge-not-ready
// unresolved_threads=1". Every value is a fixed constant or a number.
func mergeStateLine(state string, wait *mergeflow.Wait) string {
	line := "merge reconciliation: " + state
	if wait == nil || wait.State != state {
		return line
	}
	line += " pull_request=" + strconv.Itoa(wait.PullRequest)
	if len(wait.Reasons) > 0 {
		line += " reasons=" + strings.Join(wait.Reasons, ",")
	}
	switch {
	case wait.UnresolvedThreadsUnknown:
		line += " unresolved_threads=unknown"
	case wait.UnresolvedThreads > 0:
		line += " unresolved_threads=" + strconv.Itoa(wait.UnresolvedThreads)
	}
	if wait.Infra.State != "" {
		// The classification that decided the stop or the wait (issues
		// #1589 and #1502), with the same bounded fields as its own line.
		state, fields := infraFields(wait.Infra)
		line += " infra=" + state + fields
	}
	return line
}

// loadExternalReviewPolicy reads the installed external review policy. An
// absent file is the default policy (disabled); any other problem refuses.
func loadExternalReviewPolicy(path string) (externalreview.Config, error) {
	f, e := os.Open(path)
	if errors.Is(e, os.ErrNotExist) {
		return externalreview.Default(), nil
	}
	if e != nil {
		return externalreview.Config{}, e
	}
	defer f.Close()
	raw, e := io.ReadAll(io.LimitReader(f, 4097))
	if e != nil {
		return externalreview.Config{}, e
	}
	return externalreview.ParseConfig(raw)
}

// loadCIFailurePolicy reads the installed CI-failure repair policy. An
// absent file is the default policy (disabled); any other problem refuses.
func loadCIFailurePolicy(path string) (cifailure.Config, error) {
	f, e := os.Open(path)
	if errors.Is(e, os.ErrNotExist) {
		return cifailure.Default(), nil
	}
	if e != nil {
		return cifailure.Config{}, e
	}
	defer f.Close()
	raw, e := io.ReadAll(io.LimitReader(f, 1025))
	if e != nil {
		return cifailure.Config{}, e
	}
	return cifailure.ParseConfig(raw)
}

// ciFailureGate runs the enabled step only for an installed, enabled
// policy. A disabled policy reads nothing and counts the decision
// "disabled"; an invalid policy stops safely. Either way the merge
// controller then records the stop as before.
func ciFailureGate(ctx context.Context, wait mergeflow.Wait, policy func() (cifailure.Config, error), run func(context.Context, mergeflow.Wait)) {
	cfg, e := policy()
	if e != nil {
		metrics.Stop("release-manager", "ci-failure-repair", "policy")
		log.Print("ci failure repair stopped safely: policy")
		return
	}
	if !cfg.Enabled {
		metrics.CIFailureRepair("disabled")
		return
	}
	run(ctx, wait)
}

// gateFailedChecks reads the failed required checks under the installed
// merge policy (mergegate.Client.FailedChecks).
type gateFailedChecks struct {
	client *mergegate.Client
	policy mergegate.Policy
}

func (g gateFailedChecks) FailedChecks(ctx context.Context, e mergegate.Expected) ([]cifailure.RawCheck, error) {
	return g.client.FailedChecks(ctx, e, g.policy)
}

// gateInfraRetry classifies the failed required checks of a head for the
// infrastructure retry (issue #1358): the gate's read-only listing of the
// failed required runs under the installed merge policy, then their job
// logs and the re-run through checkretry.
type gateInfraRetry struct {
	gates  *mergegate.Client
	client *checkretry.Client
	policy func() (mergegate.Policy, error)
}

func (g gateInfraRetry) Classify(ctx context.Context, e mergegate.Expected) (checkretry.Classification, error) {
	p, err := g.policy()
	if err != nil {
		return checkretry.Classification{}, checkretry.ErrUnavailable
	}
	runs, checks, err := g.gates.FailedRuns(ctx, e, p)
	if err != nil {
		return checkretry.Classification{}, checkretry.ErrUnavailable
	}
	return classified(ctx, g.client, e, runs, checks)
}

// ClassifyNonRequired classifies the failed checks that are not required of
// a head held only by them under strictChecks (issue #1502): the gate's
// read-only listing (mergegate.Client.FailedNonRequiredRuns), then their job
// logs through checkretry, exactly as Classify does for required checks.
func (g gateInfraRetry) ClassifyNonRequired(ctx context.Context, e mergegate.Expected) (checkretry.Classification, error) {
	p, err := g.policy()
	if err != nil {
		return checkretry.Classification{}, checkretry.ErrUnavailable
	}
	runs, checks, err := g.gates.FailedNonRequiredRuns(ctx, e, p)
	if err != nil {
		return checkretry.Classification{}, checkretry.ErrUnavailable
	}
	return classified(ctx, g.client, e, runs, checks)
}

// classified classifies listed failed runs and binds the result, also one
// returned with an error, to the checks digest of the snapshot they were
// listed from, so the merge controller decides on it only with that
// snapshot's observation (issue #1589).
func classified(ctx context.Context, client *checkretry.Client, e mergegate.Expected, runs []mergegate.FailedRun, checks string) (checkretry.Classification, error) {
	cls, err := client.Classify(ctx, e, runs)
	cls.ChecksSHA256 = checks
	return cls, err
}

func (g gateInfraRetry) Rerun(ctx context.Context, c checkretry.Classification) error {
	return g.client.Rerun(ctx, c)
}

// infraRetryLine is the bounded log line of one infrastructure
// classification, for example "merge infrastructure retry: rerun-requested
// pull_request=98 signature=registry-rate-limit". Every value is a fixed
// constant (the state, a signature ID of the shipped table, a cause) or a
// number; anything else is "unknown". It never carries log text.
func infraRetryLine(o mergeflow.InfraOutcome) string {
	state, fields := infraFields(o)
	return "merge infrastructure retry: " + state + " pull_request=" + strconv.Itoa(o.PullRequest) + fields
}

// infraFields are the bounded fields of one infrastructure classification:
// the state, then the signature and the cause, each a fixed value of its
// closed set or "unknown", and "checks=non-required" for the classification
// of checks that are not required (issue #1502).
func infraFields(o mergeflow.InfraOutcome) (string, string) {
	state, signature, cause := "unknown", "unknown", "unknown"
	for _, s := range mergeflow.InfraStates {
		if s == o.State {
			state = s
		}
	}
	for _, s := range append([]string{""}, checkretry.DefaultTable().IDs()...) {
		if s == o.Signature {
			signature = s
		}
	}
	for _, s := range mergeflow.InfraCauses {
		if s == o.Cause {
			cause = s
		}
	}
	fields := ""
	if signature != "" {
		fields += " signature=" + signature
	}
	if cause != "" {
		fields += " cause=" + cause
	}
	if o.NonRequired {
		fields += " checks=non-required"
	}
	return state, fields
}

// ciFailureLine is the bounded log line of one CI-failure repair decision:
// a fixed state and counts only, never check or annotation text.
func ciFailureLine(pullRequest int, o cifailureflow.Outcome) string {
	state := "unknown"
	for _, s := range cifailureflow.States {
		if s == o.State {
			state = s
		}
	}
	return "ci failure repair: " + state + " pull_request=" + strconv.Itoa(pullRequest) + " checks=" + strconv.Itoa(o.Checks) +
		" annotations=" + strconv.Itoa(o.Annotations) + " summaries=" + strconv.Itoa(o.Summaries) + " truncated=" + strconv.FormatBool(o.Truncated)
}

// mergeTick is one merge loop poll: the journal sweep first, whatever the
// policy says (rows left in intent while the feature was enabled would
// otherwise block every later configuration upgrade; it touches no forge),
// then the merge poll, then external review on the wait it reports.
func mergeTick(ctx context.Context, db externalReviewSweeper, poll func(context.Context) *mergeflow.Wait, review func(context.Context, *mergeflow.Wait)) {
	sweepExternalReview(ctx, db)
	review(ctx, poll(ctx))
}

// externalReviewGate runs the enabled step only for a wait on unresolved
// threads and an installed, enabled policy. A wait on anything else reads
// no policy; an invalid policy stops safely.
func externalReviewGate(ctx context.Context, wait *mergeflow.Wait, policy func() (externalreview.Config, error), run func(context.Context, *mergeflow.Wait)) {
	if !externalReviewApplies(wait) {
		return
	}
	cfg, e := policy()
	if e != nil {
		metrics.Stop("release-manager", "external-review", "policy")
		log.Print("external review stopped safely: policy")
		return
	}
	if !cfg.Enabled {
		return
	}
	run(ctx, wait)
}

// externalReviewPlanner builds the planner for one step. Self is the
// publication credential's login: without it, ai-sdlc's own replies would
// make every thread it answered look human (safe, but nothing resolves).
func externalReviewPlanner(db *store.DB, policy func() (externalreview.Config, error), threads externalreviewflow.Threads, writer externalreviewflow.Forge, credential forge.Credential) externalreviewflow.Planner {
	return externalreviewflow.Planner{DB: db, Policy: policy, Threads: threads, Forge: writer, Self: credential.ActorLogin}
}

// externalReviewApplies reports whether a merge wait is one external review
// planning acts on: a pull request the gate holds on unresolved threads.
func externalReviewApplies(wait *mergeflow.Wait) bool {
	return wait != nil && hasReason(wait.Reasons, mergegate.ReasonThreadsUnresolved)
}

type externalReviewSweeper interface {
	SweepExternalReviewIntents(context.Context) (int64, error)
}

// sweepExternalReview records stranded external review intents uncertain
// (store.SweepExternalReviewIntents) and logs a bounded line when it changed
// any.
func sweepExternalReview(ctx context.Context, db externalReviewSweeper) {
	n, e := db.SweepExternalReviewIntents(ctx)
	if e != nil {
		metrics.Stop("release-manager", "external-review", "sweep")
		log.Print("external review stopped safely: sweep")
		return
	}
	if n > 0 {
		log.Print("external review: swept stranded journal rows=" + strconv.FormatInt(n, 10))
	}
}

func hasReason(reasons []string, want string) bool {
	for _, r := range reasons {
		if r == want {
			return true
		}
	}
	return false
}

// externalReviewLine is the bounded log line of one planning step: a fixed
// state and counts only, never thread text.
func externalReviewLine(pullRequest int, o externalreviewflow.Outcome) string {
	state := "unknown"
	for _, s := range externalreviewflow.States {
		if s == o.State {
			state = s
		}
	}
	return "external review: " + state + " pull_request=" + strconv.Itoa(pullRequest) + " items=" + strconv.Itoa(o.Items) +
		" not_applicable=" + strconv.Itoa(o.NotApplicable) + " replied=" + strconv.Itoa(o.Replied) + " resolved=" + strconv.Itoa(o.Resolved) + " uncertain=" + strconv.Itoa(o.Uncertain) + " person_joined=" + strconv.Itoa(o.PersonJoined)
}

// sampleMergeWait records the latest waits the rotation holds. It does not
// depend on what one poll handled (a queued request, a reconciliation or a
// stop), so the gauges do not drop while a pull request still waits.
func sampleMergeWait(w mergeflow.WaitSummary) {
	metrics.MergeWaiting(w.Reasons, w.UnresolvedThreads)
	metrics.MergeParked(w.Parked)
}

// countDelivery counts the outcome of one claimed publication or merge
// attempt. Idle, quarantined and other standing states are not attempts.
func countDelivery(state string) {
	if outcome := deliveryOutcome(state); outcome != "" {
		metrics.Delivery(outcome)
	}
}

func deliveryOutcome(state string) string {
	switch state {
	case "pull-request-published":
		return "published"
	case "publication-stopped":
		return "publication-stopped"
	case "merge-complete":
		return "merged"
	case "merge-stopped":
		return "merge-stopped"
	case mergeflow.StateRequiredCheckFailed:
		return "required-check-failed"
	case mergeflow.StateInfraRetry:
		return "required-check-infra-retry"
	case mergeflow.StateNonRequiredCheckInfraFailure:
		return "non-required-check-infra-failure"
	case mergeflow.StateNonRequiredCheckFailed:
		return "non-required-check-failed"
	}
	return ""
}

// sampleMergeQuarantine records whether an uncertain merge effect quarantines
// merges. A journal that cannot be read is dropped from the output rather than
// left at its last value.
func sampleMergeQuarantine(ctx context.Context, db *store.DB, policy func() (authority.Policy, intake.Config, string, error)) {
	journal := store.NewMergeJournal(db, func() (authority.Policy, error) { p, _, _, e := policy(); return p, e })
	blocked, e := journal.MergeBlocked(ctx)
	if e != nil {
		metrics.ForgetQuarantined("merge")
		return
	}
	metrics.Quarantined("merge", blocked)
}

// strandingStep records the publications an upgrade stranded (issue #1508):
// one bounded line and metric per newly stranded publication, and one line
// per supersession outcome. It never stops the merge loop.
func strandingStep(ctx context.Context, db *store.DB, r mergeflow.Runtime) {
	state, e := r.Strandings(ctx, db, r.Superseder, func(s store.MergeStranding) {
		metrics.MergeStranded(s.Reason)
		log.Print(mergeflow.StrandingLine(s))
	})
	if e != nil {
		metrics.Stop("release-manager", "merge-stranding", metrics.Unclassified)
		log.Print("merge stranding reconciliation stopped safely")
		return
	}
	if state != mergeflow.StrandingIdle {
		log.Print("merge reconciliation: " + state)
	}
	// The merge writer also deletes the publication branch of a retried pull
	// request it closed (issues #1587, #1360): one per poll, never stopping
	// the merge loop.
	deleter, _ := r.Superseder.(mergeflow.BranchDeleter)
	state, e = r.RetiredBranches(ctx, db, deleter)
	if e != nil {
		metrics.Stop("release-manager", "merge-retired-branch", metrics.Unclassified)
		log.Print("merge retired branch reconciliation stopped safely")
		return
	}
	if state != mergeflow.RetiredBranchIdle {
		log.Print("merge reconciliation: " + state)
	}
}
