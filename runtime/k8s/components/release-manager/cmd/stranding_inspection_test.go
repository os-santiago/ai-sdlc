package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

type fakeInspector struct {
	report     store.StrandingInspection
	err        error
	repository string
}

func (f *fakeInspector) InspectStrandingCandidates(_ context.Context, repository string) (store.StrandingInspection, error) {
	f.repository = repository
	return f.report, f.err
}

// The report holds the version, counts and pull request numbers only, in
// the installer's exact shape (tools/install_stranding_preflight.py REPORT_FIELDS).
func TestStrandingInspectionReport(t *testing.T) {
	var out bytes.Buffer
	db := &fakeInspector{report: store.StrandingInspection{Candidates: []int{7}, Superseding: []int{}}}
	if e := inspectStrandings(context.Background(), db, "owner/repo", &out); e != nil || db.repository != "owner/repo" {
		t.Fatal(e, db.repository)
	}
	var got, want map[string]any
	if e := json.Unmarshal(out.Bytes(), &got); e != nil {
		t.Fatal(e)
	}
	_ = json.Unmarshal([]byte(`{"version":"`+StrandingInspectionVersion+`","candidates":1,"candidatePullRequests":[7],"superseding":0,"supersedingPullRequests":[]}`), &want)
	if !reflect.DeepEqual(got, want) {
		t.Fatal("report", got)
	}
}

// A refusal is one fixed message: never the driver error, the connection or
// row content, and nothing is printed.
func TestStrandingInspectionRefusalEchoesNothing(t *testing.T) {
	var out bytes.Buffer
	db := &fakeInspector{err: errors.New("postgres://u:secret-sentinel@h/d")}
	e := inspectStrandings(context.Background(), db, "owner/repo", &out)
	if e == nil || strings.Contains(e.Error(), "secret-sentinel") || out.Len() != 0 {
		t.Fatal(e, out.String())
	}
	t.Setenv("DATABASE_URL", "")
	if e := runStrandingInspection([]string{"owner/repo"}, &out); e == nil || out.Len() != 0 {
		t.Fatal("ran without a component credential", e)
	}
}

type closingInspector struct{ fakeInspector }

func (*closingInspector) Close() error { return nil }

// Each precondition alone keeps the database closed: exactly one repository
// argument, and a component credential.
func TestStrandingInspectionPreconditions(t *testing.T) {
	opened := 0
	open := func(context.Context, string) (strandingStore, error) {
		opened++
		return &closingInspector{fakeInspector{report: store.StrandingInspection{Candidates: []int{}, Superseding: []int{}}}}, nil
	}
	var out bytes.Buffer
	for _, args := range [][]string{{"owner/repo", "x"}, nil, {}} {
		if e := runStrandingInspectionWith(args, "postgres://component", &out, open); e == nil || opened != 0 || out.Len() != 0 {
			t.Fatal("wrong arguments opened the database", args, e, opened)
		}
	}
	if e := runStrandingInspectionWith([]string{"owner/repo"}, "", &out, open); e == nil || opened != 0 || out.Len() != 0 {
		t.Fatal("an empty credential opened the database", e, opened)
	}
	// Control: both met, the report is printed.
	if e := runStrandingInspectionWith([]string{"owner/repo"}, "postgres://component", &out, open); e != nil || opened != 1 || out.Len() == 0 {
		t.Fatal("the inspection did not run", e, opened)
	}
}
