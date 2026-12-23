package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// StrandingInspectionCommand is the read-only subcommand the upgrade
// preflight runs in the release manager's container (kubectl exec, issue
// #1674): `/component inspect-stranding-candidates OWNER/REPO`. It reads the
// release manager's own selection (store.InspectStrandingCandidates) with
// the release manager's database credential, writes nothing, starts no
// loop and prints one report: counts and pull request numbers only.
const StrandingInspectionCommand = "inspect-stranding-candidates"

// StrandingInspectionVersion versions the report; the installer refuses any
// other.
const StrandingInspectionVersion = "ai-sdlc.stranding-candidates/v1"

// StrandingInspectionMarker is the release manager pod annotation that
// says its image has this subcommand. The installer execs only into a pod
// that carries it: an older image would start a second release manager
// instead of answering.
const StrandingInspectionMarker = "ai-sdlc.os-santiago.dev/stranding-inspection"

var errStrandingInspection = errors.New("stranding inspection denied")

type strandingReport struct {
	Version                 string `json:"version"`
	Candidates              int    `json:"candidates"`
	CandidatePullRequests   []int  `json:"candidatePullRequests"`
	Superseding             int    `json:"superseding"`
	SupersedingPullRequests []int  `json:"supersedingPullRequests"`
}

type strandingInspector interface {
	InspectStrandingCandidates(context.Context, string) (store.StrandingInspection, error)
}

// inspectStrandings writes the report of repository; every refusal is the
// same message, never a driver error, the connection or row content.
func inspectStrandings(ctx context.Context, db strandingInspector, repository string, output io.Writer) error {
	inspection, err := db.InspectStrandingCandidates(ctx, repository)
	if err != nil {
		return errStrandingInspection
	}
	return json.NewEncoder(output).Encode(strandingReport{Version: StrandingInspectionVersion,
		Candidates: len(inspection.Candidates), CandidatePullRequests: inspection.Candidates,
		Superseding: len(inspection.Superseding), SupersedingPullRequests: inspection.Superseding})
}

// runStrandingInspection is the subcommand: args after the command name.
func runStrandingInspection(args []string, output io.Writer) error {
	return runStrandingInspectionWith(args, os.Getenv("DATABASE_URL"), output, openStrandingStore)
}

type strandingStore interface {
	strandingInspector
	Close() error
}

func openStrandingStore(ctx context.Context, url string) (strandingStore, error) {
	return store.Open(ctx, url)
}

// runStrandingInspectionWith opens the database only for exactly one
// repository argument and a component credential.
func runStrandingInspectionWith(args []string, databaseURL string, output io.Writer, open func(context.Context, string) (strandingStore, error)) error {
	if len(args) != 1 || databaseURL == "" {
		return errStrandingInspection
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := open(ctx, databaseURL)
	if err != nil {
		return errStrandingInspection
	}
	defer db.Close()
	return inspectStrandings(ctx, db, args[0], output)
}
