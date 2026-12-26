package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// RepositoryConnectionVersion versions the record-repository-connection
// report (issue #1643).
const RepositoryConnectionVersion = "ai-sdlc.repository-connection/v1"

// RepositoryConnectionReport is what one recorded connection names: the
// repository and the public digests of the binding the installation now
// serves. It holds no connection, payload or identifier.
type RepositoryConnectionReport struct {
	Version           string `json:"version"`
	State             string `json:"state"`
	Repository        string `json:"repository"`
	AuthorityRevision string `json:"authorityRevision"`
	ProjectSHA256     string `json:"projectSHA256"`
	IntakeDigest      string `json:"intakeDigest"`
}

var (
	connectionActor  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,99}$`)
	connectionReason = regexp.MustCompile(`^[ -~]{1,500}$`)
)

// recordRepositoryConnection reads {"databaseURL","policyJSON",
// "intakeConfigJSON","actor","reason"} from private stdin and records, as
// the maintenance identity, that the installation connected to the policy's
// repository (store.RecordRepositoryConnection). The repository and every
// digest are derived here from the installed documents themselves, the same
// way the runtime derives them (authority.Policy.Revision,
// intake.Config.Digest), so the audit row cannot name a binding the
// installation does not hold. `repository rotate` writes it once the
// rebind is observed. Every refusal is the same message, with no driver
// error or input echoed, but for one suffix: ": unbound" while the
// installation is unbound (store.ErrRepositoryUnbound).
func recordRepositoryConnection(input io.Reader, output io.Writer) error {
	denied := errors.New("repository connection denied")
	raw, err := io.ReadAll(io.LimitReader(input, 256*1024+1))
	if err != nil || len(raw) > 256*1024 {
		return denied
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
		return denied
	}
	var policy authority.Policy
	// store.RecordRepositoryConnection refuses a policy with no project
	// binding (ProjectSHA256 must be a digest).
	if authority.DecodeStrict([]byte(request.PolicyJSON), &policy) != nil || policy.Validate() != nil {
		return denied
	}
	var config intake.Config
	if authority.DecodeStrict([]byte(request.IntakeConfigJSON), &config) != nil || config.Validate(policy.Repository) != nil {
		return denied
	}
	connection := store.RepositoryConnection{Repository: policy.Repository, AuthorityRevision: policy.Revision(),
		ProjectSHA256: policy.ProjectSHA256, IntakeDigest: config.Digest(), Actor: request.Actor, Reason: request.Reason}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := store.Open(ctx, request.DatabaseURL)
	if err != nil {
		return denied
	}
	defer db.Close()
	if err := db.RecordRepositoryConnection(ctx, connection); err != nil {
		if errors.Is(err, store.ErrRepositoryUnbound) {
			// Only repository connect binds an unbound installation again.
			return errors.New("repository connection denied: unbound")
		}
		return denied
	}
	return json.NewEncoder(output).Encode(RepositoryConnectionReport{Version: RepositoryConnectionVersion, State: store.RepositoryConnected,
		Repository: connection.Repository, AuthorityRevision: connection.AuthorityRevision, ProjectSHA256: connection.ProjectSHA256,
		IntakeDigest: connection.IntakeDigest})
}
