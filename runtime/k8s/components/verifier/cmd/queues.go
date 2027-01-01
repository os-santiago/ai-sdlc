package main

import (
	"context"
	"log"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repairflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
)

type queuePoll func(context.Context) (string, error)

// Each reconciler first retires its acknowledged resources. Publication handoff
// cannot prevent that recovery or monopolize another queue on the next cycle.
// At most one item per queue is processed; uncertain cleanup stops new work.
func reconcileQueues(ctx context.Context, review, verify queuePoll, handoff func(context.Context) (bool, error)) {
	if verify == nil {
		return
	}
	if review != nil {
		state, err := review(ctx)
		if err != nil {
			stage := reviewflow.DiagnosticStage(err)
			metrics.Stop("verifier", "review", stage)
			// A response-policy stop also names the rules that refused the
			// reviewer's answer (closed set, issue #1856); the metric keeps
			// the stage alone.
			line := stage
			if detail := reviewflow.StopDetail(err); detail != "" {
				line += " " + detail
			}
			log.Print("independent review stopped safely: " + line)
		} else if state != "" {
			log.Print("independent review: " + state)
		}
		if !reviewflow.VerificationMayProceed(state, err) {
			return
		}
	}
	state, err := verify(ctx)
	if err != nil {
		stage := verificationflow.DiagnosticStage(err)
		metrics.Stop("verifier", "verification", stage)
		// A secret refusal also names its rule and path class, a harness
		// refusal its kind, and a refused repository-tests container its
		// role and condition (bounded constants); the metric keeps the stage
		// alone.
		line := stage
		if detail := verificationflow.StopDetail(err); detail != "" {
			line += " " + detail
		}
		log.Print("verification reconciliation stopped safely: " + line)
		// A refusal's failed runs: bounded, sanitized, untrusted repository
		// output for operators. It goes to this log only; no model, reviewer,
		// proof or database ever receives it.
		for _, diagnostic := range verificationflow.OperatorDiagnostics(err) {
			log.Print("verification diagnostic (operator only, untrusted repository output): " + diagnostic)
		}
		// A missing sandbox class stops only new claims; cleanup already
		// completed, so approved work is still handed off.
		if !verificationflow.SandboxUnavailable(err) {
			return
		}
	} else if state != "" {
		log.Print("verification reconciliation: " + state)
	}
	if handoff != nil {
		sent, err := handoff(ctx)
		if err != nil {
			metrics.Stop("verifier", "publication-handoff", metrics.Unclassified)
			log.Print("publication handoff stopped safely")
		} else if sent {
			log.Print("publication handoff dispatched")
		}
	}
}

// repairThenPublish runs the repair handoffs, then publication when it is
// enabled. A repair failure is recorded once under the repair-handoff loop
// with its bounded stage (#1015), whether or not publication runs, and never
// reaches the caller: the reconciler would count it as a publication-handoff
// stop that did not happen. It cannot starve approved publication, and the
// next cycle retries the repair as before.
func repairThenPublish(repair, publish func(context.Context) (bool, error)) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		repaired, repairErr := repair(ctx)
		if repairErr != nil {
			// The bounded step that stopped, never error text.
			stage := repairflow.FailureStage(repairErr)
			metrics.Stop("verifier", "repair-handoff", stage)
			log.Printf("repair handoff stopped safely: %s", stage)
		}
		if publish == nil {
			return repaired, nil
		}
		published, publishErr := publish(ctx)
		return repaired || published, publishErr
	}
}
