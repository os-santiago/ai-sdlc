package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// Repository allowlist revisions (migration 0098, issue #1757 S1): the
// operator allowlist of repositories an installation may connect to beyond
// its built-in default, kept as an append-only hash chain of whole public
// documents. Nothing consumes it yet; `repository allowlist` and phase 0
// (issue #1757 S2) will.

// RepositoryAllowlistVersion versions the allowlist document.
const RepositoryAllowlistVersion = "ai-sdlc.repository-allowlist/v1"

// Bounds of one allowlist document.
const (
	MaxRepositoryAllowlistEntries  = 64
	MaxRepositoryAllowlistDocument = 32 * 1024
	// MaxRepositoryAllowlistHistory bounds the revisions one inspection
	// lists, newest first (the whole chain is still validated).
	MaxRepositoryAllowlistHistory = 20
)

// RepositoryAllowlistGenesis is the previous digest of the first revision,
// and the head digest of an empty chain (the built-in default only).
var RepositoryAllowlistGenesis = strings.Repeat("0", 64)

// ErrRepositoryAllowlist never carries driver errors or row contents.
var ErrRepositoryAllowlist = errors.New("repository allowlist refused")

// ErrRepositoryAllowlistStaleChain refuses a revision whose previous digest
// is not the current head digest: another change was recorded since the
// caller read the head. Nothing is written; the caller reads it again.
var ErrRepositoryAllowlistStaleChain = errors.New("repository allowlist refused: stale-chain")

// ErrRepositoryAllowlistChain reports a recorded chain that does not
// validate: a document that is not canonical or valid, a digest that does
// not match its document, a revision gap or a broken link. It is tamper
// evidence; nothing is appended to such a chain.
var ErrRepositoryAllowlistChain = errors.New("repository allowlist refused: invalid-chain")

var (
	allowlistClusterUID  = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	allowlistEnvironment = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	// allowlistActor is gh:<GitHub login>; the login also matches the
	// connection actor pattern (deliveryActor).
	allowlistActor = regexp.MustCompile(`^gh:[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
)

// RepositoryAllowlistDelivery is an entry's delivery grant: the environment
// the target delivers to and the SHA-256 of the delivery options it may use.
type RepositoryAllowlistDelivery struct {
	Environment   string `json:"environment"`
	OptionsSHA256 string `json:"optionsSHA256"`
}

// RepositoryAllowlistEntry admits one exact repository (owner/name, no
// wildcard), pinned to its project manifest digest, with an optional
// delivery grant (null: the target never delivers).
type RepositoryAllowlistEntry struct {
	Delivery       *RepositoryAllowlistDelivery `json:"delivery"`
	ManifestSHA256 string                       `json:"manifestSHA256"`
	Repository     string                       `json:"repository"`
}

// RepositoryAllowlist is one allowlist document. Its fields are declared in
// key order, so json.Marshal writes its canonical form: object keys sorted,
// no insignificant whitespace, entries sorted by repository (every value is
// ASCII without characters JSON escapes). That is the form of
// json.dumps(document, sort_keys=True, separators=(',', ':')) too.
type RepositoryAllowlist struct {
	ClusterUID string                     `json:"clusterUID"`
	Entries    []RepositoryAllowlistEntry `json:"entries"`
	Version    string                     `json:"version"`
}

// Validate checks the document: its version, the installation's cluster UID,
// at most MaxRepositoryAllowlistEntries entries sorted by repository with no
// repository twice (compared case-insensitively, as GitHub does), each an
// exact owner/name with a manifest digest and a well-formed delivery grant or
// none.
func (a RepositoryAllowlist) Validate() error {
	if a.Version != RepositoryAllowlistVersion || !allowlistClusterUID.MatchString(a.ClusterUID) || a.Entries == nil ||
		len(a.Entries) > MaxRepositoryAllowlistEntries {
		return ErrRepositoryAllowlist
	}
	seen := map[string]bool{}
	for i, entry := range a.Entries {
		if !laneRepository.MatchString(entry.Repository) || !modelDigest.MatchString(entry.ManifestSHA256) || seen[strings.ToLower(entry.Repository)] {
			return ErrRepositoryAllowlist
		}
		if i > 0 && a.Entries[i-1].Repository >= entry.Repository {
			return ErrRepositoryAllowlist
		}
		if entry.Delivery != nil && (!allowlistEnvironment.MatchString(entry.Delivery.Environment) || !modelDigest.MatchString(entry.Delivery.OptionsSHA256)) {
			return ErrRepositoryAllowlist
		}
		seen[strings.ToLower(entry.Repository)] = true
	}
	return nil
}

// Canonical returns the document's canonical JSON and its SHA-256 digest.
func (a RepositoryAllowlist) Canonical() ([]byte, string, error) {
	if a.Validate() != nil {
		return nil, "", ErrRepositoryAllowlist
	}
	raw, err := json.Marshal(a)
	if err != nil || len(raw) > MaxRepositoryAllowlistDocument {
		return nil, "", ErrRepositoryAllowlist
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:]), nil
}

// ParseRepositoryAllowlist decodes a document that must already be in its
// canonical form, byte for byte: a valid document written another way (key
// order, whitespace, an omitted null delivery) is refused, so one document
// has exactly one digest.
func ParseRepositoryAllowlist(raw []byte) (RepositoryAllowlist, string, error) {
	if len(raw) == 0 || len(raw) > MaxRepositoryAllowlistDocument {
		return RepositoryAllowlist{}, "", ErrRepositoryAllowlist
	}
	var document RepositoryAllowlist
	if authority.DecodeStrict(raw, &document) != nil {
		return RepositoryAllowlist{}, "", ErrRepositoryAllowlist
	}
	canonical, digest, err := document.Canonical()
	if err != nil || !bytes.Equal(canonical, raw) {
		return RepositoryAllowlist{}, "", ErrRepositoryAllowlist
	}
	return document, digest, nil
}

// RepositoryAllowlistRevisionRecord is one recorded revision's metadata.
type RepositoryAllowlistRevisionRecord struct {
	Revision       int64     `json:"revision"`
	Digest         string    `json:"digest"`
	PreviousDigest string    `json:"previousDigest"`
	Actor          string    `json:"actor"`
	Reason         string    `json:"reason"`
	At             time.Time `json:"at"`
}

// RepositoryAllowlistInspection is the validated chain: how many revisions
// it holds, the head digest (RepositoryAllowlistGenesis when empty), the
// head document (nil when empty: the built-in default only) and the newest
// revisions' metadata, newest first.
type RepositoryAllowlistInspection struct {
	Revisions  int64                               `json:"revisions"`
	HeadDigest string                              `json:"headDigest"`
	Document   *RepositoryAllowlist                `json:"document"`
	History    []RepositoryAllowlistRevisionRecord `json:"history"`
	// listed holds every repository (lower case) an entry of any revision
	// of the validated chain named: a removal is sticky for
	// ConnectRepository's served-before fallback (#1757 S7a).
	listed map[string]bool
}

// everListed reports whether any revision of the validated chain had an
// entry for repository (case-insensitively).
func (a RepositoryAllowlistInspection) everListed(repository string) bool {
	return a.listed[strings.ToLower(repository)]
}

// RepositoryAllowlistChange is one revision to record: the whole new
// document, the head digest it replaces (compare-and-swap), who and why.
type RepositoryAllowlistChange struct {
	Document       RepositoryAllowlist
	PreviousDigest string
	Actor, Reason  string
}

// readRepositoryAllowlist reads and validates the whole chain in tx, oldest
// first: revisions numbered from 1 without a gap, the first naming the
// genesis digest and every other the digest of the one before, each
// document canonical and valid and its digest the SHA-256 of the stored
// bytes. Documents are validated as they stream; only the head is kept.
func readRepositoryAllowlist(ctx context.Context, tx *sql.Tx) (RepositoryAllowlistInspection, error) {
	out := RepositoryAllowlistInspection{HeadDigest: RepositoryAllowlistGenesis, History: []RepositoryAllowlistRevisionRecord{}, listed: map[string]bool{}}
	rows, err := tx.QueryContext(ctx, `SELECT revision,document,digest,previous_digest,actor,reason,at FROM public.repository_allowlist_revisions ORDER BY revision`)
	if err != nil {
		return RepositoryAllowlistInspection{}, ErrRepositoryAllowlist
	}
	defer rows.Close()
	var recent []RepositoryAllowlistRevisionRecord
	for rows.Next() {
		var record RepositoryAllowlistRevisionRecord
		var document string
		if err := rows.Scan(&record.Revision, &document, &record.Digest, &record.PreviousDigest, &record.Actor, &record.Reason, &record.At); err != nil {
			return RepositoryAllowlistInspection{}, ErrRepositoryAllowlist
		}
		parsed, digest, err := ParseRepositoryAllowlist([]byte(document))
		if err != nil || record.Revision != out.Revisions+1 || record.PreviousDigest != out.HeadDigest || record.Digest != digest ||
			!allowlistActor.MatchString(record.Actor) || !deliveryNote.MatchString(record.Reason) || len(record.Reason) > 500 {
			return RepositoryAllowlistInspection{}, ErrRepositoryAllowlistChain
		}
		record.At = record.At.UTC()
		out.Revisions, out.HeadDigest, out.Document = record.Revision, digest, &parsed
		for _, entry := range parsed.Entries {
			out.listed[strings.ToLower(entry.Repository)] = true
		}
		recent = append(recent, record)
		if len(recent) > MaxRepositoryAllowlistHistory {
			recent = recent[1:]
		}
	}
	if rows.Err() != nil {
		return RepositoryAllowlistInspection{}, ErrRepositoryAllowlist
	}
	for i := len(recent) - 1; i >= 0; i-- {
		out.History = append(out.History, recent[i])
	}
	return out, nil
}

// InspectRepositoryAllowlist reads and validates the allowlist chain in a
// read-only maintenance transaction (withReadOnlyMaintenanceTx), holding the
// maintenance lock shared so it never reads while a revision is recorded.
// It refuses with ErrRepositoryAllowlistChain when the chain does not
// validate and with ErrRepositoryMaintenanceIdentity for an identity that
// can never read it.
func (db *DB) InspectRepositoryAllowlist(ctx context.Context) (RepositoryAllowlistInspection, error) {
	if db == nil || db.Pool == nil {
		return RepositoryAllowlistInspection{}, ErrRepositoryAllowlist
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out RepositoryAllowlistInspection
	err := db.withReadOnlyMaintenanceTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = readRepositoryAllowlist(ctx, tx)
		return err
	})
	switch {
	case errors.Is(err, ErrRepositoryMaintenanceIdentity):
		return RepositoryAllowlistInspection{}, ErrRepositoryMaintenanceIdentity
	case errors.Is(err, ErrRepositoryAllowlistChain):
		return RepositoryAllowlistInspection{}, ErrRepositoryAllowlistChain
	case err != nil:
		return RepositoryAllowlistInspection{}, ErrRepositoryAllowlist
	}
	return out, nil
}

// RecordRepositoryAllowlist appends c.Document as the next revision in one
// maintenance transaction (maintenanceTx: the maintenance identity on a
// primary, holding the maintenance lock exclusively). It reads and validates
// the whole chain first and refuses, writing nothing:
//   - with ErrRepositoryAllowlistChain when the recorded chain does not
//     validate;
//   - with ErrRepositoryAllowlistStaleChain unless c.PreviousDigest is the
//     current head digest (RepositoryAllowlistGenesis on an empty chain);
//   - with ErrRepositoryAllowlist for an invalid document, actor or reason,
//     or any other failure.
//
// The table's chain trigger enforces the same link for every writer. It
// returns the recorded revision.
func (db *DB) RecordRepositoryAllowlist(ctx context.Context, c RepositoryAllowlistChange) (RepositoryAllowlistRevisionRecord, error) {
	canonical, digest, err := c.Document.Canonical()
	if err != nil || !modelDigest.MatchString(c.PreviousDigest) || !allowlistActor.MatchString(c.Actor) || !deliveryNote.MatchString(c.Reason) ||
		len(c.Reason) > 500 {
		return RepositoryAllowlistRevisionRecord{}, ErrRepositoryAllowlist
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var out RepositoryAllowlistRevisionRecord
	err = db.maintenanceTx(ctx, func(tx *sql.Tx) error {
		// The maintenance lock already serializes writers; the table lock
		// also excludes a writer that does not take it.
		if _, err := tx.ExecContext(ctx, `LOCK TABLE public.repository_allowlist_revisions IN EXCLUSIVE MODE`); err != nil {
			return ErrRepositoryAllowlist
		}
		chain, err := readRepositoryAllowlist(ctx, tx)
		if err != nil {
			return err
		}
		if chain.HeadDigest != c.PreviousDigest {
			return ErrRepositoryAllowlistStaleChain
		}
		out = RepositoryAllowlistRevisionRecord{Revision: chain.Revisions + 1, Digest: digest, PreviousDigest: chain.HeadDigest, Actor: c.Actor, Reason: c.Reason}
		if err := tx.QueryRowContext(ctx, `INSERT INTO public.repository_allowlist_revisions(revision,document,digest,previous_digest,actor,reason)
 VALUES($1,$2,$3,$4,$5,$6) RETURNING at`, out.Revision, string(canonical), digest, out.PreviousDigest, c.Actor, c.Reason).Scan(&out.At); err != nil {
			return ErrRepositoryAllowlist
		}
		out.At = out.At.UTC()
		return nil
	})
	switch {
	case errors.Is(err, ErrRepositoryAllowlistStaleChain):
		return RepositoryAllowlistRevisionRecord{}, ErrRepositoryAllowlistStaleChain
	case errors.Is(err, ErrRepositoryAllowlistChain):
		return RepositoryAllowlistRevisionRecord{}, ErrRepositoryAllowlistChain
	case err != nil:
		return RepositoryAllowlistRevisionRecord{}, ErrRepositoryAllowlist
	}
	return out, nil
}
