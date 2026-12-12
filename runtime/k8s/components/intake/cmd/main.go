package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/service"
)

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
			poller := intake.Poller{DB: component.DB, Config: config, Source: client, Authority: component.Authority}
			n, scanned, err := poller.Poll(ctx, time.Now())
			if err != nil {
				failing = true
				log.Print(scanIncompleteLine(err))
				return
			}
			// A poll whose cursor was not due scanned nothing: the backoff
			// continues, so it never clears failing.
			if !scanned {
				return
			}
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
