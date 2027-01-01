package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// RepositoryQuiescenceVersion versions the inspect-repository-quiescence
// report (issue #1642).
const RepositoryQuiescenceVersion = "ai-sdlc.repository-quiescence/v1"

// RepositoryQuiescenceReport is the report the drain polls: one
// repository's counts per class (store.RepositoryQuiescence), whether
// anything is in flight, and whether it is quiescent with no publication
// awaiting merge. It holds counts only, never a payload or identifier.
type RepositoryQuiescenceReport struct {
	Version    string                     `json:"version"`
	Repository string                     `json:"repository"`
	Counts     store.RepositoryQuiescence `json:"counts"`
	Busy       bool                       `json:"busy"`
	Quiescent  bool                       `json:"quiescent"`
}

// inspectRepositoryQuiescence reads {"databaseURL","repository"} from
// private stdin (the connection is never an argument, an environment value
// or a diagnostic) and writes the report. Every refusal is the same message
// ending with a fixed reason class (issue #1686), with no driver error or
// input echoed: ": invalid-request", ": connection-failed",
// ": maintenance-lock-busy", ": statement-timeout", ": query-failed" (the
// store.QuiescenceReason constants), and ": maintenance-identity" for a
// connection as an identity that can never inspect, so a drain stops
// instead of polling.
func inspectRepositoryQuiescence(input io.Reader, output io.Writer) error {
	denied := func(reason string) error { return errors.New("repository quiescence inspection denied: " + reason) }
	raw, err := io.ReadAll(io.LimitReader(input, 16*1024+1))
	if err != nil || len(raw) > 16*1024 {
		return denied(store.QuiescenceReasonInvalidRequest)
	}
	var request struct {
		DatabaseURL string `json:"databaseURL"`
		Repository  string `json:"repository"`
	}
	if !exactInstallFields(raw, []string{"databaseURL", "repository"}, nil) || authority.DecodeStrict(raw, &request) != nil ||
		request.DatabaseURL == "" || len(request.DatabaseURL) > 8192 || request.Repository == "" || len(request.Repository) > 201 {
		return denied(store.QuiescenceReasonInvalidRequest)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := store.Open(ctx, request.DatabaseURL)
	if err != nil {
		if store.OpenFailure(err) == store.OpenInvalidConfiguration {
			return denied(store.QuiescenceReasonInvalidRequest)
		}
		return denied(store.QuiescenceReasonConnectionFailed)
	}
	defer db.Close()
	counts, err := db.InspectRepositoryQuiescence(ctx, request.Repository)
	if errors.Is(err, store.ErrRepositoryMaintenanceIdentity) {
		// The one refusal a drain must not retry; still nothing echoed.
		return denied("maintenance-identity")
	}
	if err != nil {
		return denied(store.QuiescenceRefusalReason(err))
	}
	return json.NewEncoder(output).Encode(RepositoryQuiescenceReport{Version: RepositoryQuiescenceVersion, Repository: request.Repository,
		Counts: counts, Busy: counts.Busy(), Quiescent: counts.Quiescent(false)})
}
