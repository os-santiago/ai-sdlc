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

type fakeDrills struct {
	drills  []store.DeliveryDrill
	listErr error
	armed   []string
	armErr  error
}

func (f *fakeDrills) DeliveryDrills(ctx context.Context, repository string) ([]store.DeliveryDrill, error) {
	return f.drills, f.listErr
}

func (f *fakeDrills) ArmDeliveryDrill(ctx context.Context, repository, module, kind, actor, note string, expiry time.Duration) (store.DeliveryDrill, error) {
	f.armed = append(f.armed, repository+"|"+module+"|"+kind+"|"+actor+"|"+note+"|"+expiry.String())
	if f.armErr != nil {
		return store.DeliveryDrill{}, f.armErr
	}
	at := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	return store.DeliveryDrill{ID: "5d0f3c1e-8a6b-4c2d-9e1f-0a1b2c3d4e5f", Repository: repository, Module: module, Kind: kind, Actor: actor, Note: note,
		ArmedAt: at, ExpiresAt: at.Add(expiry), State: store.DrillArmed, Recorded: len(f.armed) == 1}, nil
}

func drillScope() (string, []string, error) {
	return "example-org/super-heroes", []string{"rest-heroes", "rest-villains"}, nil
}

func TestOperatorArmsAndListsDrills(t *testing.T) {
	journal := &fakeDrills{}
	var out bytes.Buffer
	// Arming is idempotent: the second call returns the armed drill.
	for i, recorded := range []bool{true, false} {
		out.Reset()
		if err := operateDrill(context.Background(), []string{"arm-drill", "--module", "rest-villains", "--actor", "sre-oncall", "--note", "quarterly rollback drill"},
			journal, drillScope, &out); err != nil {
			t.Fatal(i, err)
		}
		var result armResult
		if err := json.Unmarshal(out.Bytes(), &result); err != nil || result.Version != armVersion || result.Repository != "example-org/super-heroes" ||
			result.Module != "rest-villains" || result.Kind != store.DrillKindSmoke || result.State != store.DrillArmed || result.Recorded != recorded ||
			!result.ExpiresAt.Equal(result.ArmedAt.Add(24*time.Hour)) {
			t.Fatal(i, out.String(), err)
		}
	}
	if journal.armed[0] != "example-org/super-heroes|rest-villains|smoke|sre-oncall|quarterly rollback drill|24h0m0s" {
		t.Fatal(journal.armed)
	}
	out.Reset()
	if err := operateDrill(context.Background(), []string{"arm-drill", "--module", "rest-heroes", "--actor", "sre", "--note", "x", "--kind", "smoke", "--expires-in", "30m"},
		journal, drillScope, &out); err != nil || !strings.HasSuffix(journal.armed[2], "|30m0s") {
		t.Fatal(err, journal.armed)
	}
	used := time.Date(2026, 12, 8, 3, 20, 0, 0, time.UTC)
	journal.drills = []store.DeliveryDrill{{ID: "5d0f3c1e-8a6b-4c2d-9e1f-0a1b2c3d4e5f", Module: "rest-villains", Kind: "smoke", Actor: "sre-oncall", Note: "drill",
		State: store.DrillConsumed, UsedAt: &used, RunID: "delivery-" + strings.Repeat("a", 64), RunState: "failed", RunReason: "rolled-back", RunCause: store.DrillSmokeFailed}}
	out.Reset()
	if err := operateDrill(context.Background(), []string{"list-drills"}, journal, drillScope, &out); err != nil {
		t.Fatal(err)
	}
	var list drillList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil || list.Version != drillsVersion || len(list.Drills) != 1 || list.Drills[0].State != store.DrillConsumed ||
		list.Drills[0].Reason != "rolled-back" || list.Drills[0].Cause != store.DrillSmokeFailed || list.Drills[0].UsedAt == nil {
		t.Fatal("list", out.String(), err)
	}
	out.Reset()
	if err := operateDrill(context.Background(), []string{"list-drills"}, &fakeDrills{}, drillScope, &out); err != nil || !strings.Contains(out.String(), `"drills": []`) {
		t.Fatal("empty list", out.String(), err)
	}
}

func TestDrillCommandsRefuseBadArgumentsAndSanitizeErrors(t *testing.T) {
	for _, args := range [][]string{
		{"arm-drill"},
		{"arm-drill", "--module", "rest-villains", "--actor", "ops"},
		{"arm-drill", "--module", "rest-villains", "--note", "x"},
		{"arm-drill", "--actor", "ops", "--note", "x"},
		{"arm-drill", "--module", "rest-villains", "--actor", "ops", "--note", "x", "extra"},
		{"arm-drill", "--module", "rest-villains", "--actor", "ops", "--note", "x", "--kind", "rollout"},
		{"arm-drill", "--module", "rest-villains", "--actor", "ops", "--note", "x", "--expires-in", "30s"},
		{"arm-drill", "--module", "rest-villains", "--actor", "ops", "--note", "x", "--expires-in", "169h"},
		{"arm-drill", "--module", "rest-villains", "--actor", "ops", "--note", "x", "--expires-in", "soon"},
		{"list-drills", "extra"},
		{"approve-delivery"},
	} {
		journal := &fakeDrills{}
		if err := operateDrill(context.Background(), args, journal, drillScope, &bytes.Buffer{}); !errors.Is(err, errDrillUsage) || len(journal.armed) != 0 {
			t.Fatal(args, err)
		}
	}
	arm := []string{"arm-drill", "--module", "rest-villains", "--actor", "ops", "--note", "x"}
	var out bytes.Buffer
	// Only a delivery module of the installed manifest is drilled.
	unknown := &fakeDrills{}
	if err := operateDrill(context.Background(), []string{"arm-drill", "--module", "rest-fights", "--actor", "ops", "--note", "x"}, unknown, drillScope, &out); err == nil ||
		!strings.Contains(err.Error(), "not a delivery module") || len(unknown.armed) != 0 || out.Len() != 0 {
		t.Fatal(err, unknown.armed)
	}
	noScope := &fakeDrills{}
	if err := operateDrill(context.Background(), arm, noScope, func() (string, []string, error) { return "", nil, errors.New("no policy") }, &out); err == nil ||
		len(noScope.armed) != 0 {
		t.Fatal("drill without a scope", err)
	}
	if err := operateDrill(context.Background(), arm, &fakeDrills{armErr: store.ErrDeliveryDrillRefused}, drillScope, &out); err == nil ||
		!strings.Contains(err.Error(), "refused") || out.Len() != 0 {
		t.Fatal(err)
	}
	if err := operateDrill(context.Background(), arm, &fakeDrills{armErr: errors.New("password=secret")}, drillScope, &out); err == nil ||
		strings.Contains(err.Error(), "secret") {
		t.Fatal("unsanitized error", err)
	}
	if err := operateDrill(context.Background(), []string{"list-drills"}, &fakeDrills{listErr: errors.New("password=secret")}, drillScope, &out); err == nil ||
		strings.Contains(err.Error(), "secret") {
		t.Fatal("unsanitized error", err)
	}
	if !drillCommand([]string{"arm-drill"}) || !drillCommand([]string{"list-drills"}) || drillCommand(nil) || drillCommand([]string{"approve-delivery"}) ||
		operatorCommand([]string{"arm-drill"}) || approvalCommand([]string{"list-drills"}) {
		t.Fatal("drill command detection")
	}
}
