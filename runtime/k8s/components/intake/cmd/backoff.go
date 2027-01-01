package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
)

// The operator subcommand of a backed-off intake (docs/operations/intake-backoff.md).
// It runs in the intake's own pod (kubectl exec), with its own database
// identity: reset-backoff makes the installed repository's cursor due now,
// clears its failure count and records who reset it and why. It never calls
// the forge, never touches the cluster and never prints a credential.
const resetVersion = "ai-sdlc.intake-backoff-reset/v1"

// backoffResetter is the part of the poller the subcommands use
// (intake.Poller implements it).
type backoffResetter interface {
	ResetBackoff(ctx context.Context, actor, note string) (intake.BackoffReset, error)
	RecheckReadiness(ctx context.Context, base, actor, note string) (intake.ReadinessRecheck, error)
}

// recheckVersion identifies recheck-readiness's answer: the operator's
// re-check of a base revision's repository readiness
// (docs/operations/repository-readiness.md). It returns the record to
// pending and records who asked and why; the worker runs it again.
const recheckVersion = "ai-sdlc.repository-readiness-recheck/v1"

type recheckResult struct {
	Version      string `json:"version"`
	Repository   string `json:"repository"`
	BaseRevision string `json:"baseRevision"`
	Before       string `json:"before"`
	Requested    bool   `json:"requested"`
}

var errRecheckUsage = errors.New("usage: recheck-readiness --actor <name> --note <reason> [--revision <40-hex base revision>]")

type resetResult struct {
	Version        string    `json:"version"`
	Repository     string    `json:"repository"`
	Recorded       bool      `json:"recorded"`
	FailuresBefore int       `json:"failuresBefore"`
	NextPollBefore time.Time `json:"nextPollBefore"`
	ResetAt        time.Time `json:"resetAt,omitzero"`
}

var errUsage = errors.New("usage: reset-backoff --actor <name> --note <reason>")

// operatorCommand reports whether args name an operator subcommand.
func operatorCommand(args []string) bool {
	return len(args) > 0 && (args[0] == "reset-backoff" || args[0] == "recheck-readiness")
}

// operate runs the operator subcommand and writes its JSON answer to out.
func operate(ctx context.Context, args []string, resetter backoffResetter, out io.Writer) error {
	if !operatorCommand(args) {
		return errUsage
	}
	if args[0] == "recheck-readiness" {
		return recheck(ctx, args, resetter, out)
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	actor := flags.String("actor", "", "who resets the backoff")
	note := flags.String("note", "", "why the cause of the failed scans is fixed")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *actor == "" || *note == "" {
		return errUsage
	}
	reset, err := resetter.ResetBackoff(ctx, *actor, *note)
	switch {
	case errors.Is(err, intake.ErrNoCursor):
		return errors.New("the intake has no cursor for the installed configuration yet: nothing to reset")
	case errors.Is(err, intake.ErrScanInProgress):
		return errors.New("a scan holds the intake cursor: retry after it ends (at most two minutes)")
	case err != nil:
		return errors.New("the reset was refused (actor or note invalid) or the intake journal is unavailable")
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(resetResult{Version: resetVersion, Repository: reset.Repository, Recorded: reset.Recorded,
		FailuresBefore: reset.FailuresBefore, NextPollBefore: reset.NextPollBefore, ResetAt: reset.ResetAt})
}

// recheck runs recheck-readiness: without --revision it re-checks the newest
// readiness record's base revision.
func recheck(ctx context.Context, args []string, resetter backoffResetter, out io.Writer) error {
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	actor := flags.String("actor", "", "who asks for the re-check")
	note := flags.String("note", "", "why the repository may be ready now")
	revision := flags.String("revision", "", "the base revision to re-check (default: the newest record's)")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *actor == "" || *note == "" {
		return errRecheckUsage
	}
	result, err := resetter.RecheckReadiness(ctx, *revision, *actor, *note)
	switch {
	case errors.Is(err, intake.ErrNoReadiness):
		return errors.New("no readiness record for that base revision (or the repository has none yet): only a revision the intake requested can be re-checked; the intake requests the base-branch head with the next eligible issue or head refresh")
	case err != nil:
		return errors.New("the re-check was refused (actor, note or revision invalid) or the intake journal is unavailable")
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(recheckResult{Version: recheckVersion, Repository: result.Repository, BaseRevision: result.BaseRevision,
		Before: result.Before, Requested: result.Before != "running"})
}
