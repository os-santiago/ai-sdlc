package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The operator subcommands of a failure drill (docs/operations/delivery-controller.md#failure-drill).
// Like the quarantine and approval subcommands they run in the delivery
// controller's own pod (kubectl exec), with its own database identity:
// arm-drill records an operator's one-shot drill for a module of the
// installed manifest (who and why, at the database time, with an expiry),
// list-drills reads the armed, consumed and expired drills and the outcome of
// each consuming run. Neither touches the cluster, the registry or the
// forge, and neither prints a credential. The drill itself happens in the
// controller's next delivery of the module whose real smoke checks pass.
const (
	drillsVersion = "ai-sdlc.delivery-drills/v1"
	armVersion    = "ai-sdlc.delivery-drill/v1"
)

// defaultDrillExpiry is how long an armed drill waits for a run when
// --expires-in is not given.
const defaultDrillExpiry = 24 * time.Hour

// drillJournal is the part of the delivery journal the subcommands use
// (*store.DB implements it).
type drillJournal interface {
	ArmDeliveryDrill(ctx context.Context, repository, module, kind, actor, note string, expiry time.Duration) (store.DeliveryDrill, error)
	DeliveryDrills(ctx context.Context, repository string) ([]store.DeliveryDrill, error)
}

type drillItem struct {
	Drill     string     `json:"drill"`
	Module    string     `json:"module"`
	Kind      string     `json:"kind"`
	State     string     `json:"state"`
	Actor     string     `json:"actor"`
	Note      string     `json:"note"`
	ArmedAt   time.Time  `json:"armedAt"`
	ExpiresAt time.Time  `json:"expiresAt"`
	UsedAt    *time.Time `json:"usedAt,omitempty"`
	// Run, RunState, Reason and Cause describe the consuming run: a proven
	// drill reads failed, rolled-back, drill-smoke-failed once it finished.
	Run      string `json:"run,omitempty"`
	RunState string `json:"runState,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Cause    string `json:"cause,omitempty"`
}

type drillList struct {
	Version    string      `json:"version"`
	Repository string      `json:"repository"`
	Drills     []drillItem `json:"drills"`
}

type armResult struct {
	Version    string `json:"version"`
	Repository string `json:"repository"`
	drillItem
	// Recorded is false when the module already had an armed drill: it is
	// returned unchanged and nothing was written.
	Recorded bool `json:"recorded"`
}

func itemOf(d store.DeliveryDrill) drillItem {
	return drillItem{Drill: d.ID, Module: d.Module, Kind: d.Kind, State: d.State, Actor: d.Actor, Note: d.Note, ArmedAt: d.ArmedAt, ExpiresAt: d.ExpiresAt,
		UsedAt: d.UsedAt, Run: d.RunID, RunState: d.RunState, Reason: d.RunReason, Cause: d.RunCause}
}

var errDrillUsage = errors.New("usage: list-drills | arm-drill --module <module> --actor <name> --note <reason> [--kind smoke] [--expires-in <duration, 1m to 168h>]")

// drillCommand reports whether args name a drill subcommand.
func drillCommand(args []string) bool {
	return len(args) > 0 && (args[0] == "list-drills" || args[0] == "arm-drill")
}

// operateDrill runs one drill subcommand and writes its JSON answer to out.
// scope returns the installed repository and its delivery module names.
func operateDrill(ctx context.Context, args []string, journal drillJournal, scope func() (string, []string, error), out io.Writer) error {
	if !drillCommand(args) {
		return errDrillUsage
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	switch args[0] {
	case "list-drills":
		if len(args) != 1 {
			return errDrillUsage
		}
		repo, _, err := scope()
		if err != nil {
			return errors.New("the installed delivery scope is unavailable")
		}
		drills, err := journal.DeliveryDrills(ctx, repo)
		if err != nil {
			return errors.New("the delivery journal is unavailable")
		}
		list := drillList{Version: drillsVersion, Repository: repo, Drills: []drillItem{}}
		for _, d := range drills {
			list.Drills = append(list.Drills, itemOf(d))
		}
		return encoder.Encode(list)
	default:
		flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		module := flags.String("module", "", "the delivery module whose next run is drilled")
		actor := flags.String("actor", "", "who arms the drill")
		note := flags.String("note", "", "why (for example the exercise or its ticket)")
		kind := flags.String("kind", store.DrillKindSmoke, "the injected failure (smoke)")
		expiry := flags.Duration("expires-in", defaultDrillExpiry, "how long the drill waits for a run")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *module == "" || *actor == "" || *note == "" || *kind != store.DrillKindSmoke ||
			*expiry < store.MinDrillExpiry || *expiry > store.MaxDrillExpiry {
			return errDrillUsage
		}
		// Only a module of the installed manifest's delivery section.
		repo, modules, err := scope()
		if err != nil {
			return errors.New("the installed delivery scope is unavailable")
		}
		if !slices.Contains(modules, *module) {
			return errors.New("the module is not a delivery module of the installed manifest")
		}
		drill, err := journal.ArmDeliveryDrill(ctx, repo, *module, *kind, *actor, *note, *expiry)
		if errors.Is(err, store.ErrDeliveryDrillRefused) {
			return errors.New("the drill was refused (actor or note invalid)")
		}
		if err != nil {
			return errors.New("the delivery journal is unavailable")
		}
		return encoder.Encode(armResult{Version: armVersion, Repository: repo, drillItem: itemOf(drill), Recorded: drill.Recorded})
	}
}
