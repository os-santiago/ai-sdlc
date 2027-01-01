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

type fakeQuarantines struct {
	quarantines []store.DeliveryQuarantine
	listErr     error
	clears      []string
	clearErr    error
	recorded    map[string]bool
}

func (f *fakeQuarantines) DeliveryQuarantines(ctx context.Context, repository string) ([]store.DeliveryQuarantine, error) {
	return f.quarantines, f.listErr
}

func (f *fakeQuarantines) ClearDeliveryQuarantine(ctx context.Context, repository, runID, actor, note string) (store.DeliveryQuarantineClear, error) {
	f.clears = append(f.clears, repository+"|"+runID+"|"+actor+"|"+note)
	if f.clearErr != nil {
		return store.DeliveryQuarantineClear{}, f.clearErr
	}
	if f.recorded == nil {
		f.recorded = map[string]bool{}
	}
	first := !f.recorded[runID]
	f.recorded[runID] = true
	return store.DeliveryQuarantineClear{RunID: runID, Repository: "example-org/super-heroes", Module: "rest-villains", Recorded: first,
		ClearedAt: time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)}, nil
}

func repo() (string, error) { return "example-org/super-heroes", nil }

func TestOperatorListsAndClearsQuarantines(t *testing.T) {
	run := "delivery-" + strings.Repeat("a", 64)
	journal := &fakeQuarantines{quarantines: []store.DeliveryQuarantine{{RunID: run, MergeID: "merge-" + strings.Repeat("b", 64), Module: "rest-villains",
		IssueNumber: 31, SourceSHA: strings.Repeat("c", 40), Reason: "rollback-uncertain", Cause: "soak-restart", FinishedAt: time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), Held: 2}}}
	var out bytes.Buffer
	if err := operate(context.Background(), []string{"list-quarantines"}, journal, repo, &out); err != nil {
		t.Fatal(err)
	}
	var list quarantineList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil || list.Version != quarantinesVersion || list.Repository != "example-org/super-heroes" ||
		len(list.Quarantines) != 1 || list.Quarantines[0].Run != run || list.Quarantines[0].Held != 2 || list.Quarantines[0].Cause != "soak-restart" {
		t.Fatal("list", out.String(), err)
	}
	// An empty list is an empty array, not null.
	out.Reset()
	if err := operate(context.Background(), []string{"list-quarantines"}, &fakeQuarantines{}, repo, &out); err != nil || !strings.Contains(out.String(), `"quarantines": []`) {
		t.Fatal("empty list", out.String(), err)
	}
	// The clear is idempotent: the second answer says nothing was recorded.
	for i, recorded := range []bool{true, false} {
		out.Reset()
		if err := operate(context.Background(), []string{"clear-quarantine", "--run", run, "--actor", "ops-oncall", "--note", "rollout verified by hand"}, journal, repo, &out); err != nil {
			t.Fatal(i, err)
		}
		var result clearResult
		if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Version != clearVersion || result.Run != run || result.Recorded != recorded || result.Module != "rest-villains" {
			t.Fatal(i, out.String(), err)
		}
	}
	if len(journal.clears) != 2 || journal.clears[0] != "example-org/super-heroes|"+run+"|ops-oncall|rollout verified by hand" {
		t.Fatal(journal.clears)
	}
}

func TestOperatorRefusesBadArgumentsAndSanitizesErrors(t *testing.T) {
	run := "delivery-" + strings.Repeat("a", 64)
	for _, args := range [][]string{
		{"clear-quarantine"},
		{"clear-quarantine", "--run", run, "--actor", "ops-oncall"},
		{"clear-quarantine", "--run", run, "--note", "x"},
		{"clear-quarantine", "--run", run, "--actor", "ops-oncall", "--note", "x", "extra"},
		{"clear-quarantine", "--unknown", "1"},
		{"list-quarantines", "extra"},
		{"migrate"},
	} {
		journal := &fakeQuarantines{}
		if err := operate(context.Background(), args, journal, repo, &bytes.Buffer{}); !errors.Is(err, errUsage) || len(journal.clears) != 0 {
			t.Fatal(args, err)
		}
	}
	var out bytes.Buffer
	err := operate(context.Background(), []string{"clear-quarantine", "--run", run, "--actor", "ops-oncall", "--note", "x"}, &fakeQuarantines{clearErr: store.ErrDeliveryNotQuarantined}, repo, &out)
	if err == nil || err.Error() != "the delivery run is not quarantined" || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
	err = operate(context.Background(), []string{"clear-quarantine", "--run", run, "--actor", "ops-oncall", "--note", "x"}, &fakeQuarantines{clearErr: store.ErrDeliveryLaterQuarantine}, repo, &out)
	if err == nil || !strings.Contains(err.Error(), "later quarantine") || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
	err = operate(context.Background(), []string{"list-quarantines"}, &fakeQuarantines{listErr: errors.New("password=secret")}, repo, &out)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("unsanitized error", err)
	}
	err = operate(context.Background(), []string{"list-quarantines"}, &fakeQuarantines{}, func() (string, error) { return "", errors.New("no policy") }, &out)
	if err == nil || out.Len() != 0 {
		t.Fatal("list without a scope", err, out.String())
	}
	journal := &fakeQuarantines{}
	err = operate(context.Background(), []string{"clear-quarantine", "--run", run, "--actor", "ops-oncall", "--note", "x"}, journal,
		func() (string, error) { return "", errors.New("no policy") }, &out)
	if err == nil || out.Len() != 0 || len(journal.clears) != 0 {
		t.Fatal("clear without a scope", err, out.String())
	}
	if !operatorCommand([]string{"clear-quarantine"}) || operatorCommand(nil) || operatorCommand([]string{"serve"}) {
		t.Fatal("operator command detection")
	}
}
