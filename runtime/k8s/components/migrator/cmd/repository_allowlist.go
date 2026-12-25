package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// RepositoryAllowlistRevisionVersion versions the record-repository-allowlist
// report and RepositoryAllowlistInspectionVersion the
// inspect-repository-allowlist report (issue #1757 S1).
const (
	RepositoryAllowlistRevisionVersion   = "ai-sdlc.repository-allowlist-revision/v1"
	RepositoryAllowlistInspectionVersion = "ai-sdlc.repository-allowlist-inspection/v1"
)

// RepositoryAllowlistRevisionReport names the recorded revision: its number,
// the digest of its document, the head digest it replaced and how many
// entries the document holds. It holds no connection or identifier.
type RepositoryAllowlistRevisionReport struct {
	Version        string `json:"version"`
	Revision       int64  `json:"revision"`
	Digest         string `json:"digest"`
	PreviousDigest string `json:"previousDigest"`
	Entries        int    `json:"entries"`
}

// RepositoryAllowlistInspectionReport is store.RepositoryAllowlistInspection
// versioned.
type RepositoryAllowlistInspectionReport struct {
	Version string `json:"version"`
	store.RepositoryAllowlistInspection
}

// The actor is gh:<GitHub login>; the login also matches connectionActor.
var (
	allowlistActor  = regexp.MustCompile(`^gh:[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	allowlistDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// recordRepositoryAllowlist reads {"databaseURL","documentJSON",
// "previousDigest","actor","reason"} from private stdin and records, as the
// maintenance identity, the document as the allowlist's next revision
// (store.RecordRepositoryAllowlist), compared and swapped on previousDigest
// (the head digest the caller read; 64 zeros for the first revision). The
// document must be in its canonical form (store.ParseRepositoryAllowlist),
// so the digest the caller computed is the one recorded. Every refusal is
// one message with no driver error or input echoed; the two refusals a
// caller acts on end with ": stale-chain" (another revision was recorded:
// read the head again) or ": invalid-chain" (the recorded chain does not
// validate: stop, nothing is appended to it).
func recordRepositoryAllowlist(input io.Reader, output io.Writer) error {
	denied := errors.New("repository allowlist denied")
	raw, err := io.ReadAll(io.LimitReader(input, 128*1024+1))
	if err != nil || len(raw) > 128*1024 {
		return denied
	}
	var request struct {
		DatabaseURL    string `json:"databaseURL"`
		DocumentJSON   string `json:"documentJSON"`
		PreviousDigest string `json:"previousDigest"`
		Actor          string `json:"actor"`
		Reason         string `json:"reason"`
	}
	if !exactInstallFields(raw, []string{"databaseURL", "documentJSON", "previousDigest", "actor", "reason"}, nil) ||
		authority.DecodeStrict(raw, &request) != nil || request.DatabaseURL == "" || len(request.DatabaseURL) > 8192 ||
		!allowlistActor.MatchString(request.Actor) || !connectionReason.MatchString(request.Reason) || !allowlistDigest.MatchString(request.PreviousDigest) {
		return denied
	}
	document, _, err := store.ParseRepositoryAllowlist([]byte(request.DocumentJSON))
	if err != nil {
		return denied
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := store.Open(ctx, request.DatabaseURL)
	if err != nil {
		return denied
	}
	defer db.Close()
	record, err := db.RecordRepositoryAllowlist(ctx, store.RepositoryAllowlistChange{Document: document, PreviousDigest: request.PreviousDigest,
		Actor: request.Actor, Reason: request.Reason})
	switch {
	case errors.Is(err, store.ErrRepositoryAllowlistStaleChain):
		return errors.New("repository allowlist denied: stale-chain")
	case errors.Is(err, store.ErrRepositoryAllowlistChain):
		return errors.New("repository allowlist denied: invalid-chain")
	case err != nil:
		return denied
	}
	return json.NewEncoder(output).Encode(RepositoryAllowlistRevisionReport{Version: RepositoryAllowlistRevisionVersion, Revision: record.Revision,
		Digest: record.Digest, PreviousDigest: record.PreviousDigest, Entries: len(document.Entries)})
}

// inspectRepositoryAllowlist reads {"databaseURL"} from private stdin and
// writes the validated allowlist chain (store.InspectRepositoryAllowlist):
// the head document (null when the chain is empty: the built-in default
// only), its digest and the newest revisions. It only reads. Every refusal
// is one message; the two a caller acts on end with ": invalid-chain" (the
// recorded chain does not validate) or ": maintenance-identity" (the
// connection is an identity that can never read it).
func inspectRepositoryAllowlist(input io.Reader, output io.Writer) error {
	denied := errors.New("repository allowlist inspection denied")
	raw, err := io.ReadAll(io.LimitReader(input, 16*1024+1))
	if err != nil || len(raw) > 16*1024 {
		return denied
	}
	var request struct {
		DatabaseURL string `json:"databaseURL"`
	}
	if !exactInstallFields(raw, []string{"databaseURL"}, nil) || authority.DecodeStrict(raw, &request) != nil || request.DatabaseURL == "" ||
		len(request.DatabaseURL) > 8192 {
		return denied
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := store.Open(ctx, request.DatabaseURL)
	if err != nil {
		return denied
	}
	defer db.Close()
	inspection, err := db.InspectRepositoryAllowlist(ctx)
	switch {
	case errors.Is(err, store.ErrRepositoryAllowlistChain):
		return errors.New("repository allowlist inspection denied: invalid-chain")
	case errors.Is(err, store.ErrRepositoryMaintenanceIdentity):
		return errors.New("repository allowlist inspection denied: maintenance-identity")
	case err != nil:
		return denied
	}
	return json.NewEncoder(output).Encode(RepositoryAllowlistInspectionReport{Version: RepositoryAllowlistInspectionVersion, RepositoryAllowlistInspection: inspection})
}
