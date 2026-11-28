package externalreview

import (
	"regexp"
	"sort"
)

// Scope is the reviewed file scope a repair may change: the manifest's
// publication allow/deny rules and its test harness. project.Manifest
// satisfies it through ManifestScope.
type Scope interface {
	Allows(path string) bool
	Harness(path string) bool
}

// Thread is one unresolved review thread as the forge reports it. Body is the
// raw, untrusted first comment.
type Thread struct {
	ID        string
	CommentID int64
	Author    string
	Path      string
	Line      int
	Outdated  bool
	Body      string
	// Oversized: the first comment is larger than MaxRawCommentBytes, so
	// the reader dropped it (Body is empty) and the thread is unreadable.
	Oversized bool
}

var threadID = regexp.MustCompile(`^PRRT_[A-Za-z0-9_-]{1,96}$`)

// Not-applicable codes: the closed set of reasons a thread is answered
// without being fed to the generator.
const (
	CodeOutdated       = "outdated"
	CodeAuthor         = "author-not-allowed"
	CodeOutsideScope   = "outside-publication-scope"
	CodeHarness        = "test-harness"
	CodeUnreadable     = "unreadable"
	CodeOverLimit      = "over-thread-limit"
	CodeNotReproduced  = "not-reproduced"
	CodeOutsideRequest = "outside-request"
)

// Codes lists every not-applicable code.
var Codes = []string{CodeOutdated, CodeAuthor, CodeOutsideScope, CodeHarness, CodeUnreadable, CodeOverLimit, CodeNotReproduced, CodeOutsideRequest}

// Skipped is a thread answered as not applicable, with its code.
type Skipped struct {
	Thread string
	Code   string
}

// Triage splits a pull request's unresolved threads into the items one round
// may address and the threads answered as not applicable. Only the reviewed
// policy and scope decide; thread text never does:
//   - a thread whose ID is malformed is refused outright (ErrFeedback);
//   - a thread by an actor the policy does not list is CodeAuthor, decided
//     first, so no other code (and no reply: see Answered) ever applies to
//     a maintainer's or another person's thread;
//   - an outdated thread, one on a path the publication may not change or
//     on the test harness, and one whose text is oversized, empty or
//     unreadable after Sanitize, is not applicable;
//   - threads beyond MaxThreads (in thread ID order) are CodeOverLimit.
//
// The repair round needs at least one item; the caller must not derive one
// otherwise.
func Triage(c Config, s Scope, threads []Thread) ([]Item, []Skipped, error) {
	if !c.Valid() || s == nil || len(threads) > 100 {
		return nil, nil, ErrFeedback
	}
	sorted := append([]Thread{}, threads...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	seen := map[string]bool{}
	items, skipped := []Item{}, []Skipped{}
	for _, t := range sorted {
		if !threadID.MatchString(t.ID) || seen[t.ID] || t.CommentID <= 0 || t.Line < 0 {
			return nil, nil, ErrFeedback
		}
		seen[t.ID] = true
		code := ""
		text, e := "", error(nil)
		switch {
		case !c.actor(t.Author):
			code = CodeAuthor
		case t.Outdated:
			code = CodeOutdated
		case !s.Allows(t.Path):
			code = CodeOutsideScope
		case s.Harness(t.Path):
			code = CodeHarness
		case t.Oversized:
			code = CodeUnreadable
		default:
			if text, e = Sanitize(t.Body); e != nil {
				code = CodeUnreadable
			}
		}
		if code == "" && len(items) >= c.MaxThreads {
			code = CodeOverLimit
		}
		if code != "" {
			skipped = append(skipped, Skipped{Thread: t.ID, Code: code})
			continue
		}
		items = append(items, Item{Thread: t.ID, Path: t.Path, Line: t.Line, Text: text})
	}
	if len(items) > 0 {
		if _, e := encode(items); e != nil {
			return nil, nil, e
		}
	}
	return items, skipped, nil
}
