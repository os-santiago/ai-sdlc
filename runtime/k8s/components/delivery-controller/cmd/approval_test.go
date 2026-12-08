package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type fakeApprovals struct {
	holds      []store.DeliveryApprovalHold
	listErr    error
	approvals  []string
	approveErr error
	recorded   map[string]bool
	timeout    time.Duration
}

func (f *fakeApprovals) DeliveryApprovals(ctx context.Context, repository string) ([]store.DeliveryApprovalHold, error) {
	return f.holds, f.listErr
}

func (f *fakeApprovals) ApproveDelivery(ctx context.Context, repository, runID, actor, note string, timeout time.Duration) (store.DeliveryApproval, error) {
	f.approvals = append(f.approvals, repository+"|"+runID+"|"+actor+"|"+note)
	f.timeout = timeout
	if f.approveErr != nil {
		return store.DeliveryApproval{}, f.approveErr
	}
	if f.recorded == nil {
		f.recorded = map[string]bool{}
	}
	first := !f.recorded[runID]
	f.recorded[runID] = true
	return store.DeliveryApproval{RunID: runID, Repository: "example-org/super-heroes", Module: "rest-villains", Image: approvalImage, Recorded: first,
		ApprovedAt: time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)}, nil
}

const approvalImage = "registry.ai-sdlc-delivery.svc.cluster.local:5000/rest-villains@sha256:" + "f05cd7148a30fd9d39ee8d4f7e9dd2fd11ad9e953729238b73eaa44a498c34aa"

func TestOperatorListsAndApprovesHeldRuns(t *testing.T) {
	run := "delivery-" + strings.Repeat("a", 64)
	since := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	journal := &fakeApprovals{holds: []store.DeliveryApprovalHold{{RunID: run, MergeID: "merge-" + strings.Repeat("b", 64), Module: "rest-villains",
		IssueNumber: 31, SourceSHA: strings.Repeat("c", 40), Image: approvalImage, Since: since}}}
	var out bytes.Buffer
	if err := operateApproval(context.Background(), []string{"list-approvals"}, journal, repo, 4*time.Hour, &out); err != nil {
		t.Fatal(err)
	}
	var list approvalList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil || list.Version != approvalsVersion || list.Repository != "example-org/super-heroes" ||
		len(list.Approvals) != 1 || list.Approvals[0].Run != run || list.Approvals[0].Image != approvalImage || !list.Approvals[0].ExpiresAt.Equal(since.Add(4*time.Hour)) ||
		list.Approvals[0].ApprovedAt != nil {
		t.Fatal("list", out.String(), err)
	}
	out.Reset()
	if err := operateApproval(context.Background(), []string{"list-approvals"}, &fakeApprovals{}, repo, time.Hour, &out); err != nil || !strings.Contains(out.String(), `"approvals": []`) {
		t.Fatal("empty list", out.String(), err)
	}
	// The approval is idempotent and bound to the controller's deadline.
	for i, recorded := range []bool{true, false} {
		out.Reset()
		if err := operateApproval(context.Background(), []string{"approve-delivery", "--run", run, "--actor", "change-board", "--note", "CHG-1234 approved"}, journal, repo, 4*time.Hour, &out); err != nil {
			t.Fatal(i, err)
		}
		var result approveResult
		if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Version != approveVersion || result.Run != run || result.Recorded != recorded ||
			result.Image != approvalImage || result.Module != "rest-villains" {
			t.Fatal(i, out.String(), err)
		}
	}
	if len(journal.approvals) != 2 || journal.approvals[0] != "example-org/super-heroes|"+run+"|change-board|CHG-1234 approved" || journal.timeout != 4*time.Hour {
		t.Fatal(journal.approvals, journal.timeout)
	}
}

func TestApprovalCommandsRefuseBadArgumentsAndSanitizeErrors(t *testing.T) {
	run := "delivery-" + strings.Repeat("a", 64)
	for _, args := range [][]string{
		{"approve-delivery"},
		{"approve-delivery", "--run", run, "--actor", "ops"},
		{"approve-delivery", "--run", run, "--note", "x"},
		{"approve-delivery", "--run", run, "--actor", "ops", "--note", "x", "extra"},
		{"approve-delivery", "--image", "x"},
		{"list-approvals", "extra"},
		{"clear-quarantine"},
	} {
		journal := &fakeApprovals{}
		if err := operateApproval(context.Background(), args, journal, repo, time.Hour, &bytes.Buffer{}); !errors.Is(err, errApprovalUsage) || len(journal.approvals) != 0 {
			t.Fatal(args, err)
		}
	}
	var out bytes.Buffer
	approve := []string{"approve-delivery", "--run", run, "--actor", "ops", "--note", "x"}
	if err := operateApproval(context.Background(), approve, &fakeApprovals{approveErr: store.ErrDeliveryNotAwaitingApproval}, repo, time.Hour, &out); err == nil ||
		err.Error() != "the delivery run is not awaiting approval" || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
	if err := operateApproval(context.Background(), approve, &fakeApprovals{approveErr: store.ErrDeliveryApprovalExpired}, repo, time.Hour, &out); err == nil ||
		!strings.Contains(err.Error(), "deadline") || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
	if err := operateApproval(context.Background(), approve, &fakeApprovals{approveErr: store.ErrDeliveryNewerRun}, repo, time.Hour, &out); err == nil ||
		!strings.Contains(err.Error(), "newer run") || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
	// Without the installed scope nothing is approved.
	noScope := &fakeApprovals{}
	if err := operateApproval(context.Background(), approve, noScope, func() (string, error) { return "", errors.New("no policy") }, time.Hour, &out); err == nil ||
		len(noScope.approvals) != 0 {
		t.Fatal("approval without a scope", err)
	}
	if err := operateApproval(context.Background(), []string{"list-approvals"}, &fakeApprovals{listErr: errors.New("password=secret")}, repo, time.Hour, &out); err == nil ||
		strings.Contains(err.Error(), "secret") {
		t.Fatal("unsanitized error", err)
	}
	if !approvalCommand([]string{"approve-delivery"}) || !approvalCommand([]string{"list-approvals"}) || approvalCommand(nil) || approvalCommand([]string{"clear-quarantine"}) ||
		operatorCommand([]string{"approve-delivery"}) {
		t.Fatal("approval command detection")
	}
}
