package intake

import (
	"context"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
)

// The authorization of a dependency advisory (issue #1732 stage 3 part 2b,
// docs/architecture/vulnerability-intake.md#authorization): the disposition
// gate decides an eligible issue only when its current body is endorsed by
// allowlisted people. Eligibility (an allowlisted actor applied the trigger
// label) is unchanged: an issue that is not an authorized advisory is still
// eligible and goes to generation, the flow without a disposition.
//
// The facts are read for an eligible issue whose body has a visible
// reported finding (reportsFinding), with the gate on, between the two REST
// reads of its snapshot: the authorizing label event (for its created_at)
// and one GraphQL read of the author, the last editor, lastEditedAt,
// updatedAt and the raw body. They stay out of Snapshot and its content
// revision: the snapshot is persisted and read strictly by other
// components, and a new field or revision formula would re-record every
// tracked issue on upgrade.

// AuthorshipSource is the forge's authorship reads (forge.Client). A Source
// without them never requests a disposition.
type AuthorshipSource interface {
	LabelEvent(ctx context.Context, number int, id int64, label string, actor int64) (forge.LabelEvent, error)
	Authorship(ctx context.Context, number int) (forge.Authorship, error)
}

var _ AuthorshipSource = (*forge.Client)(nil)

// authorizationState is the outcome of an issue's authorization.
type authorizationState int

const (
	// authorizationNotRequested: the gate is off, the issue is not
	// eligible, its body has no visible reported finding, or the source
	// has no authorship reads. The gate does not apply; an open row is
	// released as disabled.
	authorizationNotRequested authorizationState = iota
	// authorizationRefused: a definite refusal from complete facts. The
	// gate does not apply; an open row is released as unauthorized.
	authorizationRefused
	// authorizationGranted: the gate applies.
	authorizationGranted
	// authorizationUnavailable: the facts could not be read completely
	// (a rate limit is a scan failure instead). The issue is skipped:
	// nothing is recorded, its hold and its row stay as they are.
	authorizationUnavailable
)

// authorization is an issue's authorization outcome and, when unavailable,
// its reason (one of AuthorizationUnavailableReasons).
type authorization struct {
	state  authorizationState
	reason string
}

// Reasons an issue's authorization was unavailable (the label of
// ai_sdlc_intake_authorization_unavailable_total).
const (
	// UnavailableLabelEvent: the authorizing label event could not be read
	// or was not that event.
	UnavailableLabelEvent = "label-event"
	// UnavailableAuthorship: the GraphQL read failed, was incomplete or
	// named another issue.
	UnavailableAuthorship = "authorship"
	// UnavailableBodyMismatch: the GraphQL body differs from the REST
	// body, byte for byte.
	UnavailableBodyMismatch = "body-mismatch"
	// UnavailableUpdatedMismatch: the GraphQL updatedAt differs from the
	// REST updated_at of the snapshot's reads (another version was read).
	UnavailableUpdatedMismatch = "updated-mismatch"
)

// AuthorizationUnavailableReasons is the closed set of unavailable reasons.
var AuthorizationUnavailableReasons = []string{UnavailableLabelEvent, UnavailableAuthorship, UnavailableBodyMismatch, UnavailableUpdatedMismatch}

// ghostDatabaseID is GitHub's ghost user, which stands for every deleted
// account: never an authorized author, editor or labeler, even if
// configured.
const ghostDatabaseID = 10137

// authorizationFacts are the complete facts of one issue: the REST issue of
// the snapshot, the authorizing label event and the GraphQL authorship.
type authorizationFacts struct {
	Issue      forge.Issue
	Label      forge.LabelEvent
	Authorship forge.Authorship
}

// allowedPerson reports whether a is a User account in the allowlist and not
// the ghost. Logins are never compared.
func allowedPerson(c Config, a *forge.Account) bool {
	return a != nil && a.Type == "User" && a.DatabaseID > 0 && a.DatabaseID != ghostDatabaseID && c.AllowsActor(forge.Actor{ID: a.DatabaseID})
}

// authorize is the authorization rule, a pure function of the facts and the
// configuration (design v1, clauses 2 to 4; the identity cases are in the
// architecture document):
//
//   - the author is an allowlisted User, the same account as the REST
//     author (user.id);
//   - the authorizing label was applied by a User account that is not the
//     ghost (eligibility already requires it allowlisted): an allowlisted
//     bot that labels automatically endorses nothing;
//   - when the body was ever edited (lastEditedAt set), the label is
//     strictly newer than the last edit, and the last editor is an
//     allowlisted User. GitHub timestamps have one-second resolution, so a
//     label in the same second as the edit is a refusal: an edit after the
//     label needs a new label (a remove and re-add, a new event).
//
// Anything else is a definite refusal; a null author, or a null editor of an
// edited body, is a refusal, never "no edit".
func authorize(c Config, f authorizationFacts) authorizationState {
	a := f.Authorship
	switch {
	case !allowedPerson(c, a.Author) || a.Author.DatabaseID != f.Issue.User.ID:
		return authorizationRefused
	case f.Label.ActorType != "User" || f.Label.Actor.ID == ghostDatabaseID:
		return authorizationRefused
	case a.LastEditedAt != nil && (!f.Label.CreatedAt.After(*a.LastEditedAt) || !allowedPerson(c, a.Editor)):
		return authorizationRefused
	}
	return authorizationGranted
}

// authorizationDue reports whether the gate decides the issue from its
// authorization: the authorship reads are requested and the source can
// make them (a Source without them never requests a disposition).
func (p Poller) authorizationDue(issue forge.Issue, actor forge.Actor, event int64) bool {
	_, ok := p.Source.(AuthorshipSource)
	return ok && p.authorizationRequested(issue, actor, event)
}

// authorizationRequested reports whether an issue read first needs its
// authorization: the gate is on, the issue is eligible from that read and
// its body has a visible reported finding.
func (p Poller) authorizationRequested(issue forge.Issue, actor forge.Actor, event int64) bool {
	return p.Dispositions && issue.State == "open" && issue.HasLabel(p.Config.TriggerLabel) && p.Config.AllowsActor(actor) && event > 0 && reportsFinding(issue.Body)
}

// authorshipReads are the facts read between the two REST reads, or the
// reason they are unavailable.
type authorshipReads struct {
	label      forge.LabelEvent
	authorship forge.Authorship
	reason     string
}

// readAuthorship reads the label event and the GraphQL authorship. A rate
// limit is returned as an error (the scan backs off); any other failure is
// an unavailable reason.
func readAuthorship(ctx context.Context, source AuthorshipSource, number int, event int64, label string, actor int64) (authorshipReads, error) {
	var reads authorshipReads
	var err error
	if reads.label, err = source.LabelEvent(ctx, number, event, label, actor); err != nil {
		if forge.RateLimited(err) {
			return reads, err
		}
		reads.reason = UnavailableLabelEvent
		return reads, nil
	}
	if reads.authorship, err = source.Authorship(ctx, number); err != nil {
		if forge.RateLimited(err) {
			return reads, err
		}
		reads.reason = UnavailableAuthorship
	}
	return reads, nil
}

// decideAuthorization binds the reads to the snapshot's REST issue (read
// twice, equal) and applies the rule: another issue, another version
// (updatedAt) or another body is unavailable, never a refusal.
func (p Poller) decideAuthorization(reads authorshipReads, issue forge.Issue) authorization {
	if reads.reason != "" {
		return authorization{state: authorizationUnavailable, reason: reads.reason}
	}
	a := reads.authorship
	switch {
	case a.Number != issue.Number || a.DatabaseID != issue.ID:
		return authorization{state: authorizationUnavailable, reason: UnavailableAuthorship}
	case !a.UpdatedAt.Equal(issue.UpdatedAt):
		return authorization{state: authorizationUnavailable, reason: UnavailableUpdatedMismatch}
	case a.Body != issue.Body:
		return authorization{state: authorizationUnavailable, reason: UnavailableBodyMismatch}
	}
	return authorization{state: authorize(p.Config, authorizationFacts{Issue: issue, Label: reads.label, Authorship: a})}
}

// AuthorizationAlertScans is how many scans in a row an issue's
// authorization may be unavailable before the intake logs it once and
// counts it in ai_sdlc_intake_authorization_unavailable_issues (design
// v1.2): its hold and open row are kept meanwhile, bounded by the row's
// expiry once a scan reads it again.
const AuthorizationAlertScans = 5

// AuthorizationStreaks counts, per issue, the scans in a row whose
// authorization read was unavailable. It lives in memory, so a restart
// resets it (the runbook's rate rule on the counter covers that). The zero
// value is ready to use; it is not safe for concurrent use.
type AuthorizationStreaks struct {
	counts map[int]int
}

// Observe records one scan: every issue the scan found unavailable
// advances, and a scan that completed (complete) resets every other issue,
// which it read or no longer tracks. An incomplete scan resets nothing. It
// returns the issues that reached AuthorizationAlertScans in this scan (to
// log once) and how many issues are at or past it.
func (s *AuthorizationStreaks) Observe(result ScanResult, complete bool) (alerts []AuthorizationUnavailable, alerting int) {
	if s.counts == nil {
		s.counts = map[int]int{}
	}
	seen := map[int]bool{}
	for _, u := range result.AuthorizationUnavailable {
		if seen[u.Issue] {
			continue
		}
		seen[u.Issue] = true
		s.counts[u.Issue]++
		if s.counts[u.Issue] == AuthorizationAlertScans {
			alerts = append(alerts, u)
		}
	}
	for issue, n := range s.counts {
		if complete && !seen[issue] {
			delete(s.counts, issue)
			continue
		}
		if n >= AuthorizationAlertScans {
			alerting++
		}
	}
	return alerts, alerting
}
