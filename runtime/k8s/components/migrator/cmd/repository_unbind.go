package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// RepositoryUnbindVersion versions the unbind-repository report (issue
// #1757, stage S4).
const RepositoryUnbindVersion = "ai-sdlc.repository-unbind/v1"

// unbindRepository reads {"databaseURL","policyJSON","intakeConfigJSON",
// "actor","reason"} from private stdin, as disconnect-repository does: the
// binding the installation is leaving, as installed, with its policy
// already frozen. The repository and every digest are derived from those
// documents, and store.UnbindRepository ends the repository's work and
// records the installation unbound, naming the frozen policy revision. A
// policy that is not frozen is refused before any database is opened: the
// unbound runtime keeps that policy in place, so the record must name the
// frozen one.
//
// Every refusal is one message with no driver error or input echoed. The
// refusals a caller acts on end with a fixed suffix:
//   - ": not-frozen": the policy is not frozen (freeze it first);
//   - ": not-bound": the installation is not bound to this repository (the
//     newest connected-or-unbound record is not a connected record naming
//     it);
//   - ": busy": work in flight (drain first).
//
// The report reuses the disconnect report's shape, with state "unbound".
func unbindRepository(input io.Reader, output io.Writer) error {
	denied := errors.New("repository unbind denied")
	databaseURL, connection, policy, ok := readRepositoryBinding(input)
	if !ok {
		return denied
	}
	if !policy.Freeze {
		return errors.New("repository unbind denied: not-frozen")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := store.Open(ctx, databaseURL)
	if err != nil {
		return denied
	}
	defer db.Close()
	ended, err := db.UnbindRepository(ctx, connection)
	switch {
	case errors.Is(err, store.ErrRepositoryNotBound):
		return errors.New("repository unbind denied: not-bound")
	case errors.Is(err, store.ErrRepositoryBusy):
		return errors.New("repository unbind denied: busy")
	case err != nil:
		return denied
	}
	return json.NewEncoder(output).Encode(RepositoryDisconnectReport{Version: RepositoryUnbindVersion, State: store.RepositoryUnbound,
		Repository: connection.Repository, AuthorityRevision: connection.AuthorityRevision, ProjectSHA256: connection.ProjectSHA256,
		IntakeDigest: connection.IntakeDigest, WorkItems: ended.WorkItems, Executions: ended.Executions, Strandings: ended.Strandings,
		StaleIntents: ended.StaleIntents})
}
