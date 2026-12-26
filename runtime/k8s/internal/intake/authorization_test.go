package intake

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
)

// The identity cases of the authorization rule, each refusal with its
// positive twin (design v1 clauses 2 to 4, L3, L4). The allowlist is 42 and
// 43; 10137 (GitHub's ghost) is configured too and still refused.
func TestAuthorizationRule(t *testing.T) {
	c := config()
	c.AuthorizedActorIDs = []int64{42, 43, ghostDatabaseID}
	edited := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	user := func(id int64) *forge.Account { return &forge.Account{Type: "User", DatabaseID: id} }
	facts := func(edit func(*authorizationFacts)) authorizationFacts {
		f := authorizationFacts{
			Issue:      forge.Issue{ID: 7, Number: 3, User: forge.Actor{ID: 42, Login: "author"}},
			Label:      forge.LabelEvent{ID: 9, Event: "labeled", Actor: forge.Actor{ID: 43}, ActorType: "User", CreatedAt: edited.Add(time.Second)},
			Authorship: forge.Authorship{Number: 3, DatabaseID: 7, Author: user(42)},
		}
		if edit != nil {
			edit(&f)
		}
		return f
	}
	at := func(t time.Time) *time.Time { return &t }
	for _, tc := range []struct {
		name string
		edit func(*authorizationFacts)
		want authorizationState
	}{
		{"never edited, allowlisted author", nil, authorizationGranted},
		{"author outside the allowlist", func(f *authorizationFacts) { f.Authorship.Author = user(44); f.Issue.User.ID = 44 }, authorizationRefused},
		{"author is a Bot", func(f *authorizationFacts) { f.Authorship.Author = &forge.Account{Type: "Bot"} }, authorizationRefused},
		{"author typed Bot with an allowlisted id", func(f *authorizationFacts) { f.Authorship.Author = &forge.Account{Type: "Bot", DatabaseID: 42} }, authorizationRefused},
		{"editor typed Bot with an allowlisted id", func(f *authorizationFacts) {
			f.Authorship.LastEditedAt = at(edited)
			f.Authorship.Editor = &forge.Account{Type: "Bot", DatabaseID: 43}
		}, authorizationRefused},
		{"author is a Mannequin", func(f *authorizationFacts) { f.Authorship.Author = &forge.Account{Type: "Mannequin"} }, authorizationRefused},
		{"null author", func(f *authorizationFacts) { f.Authorship.Author = nil }, authorizationRefused},
		{"ghost author, configured", func(f *authorizationFacts) {
			f.Authorship.Author = user(ghostDatabaseID)
			f.Issue.User.ID = ghostDatabaseID
		}, authorizationRefused},
		{"GraphQL author differs from REST", func(f *authorizationFacts) { f.Authorship.Author = user(43) }, authorizationRefused},
		{"ghost labeler, configured", func(f *authorizationFacts) { f.Label.Actor.ID = ghostDatabaseID }, authorizationRefused},
		{"allowlisted Bot labeler", func(f *authorizationFacts) { f.Label.ActorType = "Bot" }, authorizationRefused},
		{"allowlisted Organization labeler", func(f *authorizationFacts) { f.Label.ActorType = "Organization" }, authorizationRefused},
		{"edited by an allowlisted user before the label", func(f *authorizationFacts) { f.Authorship.LastEditedAt = at(edited); f.Authorship.Editor = user(43) }, authorizationGranted},
		{"edited in the same second as the label", func(f *authorizationFacts) {
			f.Authorship.LastEditedAt = at(edited)
			f.Authorship.Editor = user(43)
			f.Label.CreatedAt = edited
		}, authorizationRefused},
		{"edited after the label", func(f *authorizationFacts) {
			f.Authorship.LastEditedAt = at(edited.Add(2 * time.Second))
			f.Authorship.Editor = user(43)
		}, authorizationRefused},
		{"edited by a user outside the allowlist", func(f *authorizationFacts) { f.Authorship.LastEditedAt = at(edited); f.Authorship.Editor = user(44) }, authorizationRefused},
		{"edited by a Bot", func(f *authorizationFacts) {
			f.Authorship.LastEditedAt = at(edited)
			f.Authorship.Editor = &forge.Account{Type: "Bot"}
		}, authorizationRefused},
		{"edited, null editor", func(f *authorizationFacts) { f.Authorship.LastEditedAt = at(edited) }, authorizationRefused},
		{"edited by the ghost, configured", func(f *authorizationFacts) {
			f.Authorship.LastEditedAt = at(edited)
			f.Authorship.Editor = user(ghostDatabaseID)
		}, authorizationRefused},
		{"never edited, an editor reported anyway", func(f *authorizationFacts) { f.Authorship.Editor = user(44) }, authorizationGranted},
	} {
		if got := authorize(c, facts(tc.edit)); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

// The reads are bound to the snapshot's REST issue: another issue, another
// version or another body is unavailable, never a refusal or a grant; a
// failed read is unavailable with its reason.
func TestAuthorizationIsBoundToTheSnapshot(t *testing.T) {
	p := Poller{Config: config(), Dispositions: true}
	updated := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	issue := forge.Issue{ID: 7, Number: 3, Body: "body\r\n", UpdatedAt: updated, User: forge.Actor{ID: 42, Login: "author"}}
	good := authorshipReads{
		label:      forge.LabelEvent{ID: 9, Actor: forge.Actor{ID: 42}, ActorType: "User", CreatedAt: updated},
		authorship: forge.Authorship{Number: 3, DatabaseID: 7, Body: "body\r\n", UpdatedAt: updated, Author: &forge.Account{Type: "User", DatabaseID: 42}},
	}
	if got := p.decideAuthorization(good, issue); got != (authorization{state: authorizationGranted}) {
		t.Fatal("complete facts not granted", got)
	}
	for name, tc := range map[string]struct {
		edit   func(*authorshipReads)
		reason string
	}{
		"label event read failed": {func(r *authorshipReads) { r.reason = UnavailableLabelEvent }, UnavailableLabelEvent},
		"authorship read failed":  {func(r *authorshipReads) { r.reason = UnavailableAuthorship }, UnavailableAuthorship},
		"another issue number":    {func(r *authorshipReads) { r.authorship.Number = 4 }, UnavailableAuthorship},
		"another issue id":        {func(r *authorshipReads) { r.authorship.DatabaseID = 8 }, UnavailableAuthorship},
		"another version":         {func(r *authorshipReads) { r.authorship.UpdatedAt = updated.Add(time.Second) }, UnavailableUpdatedMismatch},
		"another body":            {func(r *authorshipReads) { r.authorship.Body = "body\n" }, UnavailableBodyMismatch},
	} {
		reads := good
		a := *good.authorship.Author
		reads.authorship.Author = &a
		tc.edit(&reads)
		if got := p.decideAuthorization(reads, issue); got != (authorization{state: authorizationUnavailable, reason: tc.reason}) {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}

// One log line and the gauge once an issue is unavailable in
// AuthorizationAlertScans scans in a row; a complete scan that reads it
// resets it, an incomplete scan resets nothing.
func TestAuthorizationStreaks(t *testing.T) {
	var s AuthorizationStreaks
	unavailable := ScanResult{AuthorizationUnavailable: []AuthorizationUnavailable{{Issue: 3, Reason: UnavailableAuthorship}, {Issue: 3, Reason: UnavailableAuthorship}}}
	for i := 1; i < AuthorizationAlertScans; i++ {
		if alerts, alerting := s.Observe(unavailable, true); len(alerts) != 0 || alerting != 0 {
			t.Fatalf("scan %d alerted early: %v %d", i, alerts, alerting)
		}
	}
	alerts, alerting := s.Observe(unavailable, true)
	if len(alerts) != 1 || alerts[0].Issue != 3 || alerting != 1 {
		t.Fatalf("no alert at %d scans: %v %d", AuthorizationAlertScans, alerts, alerting)
	}
	if alerts, alerting := s.Observe(unavailable, true); len(alerts) != 0 || alerting != 1 {
		t.Fatalf("alert logged twice or gauge cleared: %v %d", alerts, alerting)
	}
	if alerts, alerting := s.Observe(ScanResult{}, false); len(alerts) != 0 || alerting != 1 {
		t.Fatalf("an incomplete scan reset the streak: %v %d", alerts, alerting)
	}
	if _, alerting := s.Observe(ScanResult{}, true); alerting != 0 {
		t.Fatal("a complete scan that read the issue did not reset it", alerting)
	}
	for i := 1; i < AuthorizationAlertScans; i++ {
		if alerts, _ := s.Observe(unavailable, true); len(alerts) != 0 {
			t.Fatal("the streak did not start again from 0")
		}
	}
}

// The allowlist is part of the configuration digest (design v1.1, M2 ii;
// #1811 audit LOW-4, D1): removing one id alone changes it, so every
// held issue is re-gated under the new allowlist.
func TestConfigDigestBindsTheAllowlist(t *testing.T) {
	a, b := config(), config()
	a.AuthorizedActorIDs = []int64{42, 44}
	b.AuthorizedActorIDs = []int64{42}
	if a.Digest() == b.Digest() {
		t.Fatal("the allowlist is not in the configuration digest")
	}
	c := config()
	c.AuthorizedActorIDs = []int64{42, 44}
	if a.Digest() != c.Digest() {
		t.Fatal("equal configurations digest differently")
	}
}
