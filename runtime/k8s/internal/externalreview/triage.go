package externalreview

import (
	"regexp"
	"slices"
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
	// Comments is the thread's comment count and Authors the author of each
	// of its first MaxThreadComments comments, in order ("" for an account
	// the forge no longer names). CommentIDs are those comments' node IDs
	// and Edited whether the forge reports each as edited (lastEditedAt),
	// index for index with Authors.
	Comments   int
	Authors    []string
	CommentIDs []string
	Edited     []bool
	// SelfReplies are the comment IDs of the replies ai-sdlc journaled as
	// sent on the thread (store.ExternalReviewSentReplies). A comment by
	// ai-sdlc's own login is ai-sdlc's only when its ID is one of them and
	// it was never edited: the publication login can be a person's account
	// (gh-cli mode uses the installing maintainer's), who could post, edit
	// or replace a comment under it, so any other comment by it is that
	// person's.
	SelfReplies []string
}

// MaxThreadComments bounds the comment authors read per thread. A thread
// with more comments has participants nobody checked.
const MaxThreadComments = 20

// participantsListed reports whether every comment of t is by a listed
// actor or is one of ai-sdlc's own journaled replies: the comment count is
// known and within MaxThreadComments, every author is read, and none is
// anyone else. A comment by self (the publication credential's login) is
// ai-sdlc's only when it is one of the journaled replies (its comment ID is
// in t.SelfReplies) and was never edited; self is never trusted by login
// alone, because in gh-cli mode it is the installing maintainer's own
// account. Any comment the forge reports edited (lastEditedAt), by anyone,
// is a person's. A thread where a person (a maintainer writing "still wrong,
// don't merge", say) has replied is not ai-sdlc's to answer or resolve.
func (c Config) participantsListed(self string, t Thread) bool {
	if t.Comments < 1 || t.Comments > MaxThreadComments || len(t.Authors) != t.Comments || len(t.CommentIDs) != t.Comments || len(t.Edited) != t.Comments {
		return false
	}
	for i, a := range t.Authors {
		switch {
		case a == "" || t.Edited[i]:
			// An edited comment, even a listed actor's, may now say anything
			// a person with edit rights wrote ("don't merge"): a person's.
			return false
		case c.actor(a):
		case a == self:
			if t.CommentIDs[i] == "" || !slices.Contains(t.SelfReplies, t.CommentIDs[i]) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// OwnThread reports whether Triage's participant rule leaves t to ai-sdlc:
// its first comment is by a listed actor, and every comment is by a listed
// actor or is one of ai-sdlc's own journaled, unedited replies
// (t.SelfReplies, by self). A thread anyone else opened or joined, or whose participants
// cannot all be read, is a person's, and is never answered or resolved.
func (c Config) OwnThread(self string, t Thread) bool {
	return c.actor(t.Author) && c.participantsListed(self, t)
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
//   - a thread with any comment by someone who is neither an actor the
//     policy lists nor self (ai-sdlc's own login), or whose participants
//     cannot all be read, is CodeAuthor, decided first, so no other code
//     (and no reply or resolution: see Answered) ever applies to a thread a
//     maintainer or another person opened or joined;
//   - an outdated thread, one on a path the publication may not change or
//     on the test harness, and one whose text is oversized, empty or
//     unreadable after Sanitize, is not applicable;
//   - threads beyond MaxThreads (in thread ID order) are CodeOverLimit.
//
// The repair round needs at least one item; the caller must not derive one
// otherwise.
func Triage(c Config, s Scope, self string, threads []Thread) ([]Item, []Skipped, error) {
	if !c.Valid() || s == nil || len(threads) > 100 || (self != "" && !login.MatchString(self)) {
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
		case !c.OwnThread(self, t):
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
