package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const emptyAllowlistChain = `ALTER TABLE public.repository_allowlist_revisions DISABLE TRIGGER repository_allowlist_revision_no_truncate;
TRUNCATE public.repository_allowlist_revisions;
ALTER TABLE public.repository_allowlist_revisions ENABLE TRIGGER repository_allowlist_revision_no_truncate;`

func allowlistDocument(t *testing.T, repositories ...string) (string, string) {
	t.Helper()
	document := store.RepositoryAllowlist{Version: store.RepositoryAllowlistVersion, ClusterUID: "0f1e2d3c-4b5a-4987-8a6b-5c4d3e2f1a0b",
		Entries: []store.RepositoryAllowlistEntry{}}
	for _, repository := range repositories {
		document.Entries = append(document.Entries, store.RepositoryAllowlistEntry{Repository: repository, ManifestSHA256: strings.Repeat("a", 64),
			Delivery: &store.RepositoryAllowlistDelivery{Environment: "ai-sdlc-production", OptionsSHA256: strings.Repeat("b", 64)}})
	}
	raw, digest, err := document.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), digest
}

// Malformed input, a non-canonical or invalid document and a malformed
// actor, reason or previous digest are refused with one message that echoes
// nothing; so is a well-formed request whose connection cannot be opened.
func TestRepositoryAllowlistCommandsRejectMalformedPrivateInput(t *testing.T) {
	document, _ := allowlistDocument(t, "example/alpha")
	wildcard := strings.Replace(document, "example/alpha", "example/*", 1)
	base := map[string]any{"databaseURL": "postgres://private-sentinel@[invalid", "documentJSON": document,
		"previousDigest": store.RepositoryAllowlistGenesis, "actor": "gh:operator", "reason": "allow alpha"}
	with := func(key string, value any) string {
		fields := map[string]any{}
		for k, v := range base {
			fields[k] = v
		}
		if value == nil {
			delete(fields, key)
		} else {
			fields[key] = value
		}
		return connectionInput(fields)
	}
	for _, input := range []string{`{}`, `null`, `[]`, strings.Repeat(" ", 128*1024+1),
		with("databaseURL", nil), with("databaseURL", ""), with("documentJSON", "{}"), with("documentJSON", document+" "),
		with("documentJSON", wildcard), with("previousDigest", "short"), with("previousDigest", strings.Repeat("A", 64)),
		with("actor", "operator"), with("actor", "gh:"), with("actor", "gh:-x"), with("actor", "gh:"+strings.Repeat("a", 40)),
		with("reason", ""), with("reason", "line\nbreak"), with("extra", true), connectionInput(base)} {
		var output bytes.Buffer
		err := recordRepositoryAllowlist(strings.NewReader(input), &output)
		if err == nil || err.Error() != "repository allowlist denied" || output.Len() != 0 {
			t.Fatal("invalid allowlist input leaked private data or emitted success", err)
		}
	}
	for _, input := range []string{`{}`, `null`, strings.Repeat(" ", 16*1024+1), `{"databaseURL":""}`,
		`{"databaseURL":"postgres://private-sentinel@[invalid","extra":1}`, `{"databaseURL":"postgres://private-sentinel@[invalid"}`} {
		var output bytes.Buffer
		err := inspectRepositoryAllowlist(strings.NewReader(input), &output)
		if err == nil || err.Error() != "repository allowlist inspection denied" || output.Len() != 0 {
			t.Fatal("invalid inspection input leaked or succeeded", err)
		}
	}
}

// Against a real database: the first revision is recorded on the genesis
// digest, a stale previous digest is refused with ": stale-chain" and writes
// nothing, and the inspection reports the head document and history; a
// tampered chain is refused with ": invalid-chain" by both commands.
func TestRepositoryAllowlistCommandsAgainstRealDatabase(t *testing.T) {
	connection := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if connection == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, connection)
	if err != nil {
		t.Fatal("fixture unavailable")
	}
	defer db.Close()
	if err = db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// The chain refuses TRUNCATE (migration 0100): this owned disposable
	// fixture empties it with that one guard disabled for the statement.
	if _, err := db.Pool.Exec(emptyAllowlistChain); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Pool.Exec(emptyAllowlistChain) })
	inspect := func() (RepositoryAllowlistInspectionReport, error) {
		var output bytes.Buffer
		err := inspectRepositoryAllowlist(strings.NewReader(connectionInput(map[string]any{"databaseURL": connection})), &output)
		if err != nil {
			if output.Len() != 0 {
				t.Fatal("a refused inspection emitted output")
			}
			return RepositoryAllowlistInspectionReport{}, err
		}
		if strings.Contains(output.String(), connection) {
			t.Fatal("the inspection echoed the connection")
		}
		var report RepositoryAllowlistInspectionReport
		if err := authority.DecodeStrict(output.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report, nil
	}
	record := func(document, previous string) (RepositoryAllowlistRevisionReport, error) {
		var output bytes.Buffer
		err := recordRepositoryAllowlist(strings.NewReader(connectionInput(map[string]any{"databaseURL": connection, "documentJSON": document,
			"previousDigest": previous, "actor": "gh:operator", "reason": "allowlist change"})), &output)
		if err != nil {
			if output.Len() != 0 {
				t.Fatal("a refused record emitted output")
			}
			return RepositoryAllowlistRevisionReport{}, err
		}
		var report RepositoryAllowlistRevisionReport
		if err := authority.DecodeStrict(output.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report, nil
	}
	empty, err := inspect()
	if err != nil || empty.Version != RepositoryAllowlistInspectionVersion || empty.Revisions != 0 || empty.HeadDigest != store.RepositoryAllowlistGenesis ||
		empty.Document != nil || len(empty.History) != 0 {
		t.Fatal("empty inspection", empty, err)
	}
	first, firstDigest := allowlistDocument(t, "example/alpha")
	one, err := record(first, store.RepositoryAllowlistGenesis)
	if err != nil || one != (RepositoryAllowlistRevisionReport{Version: RepositoryAllowlistRevisionVersion, Revision: 1, Digest: firstDigest,
		PreviousDigest: store.RepositoryAllowlistGenesis, Entries: 1}) {
		t.Fatal("first revision", one, err)
	}
	second, secondDigest := allowlistDocument(t, "example/alpha", "example/beta")
	if _, err := record(second, store.RepositoryAllowlistGenesis); err == nil || err.Error() != "repository allowlist denied: stale-chain" {
		t.Fatal("a stale chain was extended", err)
	}
	two, err := record(second, firstDigest)
	if err != nil || two.Revision != 2 || two.Digest != secondDigest || two.PreviousDigest != firstDigest || two.Entries != 2 {
		t.Fatal("second revision", two, err)
	}
	report, err := inspect()
	if err != nil || report.Revisions != 2 || report.HeadDigest != secondDigest || report.Document == nil || len(report.Document.Entries) != 2 ||
		len(report.History) != 2 || report.History[0].Revision != 2 || report.History[0].Actor != "gh:operator" {
		t.Fatal("inspection", report, err)
	}
	raw, _ := json.Marshal(report.Document)
	if string(raw) != second {
		t.Fatal("the inspected document is not the recorded canonical document")
	}
	widened, widenedDigest := allowlistDocument(t, "example/gamma")
	if _, err := db.Pool.Exec(`ALTER TABLE public.repository_allowlist_revisions DISABLE TRIGGER USER;
UPDATE public.repository_allowlist_revisions SET document='` + widened + `',digest='` + widenedDigest + `' WHERE revision=1;
ALTER TABLE public.repository_allowlist_revisions ENABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if _, err := inspect(); err == nil || err.Error() != "repository allowlist inspection denied: invalid-chain" {
		t.Fatal("a tampered chain was inspected", err)
	}
	if _, err := record(first, secondDigest); err == nil || err.Error() != "repository allowlist denied: invalid-chain" {
		t.Fatal("a tampered chain was extended", err)
	}
}

// An identity that can never read the allowlist (no row security bypass) is
// refused with the one distinguishable inspection message, and its record is
// refused writing nothing.
func TestRepositoryAllowlistCommandsRefuseANonMaintenanceIdentity(t *testing.T) {
	connection := os.Getenv("AI_SDLC_TEST_DATABASE_URL")
	if connection == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := context.Background()
	admin, err := store.Open(ctx, connection)
	if err != nil {
		t.Fatal("fixture unavailable")
	}
	t.Cleanup(func() { _ = admin.Close() })
	if err = admin.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	role := "allowlist_probe_" + strings.ReplaceAll(store.NewID(), "-", "")[:8]
	secret := store.NewID() // random per run; the role is dropped afterwards
	var create string
	if err = admin.Pool.QueryRow(`SELECT format('CREATE ROLE %I LOGIN PASSWORD %L',$1::text,$2::text)`, role, secret).Scan(&create); err != nil {
		t.Fatal(err)
	}
	if _, err = admin.Pool.Exec(create); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Pool.Exec(`REVOKE ALL ON public.repository_allowlist_revisions FROM ` + role)
		if _, err := admin.Pool.Exec(`DROP ROLE IF EXISTS ` + role); err != nil {
			t.Errorf("drop probe role: %v", err)
		}
	})
	if _, err = admin.Pool.Exec(`GRANT SELECT,INSERT ON public.repository_allowlist_revisions TO ` + role); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(connection)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, secret)
	var output bytes.Buffer
	err = inspectRepositoryAllowlist(strings.NewReader(connectionInput(map[string]any{"databaseURL": u.String()})), &output)
	if err == nil || err.Error() != "repository allowlist inspection denied: maintenance-identity" || output.Len() != 0 || strings.Contains(err.Error(), role) {
		t.Fatal("a non-maintenance identity was not refused permanently", err)
	}
	document, _ := allowlistDocument(t)
	var before int
	if err := admin.Pool.QueryRow(`SELECT count(*) FROM public.repository_allowlist_revisions`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	err = recordRepositoryAllowlist(strings.NewReader(connectionInput(map[string]any{"databaseURL": u.String(), "documentJSON": document,
		"previousDigest": store.RepositoryAllowlistGenesis, "actor": "gh:operator", "reason": "r"})), &output)
	if err == nil || err.Error() != "repository allowlist denied" || output.Len() != 0 {
		t.Fatal("a non-maintenance identity recorded a revision", err)
	}
	var after int
	if err := admin.Pool.QueryRow(`SELECT count(*) FROM public.repository_allowlist_revisions`).Scan(&after); err != nil || after != before {
		t.Fatal("a refused record wrote a row", before, after, err)
	}
}
