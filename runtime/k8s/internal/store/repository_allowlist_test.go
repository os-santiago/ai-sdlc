package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
)

const allowlistTestCluster = "0f1e2d3c-4b5a-4987-8a6b-5c4d3e2f1a0b"

func allowlistFixture(entries ...RepositoryAllowlistEntry) RepositoryAllowlist {
	if entries == nil {
		entries = []RepositoryAllowlistEntry{}
	}
	return RepositoryAllowlist{Version: RepositoryAllowlistVersion, ClusterUID: allowlistTestCluster, Entries: entries}
}

func allowlistEntry(repository string, delivery bool) RepositoryAllowlistEntry {
	entry := RepositoryAllowlistEntry{Repository: repository, ManifestSHA256: strings.Repeat("a", 64)}
	if delivery {
		entry.Delivery = &RepositoryAllowlistDelivery{Environment: "ai-sdlc-production", OptionsSHA256: strings.Repeat("b", 64)}
	}
	return entry
}

// The canonical form is the document with its object keys sorted and no
// insignificant whitespace (what json.Marshal writes for a generic map, and
// what json.dumps(sort_keys=True, separators=(',', ':')) writes), and its
// digest is the SHA-256 of exactly those bytes.
func TestRepositoryAllowlistCanonicalFormSortsKeys(t *testing.T) {
	document := allowlistFixture(allowlistEntry("example/alpha", true), allowlistEntry("example/beta", false))
	raw, digest, err := document.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	sorted, _ := json.Marshal(generic)
	if string(sorted) != string(raw) {
		t.Fatal("the canonical form does not sort its keys", string(raw))
	}
	want := `{"clusterUID":"` + allowlistTestCluster + `","entries":[{"delivery":{"environment":"ai-sdlc-production","optionsSHA256":"` +
		strings.Repeat("b", 64) + `"},"manifestSHA256":"` + strings.Repeat("a", 64) + `","repository":"example/alpha"},{"delivery":null,"manifestSHA256":"` +
		strings.Repeat("a", 64) + `","repository":"example/beta"}],"version":"ai-sdlc.repository-allowlist/v1"}`
	if string(raw) != want {
		t.Fatal("canonical form", string(raw))
	}
	sum := sha256.Sum256(raw)
	if digest != hex.EncodeToString(sum[:]) {
		t.Fatal("the digest is not the SHA-256 of the canonical bytes")
	}
	parsed, parsedDigest, err := ParseRepositoryAllowlist(raw)
	if err != nil || parsedDigest != digest || len(parsed.Entries) != 2 || parsed.Entries[0].Delivery == nil || parsed.Entries[1].Delivery != nil {
		t.Fatal("the canonical form does not parse back", err)
	}
	if _, _, err := allowlistFixture().Canonical(); err != nil {
		t.Fatal("an empty allowlist is valid", err)
	}
}

// Only exact repositories, sorted, unique, pinned to a manifest digest with
// a well-formed delivery grant or none, within the bounds, are admitted; a
// valid document written another way than its canonical form is refused.
func TestRepositoryAllowlistRejectsInvalidDocuments(t *testing.T) {
	many := make([]RepositoryAllowlistEntry, MaxRepositoryAllowlistEntries+1)
	for i := range many {
		many[i] = allowlistEntry(fmt.Sprintf("example/repo-%03d", i), true)
	}
	if _, _, err := allowlistFixture(many[:MaxRepositoryAllowlistEntries]...).Canonical(); err != nil {
		t.Fatal("the largest allowlist is refused", err)
	}
	long := make([]RepositoryAllowlistEntry, MaxRepositoryAllowlistEntries)
	for i := range long {
		long[i] = allowlistEntry(fmt.Sprintf("%s/%s-%03d", strings.Repeat("o", 100), strings.Repeat("n", 96), i), true)
	}
	if raw, _, err := allowlistFixture(long...).Canonical(); err != nil || len(raw) > MaxRepositoryAllowlistDocument {
		t.Fatal("the longest allowlist does not fit its bound", err)
	}
	badDelivery := allowlistEntry("example/alpha", true)
	badDelivery.Delivery.Environment = "Production"
	badOptions := allowlistEntry("example/alpha", true)
	badOptions.Delivery.OptionsSHA256 = "short"
	badManifest := allowlistEntry("example/alpha", false)
	badManifest.ManifestSHA256 = strings.Repeat("A", 64)
	for name, document := range map[string]RepositoryAllowlist{
		"version":           {Version: "ai-sdlc.repository-allowlist/v2", ClusterUID: allowlistTestCluster, Entries: []RepositoryAllowlistEntry{}},
		"cluster":           {Version: RepositoryAllowlistVersion, ClusterUID: "not-a-uid", Entries: []RepositoryAllowlistEntry{}},
		"nil entries":       {Version: RepositoryAllowlistVersion, ClusterUID: allowlistTestCluster},
		"too many":          allowlistFixture(many...),
		"wildcard":          allowlistFixture(allowlistEntry("example/ai-sdlc-eval-*", false)),
		"owner wildcard":    allowlistFixture(allowlistEntry("*/name", false)),
		"no owner":          allowlistFixture(allowlistEntry("name", false)),
		"nested":            allowlistFixture(allowlistEntry("a/b/c", false)),
		"unsorted":          allowlistFixture(allowlistEntry("example/beta", false), allowlistEntry("example/alpha", false)),
		"duplicate":         allowlistFixture(allowlistEntry("example/alpha", false), allowlistEntry("example/alpha", true)),
		"case duplicate":    allowlistFixture(allowlistEntry("Example/Alpha", false), allowlistEntry("example/alpha", false)),
		"manifest":          allowlistFixture(badManifest),
		"delivery env":      allowlistFixture(badDelivery),
		"delivery options":  allowlistFixture(badOptions),
		"empty repository":  allowlistFixture(allowlistEntry("", false)),
		"leading separator": allowlistFixture(allowlistEntry("-x/name", false)),
	} {
		if _, _, err := document.Canonical(); !errors.Is(err, ErrRepositoryAllowlist) {
			t.Fatal("an invalid allowlist was admitted:", name)
		}
	}
	canonical, _, _ := allowlistFixture(allowlistEntry("example/alpha", false)).Canonical()
	entry := `{"delivery":null,"manifestSHA256":"` + strings.Repeat("a", 64) + `","repository":"example/alpha"}`
	for _, raw := range []string{
		"", "null", "{}", "[]",
		// Key order, whitespace, an omitted null delivery, an extra field,
		// a duplicate key and trailing data.
		`{"version":"ai-sdlc.repository-allowlist/v1","clusterUID":"` + allowlistTestCluster + `","entries":[` + entry + `]}`,
		string(canonical) + "\n",
		strings.Replace(string(canonical), `"delivery":null,`, "", 1),
		strings.Replace(string(canonical), `{"clusterUID"`, `{"extra":1,"clusterUID"`, 1),
		strings.Replace(string(canonical), `{"clusterUID"`, `{"clusterUID":"x","clusterUID"`, 1),
		string(canonical) + "{}",
		`{"clusterUID":"` + allowlistTestCluster + `","entries":null,"version":"ai-sdlc.repository-allowlist/v1"}`,
		strings.Repeat(" ", MaxRepositoryAllowlistDocument+1),
	} {
		if _, _, err := ParseRepositoryAllowlist([]byte(raw)); !errors.Is(err, ErrRepositoryAllowlist) {
			t.Fatal("a non-canonical document was admitted", raw)
		}
	}
	if _, _, err := ParseRepositoryAllowlist(canonical); err != nil {
		t.Fatal("positive control", err)
	}
}

// The append-only repository records refuse TRUNCATE (migration 0100).
// Owned disposable fixtures empty them with that one guard disabled for the
// statement; the row immutability triggers stay enabled throughout.
const (
	emptyAllowlistChain = `ALTER TABLE public.repository_allowlist_revisions DISABLE TRIGGER repository_allowlist_revision_no_truncate;
TRUNCATE public.repository_allowlist_revisions;
ALTER TABLE public.repository_allowlist_revisions ENABLE TRIGGER repository_allowlist_revision_no_truncate;`
	// The connect plans (0101) reference the connection rows, so they are
	// emptied in the same statement, with their own guard disabled too.
	emptyRepositoryConnections = `ALTER TABLE repository_connections DISABLE TRIGGER repository_connection_no_truncate;
ALTER TABLE repository_connect_plans DISABLE TRIGGER repository_connect_plan_no_truncate;
ALTER TABLE repository_home_plans DISABLE TRIGGER repository_home_plan_no_truncate;
ALTER TABLE repository_home_revisions DISABLE TRIGGER repository_home_revision_no_truncate;
TRUNCATE repository_home_plans, repository_home_revisions, repository_connect_plans, repository_connections;
ALTER TABLE repository_home_revisions ENABLE TRIGGER repository_home_revision_no_truncate;
ALTER TABLE repository_home_plans ENABLE TRIGGER repository_home_plan_no_truncate;
ALTER TABLE repository_connect_plans ENABLE TRIGGER repository_connect_plan_no_truncate;
ALTER TABLE repository_connections ENABLE TRIGGER repository_connection_no_truncate;`
)

func resetRepositoryAllowlist(t *testing.T, db *DB) {
	t.Helper()
	if _, err := db.Pool.Exec(emptyAllowlistChain); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Pool.Exec(emptyAllowlistChain) })
}

// Against a real database: the first revision names the genesis digest,
// the next names the head, a stale previous digest is refused writing
// nothing, and the inspection returns the validated head and history.
func TestRepositoryAllowlistRecordsAHashChain(t *testing.T) {
	db := testDB(t)
	resetRepositoryAllowlist(t, db)
	ctx := context.Background()
	empty, err := db.InspectRepositoryAllowlist(ctx)
	if err != nil || empty.Revisions != 0 || empty.HeadDigest != RepositoryAllowlistGenesis || empty.Document != nil || len(empty.History) != 0 {
		t.Fatal("an empty chain is not the built-in default", empty, err)
	}
	first := allowlistFixture(allowlistEntry("example/alpha", false))
	_, firstDigest, _ := first.Canonical()
	one, err := db.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: first, PreviousDigest: RepositoryAllowlistGenesis,
		Actor: "gh:operator-1", Reason: "allow alpha"})
	if err != nil || one.Revision != 1 || one.Digest != firstDigest || one.PreviousDigest != RepositoryAllowlistGenesis || one.At.IsZero() {
		t.Fatal("first revision", one, err)
	}
	second := allowlistFixture(allowlistEntry("example/alpha", false), allowlistEntry("example/beta", true))
	// A stale previous digest (the genesis again) is refused.
	if _, err := db.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: second, PreviousDigest: RepositoryAllowlistGenesis,
		Actor: "gh:operator-1", Reason: "allow beta"}); !errors.Is(err, ErrRepositoryAllowlistStaleChain) {
		t.Fatal("a stale chain was extended", err)
	}
	two, err := db.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: second, PreviousDigest: firstDigest, Actor: "gh:operator-2", Reason: "allow beta"})
	if err != nil || two.Revision != 2 || two.PreviousDigest != firstDigest {
		t.Fatal("second revision", two, err)
	}
	// The same document again is a new revision of its own.
	three, err := db.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: first, PreviousDigest: two.Digest, Actor: "gh:operator-1", Reason: "remove beta"})
	if err != nil || three.Revision != 3 || three.Digest != firstDigest || three.PreviousDigest != two.Digest {
		t.Fatal("third revision", three, err)
	}
	// Invalid changes are refused before anything is read or written.
	for _, change := range []RepositoryAllowlistChange{
		{Document: second, PreviousDigest: firstDigest, Actor: "operator", Reason: "r"},
		{Document: second, PreviousDigest: firstDigest, Actor: "gh:-x", Reason: "r"},
		{Document: second, PreviousDigest: firstDigest, Actor: "gh:operator", Reason: ""},
		{Document: second, PreviousDigest: firstDigest, Actor: "gh:operator", Reason: "a\nb"},
		{Document: second, PreviousDigest: "short", Actor: "gh:operator", Reason: "r"},
		{Document: allowlistFixture(allowlistEntry("example/*", false)), PreviousDigest: firstDigest, Actor: "gh:operator", Reason: "r"},
	} {
		if _, err := db.RecordRepositoryAllowlist(ctx, change); !errors.Is(err, ErrRepositoryAllowlist) {
			t.Fatal("an invalid change was recorded", change.Actor, err)
		}
	}
	inspection, err := db.InspectRepositoryAllowlist(ctx)
	if err != nil || inspection.Revisions != 3 || inspection.HeadDigest != firstDigest || inspection.Document == nil ||
		len(inspection.Document.Entries) != 1 || inspection.Document.Entries[0].Repository != "example/alpha" || len(inspection.History) != 3 ||
		inspection.History[0].Revision != 3 || inspection.History[2].Revision != 1 || inspection.History[1].Actor != "gh:operator-2" ||
		inspection.History[1].Reason != "allow beta" {
		t.Fatal("inspection", inspection, err)
	}
	var stored string
	if err := db.Pool.QueryRow(`SELECT document FROM public.repository_allowlist_revisions WHERE revision=2`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if canonical, _, _ := second.Canonical(); stored != string(canonical) {
		t.Fatal("the stored document is not the canonical form")
	}
}

// The history lists only the newest revisions; the whole chain is still
// validated.
func TestRepositoryAllowlistHistoryIsBounded(t *testing.T) {
	db := testDB(t)
	resetRepositoryAllowlist(t, db)
	ctx := context.Background()
	head := RepositoryAllowlistGenesis
	for i := 0; i < MaxRepositoryAllowlistHistory+3; i++ {
		record, err := db.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{
			Document:       allowlistFixture(allowlistEntry(fmt.Sprintf("example/repo-%02d", i), false)),
			PreviousDigest: head, Actor: "gh:operator", Reason: "rotate"})
		if err != nil {
			t.Fatal(i, err)
		}
		head = record.Digest
	}
	inspection, err := db.InspectRepositoryAllowlist(ctx)
	if err != nil || inspection.Revisions != MaxRepositoryAllowlistHistory+3 || len(inspection.History) != MaxRepositoryAllowlistHistory ||
		inspection.History[0].Revision != MaxRepositoryAllowlistHistory+3 || inspection.History[MaxRepositoryAllowlistHistory-1].Revision != 4 ||
		inspection.HeadDigest != head {
		t.Fatal("history", inspection.Revisions, len(inspection.History), err)
	}
}

// The table is append-only and extended only at its head for every role,
// the owner included; its digest is checked against the stored bytes; row
// security is forced with no policy and nothing is granted to PUBLIC.
func TestRepositoryAllowlistTableIsAnAppendOnlyChain(t *testing.T) {
	db := testDB(t)
	resetRepositoryAllowlist(t, db)
	ctx := context.Background()
	document := allowlistFixture(allowlistEntry("example/alpha", false))
	canonical, digest, _ := document.Canonical()
	if _, err := db.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: document, PreviousDigest: RepositoryAllowlistGenesis,
		Actor: "gh:operator", Reason: "allow alpha"}); err != nil {
		t.Fatal(err)
	}
	for name, statement := range map[string]string{
		"update": `UPDATE public.repository_allowlist_revisions SET reason='rewritten'`,
		"delete": `DELETE FROM public.repository_allowlist_revisions`,
	} {
		if _, err := db.Pool.Exec(statement); err == nil {
			t.Fatal("a recorded revision was changed:", name)
		}
	}
	insert := `INSERT INTO public.repository_allowlist_revisions(revision,document,digest,previous_digest,actor,reason) VALUES($1,$2,$3,$4,$5,'r')`
	for name, args := range map[string][]any{
		"fork at the genesis": {1, string(canonical), digest, RepositoryAllowlistGenesis, "gh:operator"},
		"second genesis":      {2, string(canonical), digest, RepositoryAllowlistGenesis, "gh:operator"},
		"gap":                 {3, string(canonical), digest, digest, "gh:operator"},
		"wrong link":          {2, string(canonical), digest, strings.Repeat("e", 64), "gh:operator"},
		"digest mismatch":     {2, string(canonical), strings.Repeat("e", 64), digest, "gh:operator"},
		"actor":               {2, string(canonical), digest, digest, "operator"},
		"not a document":      {2, `{"version":"other"}`, fmt.Sprintf("%x", sha256.Sum256([]byte(`{"version":"other"}`))), digest, "gh:operator"},
	} {
		if _, err := db.Pool.Exec(insert, args...); err == nil {
			t.Fatal("an insert that does not extend the head was admitted:", name)
		}
	}
	if _, err := db.Pool.Exec(insert, 2, string(canonical), digest, digest, "gh:operator"); err != nil {
		t.Fatal("positive control: the next revision of the head", err)
	}
	var forced, public bool
	var policies int
	if err := db.Pool.QueryRow(`SELECT c.relrowsecurity AND c.relforcerowsecurity,
 (SELECT count(*) FROM pg_policy WHERE polrelid=c.oid),
 has_table_privilege('public', c.oid, 'SELECT') OR has_table_privilege('public', c.oid, 'INSERT')
 FROM pg_class c WHERE c.oid='public.repository_allowlist_revisions'::regclass`).Scan(&forced, &policies, &public); err != nil {
		t.Fatal(err)
	}
	if !forced || policies != 0 || public {
		t.Fatal("row security is not forced with no policy and no PUBLIC grant", forced, policies, public)
	}
}

// TRUNCATE bypasses row triggers, so the append-only repository records
// (0092, 0098) carry a statement-level BEFORE TRUNCATE guard (0100): the
// owner itself cannot empty either one, alone, together or by CASCADE, and a
// recorded revision survives every attempt.
func TestAppendOnlyRepositoryRecordsRefuseTruncate(t *testing.T) {
	db := testDB(t)
	resetRepositoryAllowlist(t, db)
	ctx := context.Background()
	if _, err := db.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: allowlistFixture(allowlistEntry("example/alpha", false)),
		PreviousDigest: RepositoryAllowlistGenesis, Actor: "gh:operator", Reason: "allow alpha"}); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`TRUNCATE public.repository_allowlist_revisions`,
		`TRUNCATE public.repository_allowlist_revisions CASCADE`,
		`TRUNCATE public.repository_connections`,
		`TRUNCATE ONLY public.repository_connections RESTART IDENTITY`,
		`TRUNCATE public.repository_connections, public.repository_allowlist_revisions`,
	} {
		_, err := db.Pool.ExecContext(ctx, statement)
		if err == nil || !strings.Contains(err.Error(), "is immutable") {
			t.Fatal("TRUNCATE was not refused by the immutability guard:", statement, err)
		}
	}
	var revisions int
	if err := db.Pool.QueryRowContext(ctx, `SELECT count(*) FROM public.repository_allowlist_revisions`).Scan(&revisions); err != nil || revisions != 1 {
		t.Fatal("a refused TRUNCATE removed a revision", revisions, err)
	}
	// Each guard is an enabled, statement-level BEFORE TRUNCATE trigger.
	var guards int
	if err := db.Pool.QueryRowContext(ctx, `SELECT count(*) FROM pg_trigger
 WHERE tgenabled='O' AND tgtype=(32|2) AND ((tgname='repository_connection_no_truncate' AND tgrelid='public.repository_connections'::regclass)
  OR (tgname='repository_allowlist_revision_no_truncate' AND tgrelid='public.repository_allowlist_revisions'::regclass))`).Scan(&guards); err != nil || guards != 2 {
		t.Fatal("the TRUNCATE guards are not enabled statement-level BEFORE TRUNCATE triggers", guards, err)
	}
	// Positive control: the fixture's guarded empty works and re-enables it.
	if _, err := db.Pool.ExecContext(ctx, emptyAllowlistChain); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.ExecContext(ctx, `TRUNCATE public.repository_allowlist_revisions`); err == nil {
		t.Fatal("the fixture left the TRUNCATE guard disabled")
	}
}

// Issue #1765 (#1768 audit): the TRUNCATE guards ship enabled. The test
// above runs after the allowlist fixture, which re-enables the guards, so it
// cannot see a migration that leaves them disabled; this reads them on a
// database the real migration path just created, before any fixture runs.
func TestAppendOnlyGuardsShipEnabledOnAFreshDatabase(t *testing.T) {
	base := testDB(t)
	ctx := context.Background()
	name := "guards_" + strings.ReplaceAll(NewID(), "-", "")
	if _, err := base.Pool.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = base.Pool.ExecContext(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)") })
	u, err := url.Parse(os.Getenv("AI_SDLC_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	q := u.Query()
	q.Del("dbname")
	q.Del("database")
	q.Del("search_path")
	u.RawQuery = q.Encode()
	fresh, err := Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	if err := fresh.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var database string
	var enabled, present int
	if err := fresh.Pool.QueryRowContext(ctx, `SELECT current_database(),
 count(*) FILTER (WHERE tgenabled='O' AND tgtype=(32|2)), count(*) FROM pg_trigger
 WHERE (tgname='repository_connection_no_truncate' AND tgrelid='public.repository_connections'::regclass)
  OR (tgname='repository_allowlist_revision_no_truncate' AND tgrelid='public.repository_allowlist_revisions'::regclass)`).Scan(&database, &enabled, &present); err != nil {
		t.Fatal(err)
	}
	if database != name || present != 2 || enabled != 2 {
		t.Fatal("the TRUNCATE guards do not ship as enabled statement-level BEFORE TRUNCATE triggers", database, present, enabled)
	}
	// Twin: the guard refuses on the fresh database too, with no fixture.
	if _, err := fresh.Pool.ExecContext(ctx, `TRUNCATE public.repository_connections`); err == nil || !strings.Contains(err.Error(), "is immutable") {
		t.Fatal("TRUNCATE was not refused on a freshly migrated database", err)
	}
}

// A chain whose rows were rewritten behind the triggers (by an identity
// that can disable them) is reported as invalid, and nothing is appended to
// it: tamper evidence, not forgery resistance.
func TestRepositoryAllowlistDetectsATamperedChain(t *testing.T) {
	db := testDB(t)
	resetRepositoryAllowlist(t, db)
	ctx := context.Background()
	first := allowlistFixture(allowlistEntry("example/alpha", false))
	one, err := db.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: first, PreviousDigest: RepositoryAllowlistGenesis, Actor: "gh:operator", Reason: "a"})
	if err != nil {
		t.Fatal(err)
	}
	second := allowlistFixture(allowlistEntry("example/alpha", false), allowlistEntry("example/beta", false))
	two, err := db.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: second, PreviousDigest: one.Digest, Actor: "gh:operator", Reason: "b"})
	if err != nil {
		t.Fatal(err)
	}
	widened := allowlistFixture(allowlistEntry("example/alpha", true))
	widenedRaw, widenedDigest, _ := widened.Canonical()
	nonCanonical := strings.Replace(string(widenedRaw), `"delivery":`, `"delivery" :`, 1)
	nonCanonicalSum := sha256.Sum256([]byte(nonCanonical))
	for name, tamper := range map[string]string{
		// A rewritten first document with a consistent digest breaks the
		// second row's link.
		"rewritten document": fmt.Sprintf(`UPDATE public.repository_allowlist_revisions SET document='%s',digest='%s' WHERE revision=1`, widenedRaw, widenedDigest),
		// A document stored in another form than its canonical one.
		"non-canonical": fmt.Sprintf(`UPDATE public.repository_allowlist_revisions SET document='%s',digest='%x' WHERE revision=2`, nonCanonical, nonCanonicalSum),
		"deleted row":   `DELETE FROM public.repository_allowlist_revisions WHERE revision=1`,
		// Rows renumbered past a gap.
		"gap": `UPDATE public.repository_allowlist_revisions SET revision=3 WHERE revision=2`,
	} {
		t.Run(name, func(t *testing.T) {
			tx, err := db.Pool.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec(`ALTER TABLE public.repository_allowlist_revisions DISABLE TRIGGER USER`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(tamper); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(`ALTER TABLE public.repository_allowlist_revisions ENABLE TRIGGER USER`); err != nil {
				t.Fatal(err)
			}
			if _, err := readRepositoryAllowlist(ctx, tx); !errors.Is(err, ErrRepositoryAllowlistChain) {
				t.Fatal("a tampered chain validated", err)
			}
		})
	}
	// Committed tampering: the inspection and the next record both refuse.
	if _, err := db.Pool.Exec(`ALTER TABLE public.repository_allowlist_revisions DISABLE TRIGGER USER;
UPDATE public.repository_allowlist_revisions SET document='` + string(widenedRaw) + `',digest='` + widenedDigest + `' WHERE revision=1;
ALTER TABLE public.repository_allowlist_revisions ENABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InspectRepositoryAllowlist(ctx); !errors.Is(err, ErrRepositoryAllowlistChain) {
		t.Fatal("a tampered chain was inspected", err)
	}
	if _, err := db.RecordRepositoryAllowlist(ctx, RepositoryAllowlistChange{Document: first, PreviousDigest: two.Digest, Actor: "gh:operator", Reason: "c"}); !errors.Is(err, ErrRepositoryAllowlistChain) {
		t.Fatal("a tampered chain was extended", err)
	}
}

// Only the maintenance identity reads or records the allowlist, and never
// while another maintenance operation holds the lock exclusively.
func TestRepositoryAllowlistNeedsTheMaintenanceIdentity(t *testing.T) {
	db := testDB(t)
	resetRepositoryAllowlist(t, db)
	ctx := context.Background()
	change := RepositoryAllowlistChange{Document: allowlistFixture(), PreviousDigest: RepositoryAllowlistGenesis, Actor: "gh:operator", Reason: "r"}
	var nilDB *DB
	if _, err := nilDB.InspectRepositoryAllowlist(ctx); !errors.Is(err, ErrRepositoryAllowlist) {
		t.Fatal("a nil database was inspected", err)
	}
	if _, err := nilDB.RecordRepositoryAllowlist(ctx, change); !errors.Is(err, ErrRepositoryAllowlist) {
		t.Fatal("a nil database was written", err)
	}
	conn, err := db.Pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(`SELECT pg_advisory_xact_lock(73421019)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InspectRepositoryAllowlist(ctx); !errors.Is(err, ErrRepositoryAllowlist) {
		t.Fatal("an inspection ran under an exclusive maintenance lock", err)
	}
	if _, err := db.RecordRepositoryAllowlist(ctx, change); !errors.Is(err, ErrRepositoryAllowlist) {
		t.Fatal("a revision was recorded under another exclusive maintenance lock", err)
	}
	_ = tx.Rollback()
	_ = conn.Close()

	role := "allowlist_writer_" + strings.ReplaceAll(NewID(), "-", "")
	db.Pool.SetMaxOpenConns(1)
	if _, err := db.Pool.ExecContext(ctx, "CREATE ROLE "+role+" NOSUPERUSER NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Pool.ExecContext(ctx, "RESET ROLE")
		_, _ = db.Pool.ExecContext(ctx, "DROP OWNED BY "+role)
		_, _ = db.Pool.ExecContext(ctx, "DROP ROLE "+role)
	})
	if _, err := db.Pool.ExecContext(ctx, "GRANT SELECT,INSERT ON public.repository_allowlist_revisions TO "+role); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.ExecContext(ctx, "SET ROLE "+role); err != nil {
		t.Fatal(err)
	}
	if _, err := db.InspectRepositoryAllowlist(ctx); !errors.Is(err, ErrRepositoryMaintenanceIdentity) {
		t.Fatal("a filtered role inspected the allowlist", err)
	}
	if _, err := db.RecordRepositoryAllowlist(ctx, change); !errors.Is(err, ErrRepositoryAllowlist) {
		t.Fatal("a filtered role recorded a revision", err)
	}
	// Even granted, forced row security admits no row to it.
	canonical, digest, _ := change.Document.Canonical()
	if _, err := db.Pool.ExecContext(ctx, `INSERT INTO public.repository_allowlist_revisions(revision,document,digest,previous_digest,actor,reason)
 VALUES(1,$1,$2,$3,'gh:operator','r')`, string(canonical), digest, RepositoryAllowlistGenesis); err == nil {
		t.Fatal("forced row security admitted a component insert")
	}
	if _, err := db.Pool.ExecContext(ctx, "RESET ROLE"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordRepositoryAllowlist(ctx, change); err != nil {
		t.Fatal("owner positive control failed", err)
	}
}
