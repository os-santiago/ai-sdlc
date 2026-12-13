package publicationflow

import (
	"context"
	"log"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publication"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationrecovery"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// Outcomes of resolving an ambiguous tree or commit write by lookup, as
// logged on the bounded line "publication lookup: effect=<kind>
// outcome=<outcome>". Only the first two let the publication continue.
const (
	// ResolvedByLookup: the expected object exists; the effect is
	// acknowledged with its SHA and the publication continues.
	ResolvedByLookup = "resolved-by-lookup"
	// RetriedAfterAbsent: the expected object is proven absent; the attempt
	// is recorded not sent and the identical request is sent once more.
	RetriedAfterAbsent = "retried-after-absent"
	// The effect stays uncertain and the publication is quarantined:
	// something else exists under the expected SHA, the lookup could not
	// prove either state, or the single retry is also absent.
	LookupMismatch      = "mismatch"
	LookupUnavailable   = "unavailable"
	LookupAbsentAgain   = "absent-after-retry"
	lookupObserveBudget = 30 * time.Second
)

// lookup carries the release manager's read-only forge view into a run. A
// zero lookup (no observer) never resolves anything: every ambiguous write
// quarantines publication, as before issue #1013.
type lookup struct {
	observer publicationrecovery.Observer
	log      func(string, ...any)
	// base, when set, reads main before the claim (baseMoved).
	base BaseReader
}

func (l lookup) logf(format string, args ...any) {
	if l.log != nil {
		l.log(format, args...)
		return
	}
	log.Printf(format, args...)
}

// attempt is one journaled send of an effect.
type attempt struct {
	intent  store.PublicationEffect
	calls   int
	receipt store.PublicationReceipt
	err     error
}

// lookupEligible reports whether a failed attempt is ambiguous in the sense
// a lookup can resolve: its intent was journaled and the pre-send fence
// passed (fence call 1, so the request may have left), the post-response
// fence was never reached (no call 2, so authority was not found lost after
// a response), and the writer's class says the outcome is unknown: the
// connection, TLS or deadline failed, the forge answered 5xx, or a 201 body
// could not be read. A 4xx, a mismatched 201, a fence loss or a failure
// without a class keeps the quarantine.
func lookupEligible(a attempt, class string) bool {
	if a.calls != 1 || a.intent.Token == "" {
		return false
	}
	switch class {
	case publication.StopTransport, publication.StopResponse, "status-500", "status-502", "status-503", "status-504", "status-5xx":
		return true
	}
	return false
}

// resolveByLookup reads the object an ambiguous tree or commit write
// planned, with the release manager's read-only forge view. The expectation
// is derived from the journaled request: its request digest must equal the
// digest journaled before the POST, so the read names exactly the object
// that request creates. Current authority is re-checked before and after
// the read. It returns publication.ObservedExact, ObservedAbsent or
// ObservedDifferent, or "" when nothing was proven.
func resolveByLookup(ctx context.Context, observer publicationrecovery.Observer, fence func(context.Context) error, intent store.PublicationEffect, expect func() (publication.Expectation, error)) (publication.Expectation, string) {
	x, e := expect()
	if e != nil || x.Kind != intent.Kind || x.RequestDigest != intent.RequestDigest || fence(ctx) != nil {
		return publication.Expectation{}, ""
	}
	read, stop := context.WithTimeout(ctx, lookupObserveBudget)
	seen, e := observer.Observe(read, x)
	stop()
	if e != nil || fence(ctx) != nil {
		return publication.Expectation{}, ""
	}
	switch seen.State {
	case publication.ObservedExact, publication.ObservedAbsent, publication.ObservedDifferent:
		return x, seen.State
	}
	return publication.Expectation{}, ""
}

// lookupStays names a lookup outcome that keeps the effect uncertain.
func lookupStays(retried bool, state string) string {
	switch {
	case state == publication.ObservedAbsent && retried:
		return LookupAbsentAgain
	case state == publication.ObservedDifferent:
		return LookupMismatch
	}
	return LookupUnavailable
}
