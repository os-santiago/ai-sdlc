package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/deliveryflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// The operator subcommands of the approval gate (docs/operations/delivery-controller.md#approval-gate).
// Like the quarantine subcommands they run in the delivery controller's own
// pod (kubectl exec), with its own database identity: list-approvals reads
// the runs held before their production patch, approve-delivery records an
// operator's approval of one held run (who and why, for the released image
// its hold names, at the database time). Neither touches the cluster, the
// registry or the forge, and neither prints a credential. Who may approve is
// who may exec into the controller pod (Kubernetes RBAC, audited by the API
// server), since the controller role itself holds the approval insert; the
// journal records the actor they state. Only a run of the installed
// repository is approved.
const (
	approvalsVersion = "ai-sdlc.delivery-approvals/v1"
	approveVersion   = "ai-sdlc.delivery-approval/v1"
)

// approvalJournal is the part of the delivery journal the subcommands use
// (*store.DB implements it).
type approvalJournal interface {
	DeliveryApprovals(ctx context.Context, repository string) ([]store.DeliveryApprovalHold, error)
	ApproveDelivery(ctx context.Context, repository, runID, actor, note string, timeout time.Duration) (store.DeliveryApproval, error)
}

type approvalItem struct {
	Run      string    `json:"run"`
	Merge    string    `json:"merge"`
	Module   string    `json:"module"`
	Issue    int       `json:"issue"`
	Revision string    `json:"revision"`
	Image    string    `json:"image"`
	Since    time.Time `json:"since"`
	// ExpiresAt is when the controller stops the hold safely without an
	// approval (the installation's deadline).
	ExpiresAt  time.Time  `json:"expiresAt"`
	ApprovedAt *time.Time `json:"approvedAt,omitempty"`
}

type approvalList struct {
	Version    string         `json:"version"`
	Repository string         `json:"repository"`
	Approvals  []approvalItem `json:"approvals"`
}

type approveResult struct {
	Version    string    `json:"version"`
	Run        string    `json:"run"`
	Repository string    `json:"repository"`
	Module     string    `json:"module"`
	Image      string    `json:"image"`
	Recorded   bool      `json:"recorded"`
	ApprovedAt time.Time `json:"approvedAt"`
}

var errApprovalUsage = errors.New("usage: list-approvals | approve-delivery --run <delivery-run-id> --actor <name> --note <reason>")

// approvalCommand reports whether args name an approval subcommand.
func approvalCommand(args []string) bool {
	return len(args) > 0 && (args[0] == "list-approvals" || args[0] == "approve-delivery")
}

// approvalTimeout is the installation's approval deadline
// (AI_SDLC_DELIVERY_APPROVAL_TIMEOUT, chart delivery.approval.timeoutHours).
func approvalTimeout() (time.Duration, error) {
	return duration("AI_SDLC_DELIVERY_APPROVAL_TIMEOUT", deliveryflow.DefaultApprovalTimeout, store.MinApprovalTimeout, store.MaxApprovalTimeout)
}

// operateApproval runs one approval subcommand and writes its JSON answer to
// out. timeout is the controller's approval deadline.
func operateApproval(ctx context.Context, args []string, journal approvalJournal, repository func() (string, error), timeout time.Duration, out io.Writer) error {
	if !approvalCommand(args) {
		return errApprovalUsage
	}
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	switch args[0] {
	case "list-approvals":
		if len(args) != 1 {
			return errApprovalUsage
		}
		repo, err := repository()
		if err != nil {
			return errors.New("the installed delivery scope is unavailable")
		}
		holds, err := journal.DeliveryApprovals(ctx, repo)
		if err != nil {
			return errors.New("the delivery journal is unavailable")
		}
		list := approvalList{Version: approvalsVersion, Repository: repo, Approvals: []approvalItem{}}
		for _, h := range holds {
			list.Approvals = append(list.Approvals, approvalItem{Run: h.RunID, Merge: h.MergeID, Module: h.Module, Issue: h.IssueNumber, Revision: h.SourceSHA,
				Image: h.Image, Since: h.Since, ExpiresAt: h.Since.Add(timeout), ApprovedAt: h.ApprovedAt})
		}
		return encoder.Encode(list)
	default:
		flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
		flags.SetOutput(io.Discard)
		run := flags.String("run", "", "the held delivery run to approve")
		actor := flags.String("actor", "", "who approves it")
		note := flags.String("note", "", "the change approval (for example its ticket) and why")
		if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *run == "" || *actor == "" || *note == "" {
			return errApprovalUsage
		}
		// Only a run of the installed repository is approved.
		repo, err := repository()
		if err != nil {
			return errors.New("the installed delivery scope is unavailable")
		}
		approved, err := journal.ApproveDelivery(ctx, repo, *run, *actor, *note, timeout)
		if errors.Is(err, store.ErrDeliveryNotAwaitingApproval) {
			return errors.New("the delivery run is not awaiting approval")
		}
		if errors.Is(err, store.ErrDeliveryNewerRun) {
			return errors.New("a newer run of the module exists: approving this one could roll production back; approve the newer run instead")
		}
		if errors.Is(err, store.ErrDeliveryApprovalExpired) {
			return errors.New("the approval deadline of the delivery run has passed: it is stopped safely")
		}
		if err != nil {
			return errors.New("the approval was refused (run id, actor or note invalid) or the delivery journal is unavailable")
		}
		return encoder.Encode(approveResult{Version: approveVersion, Run: approved.RunID, Repository: approved.Repository, Module: approved.Module,
			Image: approved.Image, Recorded: approved.Recorded, ApprovedAt: approved.ApprovedAt})
	}
}
