package store

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/merging"
)

// MergeJournal keeps policy verification inside every authority-bearing journal
// boundary. The loader reads reviewed installation configuration, never an issue
// or caller-provided policy. No installed controller constructs this yet.
type MergeJournal struct {
	*DB
	load func() (authority.Policy, error)
}

func NewMergeJournal(db *DB, load func() (authority.Policy, error)) *MergeJournal {
	return &MergeJournal{db, load}
}
func (j *MergeJournal) currentAuthority(payload, receipt, gate []byte, now time.Time) (authority.Policy, error) {
	return j.currentGateAuthority(payload, receipt, gate, now, false)
}

// currentGateAuthority verifies fresh signed authority bound to the observed
// gate: a ready gate for a merge, or, with refusal, a gate that observed a
// concluded failed required check (mergegate.Observation.RequiredCheckFailed)
// for a stop (RefuseMerge).
func (j *MergeJournal) currentGateAuthority(payload, receipt, gate []byte, now time.Time, refusal bool) (authority.Policy, error) {
	if j == nil || j.DB == nil || j.load == nil {
		return authority.Policy{}, ErrExecution
	}
	p, e := j.load()
	if e != nil || verifyGateAuthority(p, payload, receipt, gate, now, refusal) != nil {
		return authority.Policy{}, ErrExecution
	}
	return p, nil
}
func verifyMergeAuthority(p authority.Policy, payload, receipt, gate []byte, now time.Time) error {
	return verifyGateAuthority(p, payload, receipt, gate, now, false)
}

// verifyGateAuthority checks a signed merge command against the gate it
// binds. Without refusal the gate must be ready: no reason, no failed check.
// With refusal it must be the opposite, a terminal observation: not ready,
// a concluded failed required check or a head held only by failed checks
// that are not required (never both), and "checks-not-passed" among its
// reasons. A refusal command never authorizes a merge: the request it
// records is failed in the transaction that inserts it.
func verifyGateAuthority(p authority.Policy, payload, receipt, gate []byte, now time.Time, refusal bool) error {
	if len(receipt) == 0 || len(receipt) > 4096 || len(gate) == 0 || len(gate) > 16384 {
		return ErrExecution
	}
	var signed authority.Receipt
	if authority.DecodeStrict(receipt, &signed) != nil {
		return ErrExecution
	}
	c, e := merging.Verify(p, signed, payload, now)
	if e != nil || authority.Digest(gate) != c.GateSHA256 {
		return ErrExecution
	}
	var observed mergegate.Observation
	if authority.DecodeStrict(gate, &observed) != nil || observed.MergeAuthorized || observed.Reasons == nil || observed.Expected != c.Expected() {
		return ErrExecution
	}
	if refusal {
		// Exactly one kind of terminal check observation: a failed
		// required check, or (issue #1502) a head held only by failed
		// checks that are not required. insertMerge binds the kind to the
		// reason (refusalGateKind).
		// The failure's completion time comes with the flag, from the same
		// snapshot (mergegate.Observation.FailedAt, issue #1589).
		if observed.Ready || observed.RequiredCheckFailed == observed.NonRequiredCheckFailed || observed.FailedAt.IsZero() || !slices.Contains(observed.Reasons, mergegate.ReasonChecksNotPassed) {
			return ErrExecution
		}
	} else if !observed.Ready || observed.RequiredCheckFailed || observed.NonRequiredCheckFailed || !observed.FailedAt.IsZero() || len(observed.Reasons) != 0 {
		return ErrExecution
	}
	for _, d := range []string{observed.PolicySHA256, observed.ChecksSHA256, observed.ReviewsSHA256} {
		if !modelDigest.MatchString(d) {
			return ErrExecution
		}
	}
	issued := time.UnixMilli(c.IssuedAt)
	if observed.ObservedAt.IsZero() || observed.ObservedAt.After(issued.Add(5*time.Second)) || observed.ObservedAt.Before(issued.Add(-30*time.Second)) || observed.ObservedAt.After(now.Add(5*time.Second)) || !now.Before(observed.ObservedAt.Add(30*time.Second)) || time.UnixMilli(c.ExpiresAt).After(observed.ObservedAt.Add(30*time.Second)) {
		return ErrExecution
	}
	// Public policy only: bound storage prevents arbitrary configuration payloads.
	raw, e := json.Marshal(p)
	if e != nil || len(raw) > 32768 {
		return ErrExecution
	}
	return nil
}
