package main

import (
	"context"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/delivery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/memlimit"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/service"
)

func main() {
	// Large workspace trees: collect before the container limit (internal/memlimit).
	memlimit.Apply()
	component, err := bootstrap.Open(context.Background(), "worker")
	if err != nil {
		log.Fatal(err)
	}
	defer component.DB.Close()
	var routes []service.RouteRegistrar
	ready := component.Ready
	queues := []string{"outbox"}
	if bootstrap.CandidateEnabled() {
		queues = append(queues, "execution")
		path := os.Getenv("AI_SDLC_EXECUTION_CONFIG_PATH")
		if _, _, e := execution.LoadRuntime(path); e != nil {
			log.Fatal("candidate configuration unavailable")
		}
		gatewaySeconds, e := modelbroker.GatewayTimeoutSeconds(os.Getenv("AI_SDLC_MODEL_GATEWAY_SECONDS"))
		if e != nil {
			log.Fatal("model gateway timeout invalid")
		}
		routes = append(routes, func(mux *http.ServeMux) {
			inbox := delivery.Inbox{DB: component.DB, Target: "worker"}
			mux.Handle("POST /internal/execute-work", inbox.Handler(component.Authority, "execute-work", "/internal/execute-work", execution.Effect(func() (authority.Policy, error) { p, _, e := component.Authority(); return p, e })))
		})
		runtime := execution.Runtime{SourceCache: sourcefetch.NewCache(), Component: component, ConfigPath: path, IntakePath: os.Getenv("AI_SDLC_INTAKE_CONFIG_PATH"), APIServer: "https://kubernetes.default.svc", TokenPath: "/var/run/ai-sdlc/kubernetes/token", CAPath: "/var/run/ai-sdlc/kubernetes/ca.crt", GatewayTokenPath: "/var/run/ai-sdlc/model/token", ProviderTimeoutSeconds: gatewaySeconds, AdoptGatewayProfile: os.Getenv("AI_SDLC_MODEL_GATEWAY_PROFILE") == "benchmark"}
		// Executor pods run only in the installed sandbox RuntimeClass. Without
		// it the worker is not ready, and each poll refuses to claim work while
		// cleanup still runs; it never runs unsandboxed. A transient (unknown)
		// read within the grace keeps readiness only; claims still need a
		// successful read in the poll.
		sandbox := &bootstrap.SandboxGate{Classify: podtransport.ClassifyRuntimeClass, Grace: bootstrap.SandboxGrace}
		ready = func(ctx context.Context) error {
			if e := component.Ready(ctx); e != nil {
				return e
			}
			if e := sandbox.Check(ctx, runtime.CheckSandbox); e != nil {
				return e
			}
			return runtime.Ready(ctx)
		}
		stop := bootstrap.Periodic(5*time.Second, func(ctx context.Context) {
			state, e := runtime.PollOnce(ctx)
			if e != nil {
				log.Print(candidateStopped(e))
				if diagnostic := sccDiagnostic(e); diagnostic != "" {
					log.Print(diagnostic)
				}
			} else if state != "" {
				log.Print("candidate reconciliation: " + state)
			}
		})
		defer stop()
		// Repository readiness (docs/operations/repository-readiness.md):
		// one attempt at a time, each bounded by readiness.AttemptBoundFor, on
		// its own loop so a long attempt never delays generation work. It
		// runs catalog pipelines only and calls no model.
		stopReadiness := bootstrap.Periodic(30*time.Second, func(ctx context.Context) {
			report, ran, e := runtime.PollReadiness(ctx)
			switch {
			case e != nil:
				metrics.Stop("worker", "repository-readiness", metrics.Unclassified)
				log.Print("repository readiness stopped safely; the record's lease lapses and a later attempt retries")
			case ran:
				log.Print(report.Line())
			}
		})
		defer stopReadiness()
	}
	defer component.StartQueueSampler(queues...)()
	err = service.RunWithReadiness(service.Metadata{
		Name:           "worker",
		Responsibility: "coordinate isolated implementation attempts",
		Consumes:       []string{"WorkItemReady.v1"},
		Produces:       []string{"ImplementationAttemptDecided.v1"},
	}, ready, routes...)
	if err != nil {
		log.Fatal(err)
	}
}

// candidateStopped counts a stopped candidate cycle under its bounded
// diagnostic stage and returns the log line, which names only that stage and
// finite flags.
func candidateStopped(e error) string {
	code, recorded := execution.WorkerFailureDiagnostic(e)
	stage := execution.DiagnosticStage(e)
	metrics.Stop("worker", "candidate", stage)
	line := "candidate reconciliation stopped safely: " + stage + " cleanupPending=" + strconv.FormatBool(execution.CleanupPending(e)) + " workerExitCode=" + strconv.Itoa(int(code)) + " failureRecorded=" + strconv.FormatBool(recorded)
	// A stopped model call names its request: the mailbox sequence, how long
	// the controller held it and what was left of its window (#1016).
	if sequence, held, left, ok := execution.ModelRequestDiagnostic(e); ok {
		line += " request=" + strconv.FormatUint(sequence, 10) + " requestHeldSeconds=" + strconv.FormatInt(held, 10) + " requestWindowLeftSeconds=" + strconv.FormatInt(left, 10)
	}
	if trace := execution.GenerationTraceDiagnostic(e); trace != "" {
		line += " trace=" + trace
	}
	// A step-budget or livelock run that left no change after reading only
	// names that (#1845), with its repeated identical reads when known: a
	// fixed name and an integer, from the trace's counts.
	if rereads, ok := execution.GenerationExplorationDiagnostic(e); ok {
		line += " noProgress=" + execution.ExplorationBudgetStop
		if rereads >= 0 {
			line += " rereads=" + strconv.Itoa(rereads)
		}
	}
	// An initial generation that proposed no change names why, from a fixed
	// cause set, with bounded counts and no model text (#1331).
	if cause, counts, ok := execution.NoChangeDiagnostic(e); ok {
		line += " noChange=" + cause + " noChangeCounts=" + counts
	}
	// A generation-syntax stop (or an engine-budget-seconds or
	// engine-budget-steps stop, #1865) names the first unparseable changed
	// file and its line, from the launcher's termination record (#1831): a clean
	// repository path and an integer, never source text or a parser message.
	if path, syntaxLine, ok := execution.GenerationSyntaxDiagnostic(e); ok {
		line += " syntaxFile=" + path + " syntaxLine=" + strconv.Itoa(syntaxLine)
	}
	// A worker exit names SCC's original termination, which the launcher's
	// code can collapse to 1 or 124 (#1030): a bounded label and a flag.
	if scc, ok := execution.SCCTerminationDiagnostic(e); ok {
		line += " scc=" + scc.Label + " sccRunEnded=" + strconv.FormatBool(scc.RunEnded)
	}
	return line
}

// sccDiagnostic is the operator-only line with the sanitized tail of SCC's
// stderr from a worker-exit stop, or "" when the stop carries none. The tail
// is untrusted SCC output (it can quote repository or model text): it was
// redacted and bounded by the launcher and again by the controller, it is
// Go-quoted onto one line, and it goes to this log only, never to a model,
// the reviewer, a metric or the database.
func sccDiagnostic(e error) string {
	scc, ok := execution.SCCTerminationDiagnostic(e)
	if !ok || scc.Tail == "" {
		return ""
	}
	return "worker diagnostic (operator only, untrusted SCC output): scc=" + scc.Label + " stderr=" + strconv.Quote(scc.Tail)
}
