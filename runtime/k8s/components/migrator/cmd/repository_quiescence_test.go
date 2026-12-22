package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Malformed private input is refused with one message that echoes nothing:
// no connection string, no repository, no field name.
func TestRepositoryQuiescenceRejectsMalformedPrivateInput(t *testing.T) {
	for _, input := range []string{`{}`, `null`, `[]`, `{"databaseURL":"postgres://private-sentinel@[invalid"}`,
		`{"repository":"a/b"}`, `{"databaseURL":"postgres://private-sentinel@[invalid","repository":"a/b","extra":1}`,
		`{"databaseURL":"postgres://private-sentinel@[invalid","repository":"a/b","repository":"c/d"}`,
		`{"DatabaseURL":"postgres://private-sentinel@[invalid","repository":"a/b"}`,
		`{"databaseURL":"","repository":"a/b"}`, `{"databaseURL":"postgres://private-sentinel@[invalid","repository":""}`,
		`{"databaseURL":"postgres://private-sentinel@[invalid","repository":"a/b"}`, strings.Repeat(" ", 16*1024+1)} {
		var output bytes.Buffer
		err := inspectRepositoryQuiescence(strings.NewReader(input), &output)
		if err == nil || err.Error() != "repository quiescence inspection denied" || output.Len() != 0 {
			t.Fatal("invalid input leaked private data or emitted success", err)
		}
	}
}

// Against a real database the report is versioned, names the repository
// and holds only counts.
func TestRepositoryQuiescenceAgainstRealDatabase(t *testing.T) {
	connection := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if connection == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	// The disposable database is migrated here; the inspection itself never
	// migrates and runs read-only.
	db, err := store.Open(context.Background(), connection)
	if err != nil {
		t.Fatal("fixture unavailable")
	}
	defer db.Close()
	if err = db.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]string{"databaseURL": connection, "repository": "quiescence/report-" + strings.ReplaceAll(store.NewID(), "-", "")[:8]})
	var output bytes.Buffer
	if err = inspectRepositoryQuiescence(bytes.NewReader(raw), &output); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "local-ci-only") || strings.Contains(output.String(), "postgres://") {
		t.Fatal("the report echoed the connection")
	}
	var report RepositoryQuiescenceReport
	if err := authority.DecodeStrict(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Version != RepositoryQuiescenceVersion || report.Busy || !report.Quiescent || report.Counts != (store.RepositoryQuiescence{}) {
		t.Fatal("an empty repository's report", output.String())
	}
	var shape struct {
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(output.Bytes(), &shape); err != nil || len(shape.Counts) != 20 {
		t.Fatal("the report does not hold exactly the 20 class counts", output.String())
	}
}
