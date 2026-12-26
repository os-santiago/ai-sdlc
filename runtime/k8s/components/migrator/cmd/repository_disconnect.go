package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// RepositoryDisconnectVersion versions the disconnect-repository report and
// RepositoryBindingVersion the inspect-repository-binding report (issue #1644).
const (
	RepositoryDisconnectVersion = "ai-sdlc.repository-disconnect/v1"
	RepositoryBindingVersion    = "ai-sdlc.repository-binding-inspection/v1"
)

// RepositoryDisconnectReport names the departing binding (public digests)
// and what the disconnect ended (store.RepositoryDisconnect): counts only.
type RepositoryDisconnectReport struct {
	Version           string `json:"version"`
	State             string `json:"state"`
	Repository        string `json:"repository"`
	AuthorityRevision string `json:"authorityRevision"`
	ProjectSHA256     string `json:"projectSHA256"`
	IntakeDigest      string `json:"intakeDigest"`
	WorkItems         int    `json:"workItems"`
	Executions        int    `json:"executions"`
	Strandings        int    `json:"strandings"`
	StaleIntents      int    `json:"staleIntents"`
}

// RepositoryBindingReport is store.RepositoryBindingInspection versioned.
type RepositoryBindingReport struct {
	Version string `json:"version"`
	store.RepositoryBindingInspection
}

// disconnectRepository reads {"databaseURL","policyJSON","intakeConfigJSON",
// "actor","reason"} from private stdin: the departing repository's binding
// as it was installed (the rotation's snapshot of it). The repository and
// every digest are derived from those documents, as record-repository-
// connection does, and store.DisconnectRepository ends the repository's
// work and records the disconnect. Every refusal is one message with no
// driver error or input echoed; the two refusals a caller acts on end with
// ": served" (the installation still serves it: rebind or unbind first) or ": busy"
// (work in flight: drain first).
func disconnectRepository(input io.Reader, output io.Writer) error {
	denied := errors.New("repository disconnect denied")
	databaseURL, connection, _, ok := readRepositoryBinding(input)
	if !ok {
		return denied
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := store.Open(ctx, databaseURL)
	if err != nil {
		return denied
	}
	defer db.Close()
	ended, err := db.DisconnectRepository(ctx, connection)
	switch {
	case errors.Is(err, store.ErrRepositoryServed):
		return errors.New("repository disconnect denied: served")
	case errors.Is(err, store.ErrRepositoryBusy):
		return errors.New("repository disconnect denied: busy")
	case err != nil:
		return denied
	}
	return json.NewEncoder(output).Encode(RepositoryDisconnectReport{Version: RepositoryDisconnectVersion, State: store.RepositoryDisconnected,
		Repository: connection.Repository, AuthorityRevision: connection.AuthorityRevision, ProjectSHA256: connection.ProjectSHA256,
		IntakeDigest: connection.IntakeDigest, WorkItems: ended.WorkItems, Executions: ended.Executions, Strandings: ended.Strandings,
		StaleIntents: ended.StaleIntents})
}

// readRepositoryBinding reads {"databaseURL","policyJSON","intakeConfigJSON",
// "actor","reason"} from private stdin (at most 256 KiB, exact fields) and
// derives the connection record from the documents: the policy's
// repository, revision and project digest and the intake configuration's
// digest, as the runtime derives them. ok is false for any malformed input
// or documents that do not bind one repository; nothing is echoed.
func readRepositoryBinding(input io.Reader) (string, store.RepositoryConnection, authority.Policy, bool) {
	raw, err := io.ReadAll(io.LimitReader(input, 256*1024+1))
	if err != nil || len(raw) > 256*1024 {
		return "", store.RepositoryConnection{}, authority.Policy{}, false
	}
	var request struct {
		DatabaseURL      string `json:"databaseURL"`
		PolicyJSON       string `json:"policyJSON"`
		IntakeConfigJSON string `json:"intakeConfigJSON"`
		Actor            string `json:"actor"`
		Reason           string `json:"reason"`
	}
	if !exactInstallFields(raw, []string{"databaseURL", "policyJSON", "intakeConfigJSON", "actor", "reason"}, nil) ||
		authority.DecodeStrict(raw, &request) != nil || request.DatabaseURL == "" || len(request.DatabaseURL) > 8192 ||
		!connectionActor.MatchString(request.Actor) || !connectionReason.MatchString(request.Reason) {
		return "", store.RepositoryConnection{}, authority.Policy{}, false
	}
	var policy authority.Policy
	if authority.DecodeStrict([]byte(request.PolicyJSON), &policy) != nil || policy.Validate() != nil {
		return "", store.RepositoryConnection{}, authority.Policy{}, false
	}
	var config intake.Config
	if authority.DecodeStrict([]byte(request.IntakeConfigJSON), &config) != nil || config.Validate(policy.Repository) != nil {
		return "", store.RepositoryConnection{}, authority.Policy{}, false
	}
	return request.DatabaseURL, store.RepositoryConnection{Repository: policy.Repository, AuthorityRevision: policy.Revision(),
		ProjectSHA256: policy.ProjectSHA256, IntakeDigest: config.Digest(), Actor: request.Actor, Reason: request.Reason}, policy, true
}

// inspectRepositoryBinding reads {"databaseURL","repository",
// "intakeConfigJSON"} from private stdin (the intake configuration installed
// for the repository: its digest, derived here as the intake derives it,
// keys the intake cursor) and writes the repository's binding observations
// (store.InspectRepositoryBinding). Every refusal is one message.
func inspectRepositoryBinding(input io.Reader, output io.Writer) error {
	denied := errors.New("repository binding inspection denied")
	raw, err := io.ReadAll(io.LimitReader(input, 64*1024+1))
	if err != nil || len(raw) > 64*1024 {
		return denied
	}
	var request struct {
		DatabaseURL      string `json:"databaseURL"`
		Repository       string `json:"repository"`
		IntakeConfigJSON string `json:"intakeConfigJSON"`
	}
	if !exactInstallFields(raw, []string{"databaseURL", "repository", "intakeConfigJSON"}, nil) || authority.DecodeStrict(raw, &request) != nil ||
		request.DatabaseURL == "" || len(request.DatabaseURL) > 8192 {
		return denied
	}
	var config intake.Config
	if authority.DecodeStrict([]byte(request.IntakeConfigJSON), &config) != nil || config.Validate(request.Repository) != nil {
		return denied
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := store.Open(ctx, request.DatabaseURL)
	if err != nil {
		return denied
	}
	defer db.Close()
	inspection, err := db.InspectRepositoryBinding(ctx, request.Repository, config.Digest())
	if err != nil {
		return denied
	}
	return json.NewEncoder(output).Encode(RepositoryBindingReport{Version: RepositoryBindingVersion, RepositoryBindingInspection: inspection})
}
