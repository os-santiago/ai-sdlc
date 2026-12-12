package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The operator subcommands of a held module (docs/operations/delivery-controller.md#quarantine-hold).
// They run in the delivery controller's own pod (kubectl exec), with its own
// database identity: list-quarantines reads the quarantines that hold a
// module, clear-quarantine records an operator's clear of one quarantined
// run (who and why, at the database time). Neither touches the cluster, the
// registry or the forge, and neither prints a credential.
const (
	quarantinesVersion = "ai-sdlc.delivery-quarantines/v1"
	clearVersion       = "ai-sdlc.delivery-quarantine-clear/v1"
)

// quarantineJournal is the part of the delivery journal the subcommands use
// (*store.DB implements it).
type quarantineJournal interface {
	DeliveryQuarantines(ctx context.Context, repository string) ([]store.DeliveryQuarantine, error)
	ClearDeliveryQuarantine(ctx context.Context, repository, runID, actor, note string) (store.DeliveryQuarantineClear, error)
}

type quarantineItem struct {
	Run        string    `json:"run"`
	Merge      string    `json:"merge"`
	Module     string    `json:"module"`
	Issue      int       `json:"issue"`
	Revision   string    `json:"revision"`
	Reason     string    `json:"reason"`
	Cause      string    `json:"cause,omitempty"`
	FinishedAt time.Time `json:"finishedAt"`
	Held       int       `json:"held"`
}

type quarantineList struct {
	Version     string           `json:"version"`
	Repository  string           `json:"repository"`
	Quarantines []quarantineItem `json:"quarantines"`
}

type clearResult struct {
	Version    string    `json:"version"`
	Run        string    `json:"run"`
	Repository string    `json:"repository"`
	Module     string    `json:"module"`
	Recorded   bool      `json:"recorded"`
	ClearedAt  time.Time `json:"clearedAt"`
	// StillBlocked reports a quarantine of the module that still blocks it
	// (one recorded after an earlier clear of this run).
	StillBlocked bool `json:"stillBlocked"`
}

var errUsage = errors.New("usage: list-quarantines | clear-quarantine --run <delivery-run-id> --actor <name> --note <reason>")

// operatorCommand reports whether args name an operator subcommand.
func operatorCommand(args []string) bool {
	return len(args) > 0 && (args[0] == "list-quarantines" || args[0] == "clear-quarantine")
}

// operate runs one operator subcommand and writes its JSON answer to out.
// repository returns the installed repository: only its quarantines are
// listed and only a run of it is cleared.
func operate(ctx context.Context, args []string, journal quarantineJournal, repository func() (string, error), out io.Writer) error {
	if !operatorCommand(args) {
		return errUsage
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	switch args[0] {
	case "list-quarantines":
		if len(args) != 1 {
			return errUsage
		}
		repo, err := repository()
		if err != nil {
			return errors.New("the installed delivery scope is unavailable")
		}
		quarantines, err := journal.DeliveryQuarantines(ctx, repo)
		if err != nil {
			return errors.New("the delivery journal is unavailable")
		}
		list := quarantineList{Version: quarantinesVersion, Repository: repo, Quarantines: []quarantineItem{}}
		for _, q := range quarantines {
			list.Quarantines = append(list.Quarantines, quarantineItem{Run: q.RunID, Merge: q.MergeID, Module: q.Module, Issue: q.IssueNumber, Revision: q.SourceSHA,
				Reason: q.Reason, Cause: q.Cause, FinishedAt: q.FinishedAt, Held: q.Held})
		}
		return encoder.Encode(list)
	default:
		flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		run := flags.String("run", "", "the quarantined delivery run to clear")
		actor := flags.String("actor", "", "who clears it")
		note := flags.String("note", "", "why it is safe to deliver the module again")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *run == "" || *actor == "" || *note == "" {
			return errUsage
		}
		// Only a run of the installed repository is cleared.
		repo, err := repository()
		if err != nil {
			return errors.New("the installed delivery scope is unavailable")
		}
		cleared, err := journal.ClearDeliveryQuarantine(ctx, repo, *run, *actor, *note)
		if errors.Is(err, store.ErrDeliveryNotQuarantined) {
			return errors.New("the delivery run is not quarantined")
		}
		if errors.Is(err, store.ErrDeliveryLaterQuarantine) {
			return errors.New("a later quarantine of the module blocks it: clear the newest run that list-quarantines shows")
		}
		if err != nil {
			return errors.New("the clear was refused (run id, actor or note invalid) or the delivery journal is unavailable")
		}
		return encoder.Encode(clearResult{Version: clearVersion, Run: cleared.RunID, Repository: cleared.Repository, Module: cleared.Module,
			Recorded: cleared.Recorded, ClearedAt: cleared.ClearedAt, StillBlocked: cleared.Blocked})
	}
}
