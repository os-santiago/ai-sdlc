package externalreview

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Per-item addressing: the generator declares which round items it
// addressed, the independent review judges each declared item, and only an
// item both declared and approved is answered as addressed and resolved.
// Item IDs are the items' thread IDs: opaque values the controller validates
// against the round, never text it interprets. No declared or judged ID ever
// reaches a reply; replies stay fixed templates.

// DeclarationPath is the workspace file in which an external review repair's
// generator declares the round items it addressed. Capture takes it out of
// the exported workspace before anything else reads the export, so it never
// enters the candidate, its tree, verification or the pushed commit.
const DeclarationPath = ".ai-sdlc-addressed.json"

// MaxDeclarationBytes bounds the declaration file. MaxThreadsLimit IDs of at
// most 101 bytes each fit with room to spare.
const MaxDeclarationBytes = 2048

// ErrDeclaration refuses a declaration or a per-item review result.
var ErrDeclaration = errors.New("external review item declaration refused")

// Addressed returns ids in round order after checking that each is the
// thread ID of an item of the round, at most once. It refuses an unknown,
// malformed or repeated ID, more IDs than items, and a round whose items
// repeat a thread.
func Addressed(ids []string, items []Item) ([]string, error) {
	if ids == nil || len(ids) > len(items) || len(items) > MaxThreadsLimit {
		return nil, ErrDeclaration
	}
	index := map[string]int{}
	for i, it := range items {
		if !itemID(it.Thread) {
			return nil, ErrDeclaration
		}
		if _, dup := index[it.Thread]; dup {
			return nil, ErrDeclaration
		}
		index[it.Thread] = i
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if _, ok := index[id]; !ok || seen[id] {
			return nil, ErrDeclaration
		}
		seen[id] = true
	}
	out := make([]string, 0, len(ids))
	for _, it := range items {
		if seen[it.Thread] {
			out = append(out, it.Thread)
		}
	}
	return out, nil
}

// ParseDeclaration reads the generator's declaration file: exactly
// {"addressed":[...]} with the thread IDs of the items it addressed, valid
// UTF-8 of at most MaxDeclarationBytes, no other or repeated key. It returns
// the IDs in round order (Addressed).
func ParseDeclaration(raw []byte, items []Item) ([]string, error) {
	if len(raw) == 0 || len(raw) > MaxDeclarationBytes || !utf8.Valid(raw) {
		return nil, ErrDeclaration
	}
	// Exactly one key, matched exactly (encoding/json alone would also take
	// "Addressed").
	var fields map[string]json.RawMessage
	var ids []string
	if authority.DecodeStrict(raw, &fields) != nil || len(fields) != 1 || fields["addressed"] == nil || authority.DecodeStrict(fields["addressed"], &ids) != nil || ids == nil {
		return nil, ErrDeclaration
	}
	return Addressed(ids, items)
}

// TakeDeclaration removes the declaration file from a repair's exported
// workspace and returns the workspace without it and the declared IDs (none
// when the generator wrote no file). A start tree that already holds the path
// is refused: the repair could then not declare without changing a
// repository file. result is not modified.
func TakeDeclaration(start, result workspacebundle.Bundle, items []Item) (workspacebundle.Bundle, []string, error) {
	if slices.ContainsFunc(start.Files, func(f workspacebundle.File) bool { return f.Path == DeclarationPath }) {
		return workspacebundle.Bundle{}, nil, ErrDeclaration
	}
	i := slices.IndexFunc(result.Files, func(f workspacebundle.File) bool { return f.Path == DeclarationPath })
	if i < 0 {
		ids, e := Addressed([]string{}, items)
		return result, ids, e
	}
	ids, e := ParseDeclaration(result.Files[i].Data, items)
	if e != nil {
		return workspacebundle.Bundle{}, nil, e
	}
	stripped := result
	stripped.Files = slices.Delete(slices.Clone(result.Files), i, i+1)
	return stripped, ids, nil
}

// EncodeAddressed is the one serialization of declared IDs: a JSON array,
// "[]" when none. The candidate journal stores exactly these bytes.
func EncodeAddressed(ids []string) string {
	if ids == nil {
		ids = []string{}
	}
	raw, _ := json.Marshal(ids)
	return string(raw)
}

// DecodeAddressed reads journaled declared IDs. It accepts only the canonical
// encoding of IDs valid for items, in round order.
func DecodeAddressed(raw string, items []Item) ([]string, error) {
	var ids []string
	if len(raw) > MaxDeclarationBytes || authority.DecodeStrict([]byte(raw), &ids) != nil {
		return nil, ErrDeclaration
	}
	canonical, e := Addressed(ids, items)
	if e != nil || EncodeAddressed(canonical) != raw {
		return nil, ErrDeclaration
	}
	return canonical, nil
}

// ReviewItems is the independent review's view of an external review repair
// candidate: the round's sanitized items and the IDs its generator declared.
// It is review assignment context (executor.Assignment.ExternalReviewItems),
// bound by the assignment digest.
type ReviewItems struct {
	Items     []Item   `json:"items"`
	Addressed []string `json:"addressed"`
}

// Valid reports whether the items can be fenced and the declared IDs are
// canonical for them.
func (r ReviewItems) Valid() bool {
	if _, e := encode(r.Items); e != nil {
		return false
	}
	ids, e := Addressed(r.Addressed, r.Items)
	return e == nil && slices.Equal(ids, r.Addressed)
}

// ItemVerdict values a reviewer writes for each declared item.
const (
	ItemAddressed    = "addressed"
	ItemNotAddressed = "not_addressed"
)

var (
	// A verdict line names an item of either kind: a review thread ID or a
	// check-failure item ID (itemkind.go).
	itemLine   = regexp.MustCompile(`^ITEM (PRRT_[A-Za-z0-9_-]{1,96}|CHECK_[a-f0-9]{24}): (addressed|not_addressed)$`)
	itemMarker = regexp.MustCompile(`(?i)^\s*item\s+(prrt_|check_)`)
)

// ParseItemVerdicts reads the per-item verdicts from a reviewer's final
// message. Outside fenced code blocks, every line that starts with the word
// "item" followed by a thread ID (any case, after optional white space) must
// be exactly "ITEM <id>: addressed" or "ITEM <id>: not_addressed"; there is
// exactly one such line for each declared ID and none for any other ID.
// Ordinary prose or quoted code ("item = items[0]", "Item 2 of 3") is not a
// verdict line. With nothing declared there is nothing to read. It returns
// the approved IDs in round (declared) order. The message must already be
// bound to the provider response; the caller checks that.
func ParseItemVerdicts(message string, addressed []string) ([]string, error) {
	if len(addressed) > MaxThreadsLimit || !utf8.ValidString(message) {
		return nil, ErrDeclaration
	}
	declared := map[string]bool{}
	for _, id := range addressed {
		if !itemID(id) || declared[id] {
			return nil, ErrDeclaration
		}
		declared[id] = true
	}
	if len(addressed) == 0 {
		return []string{}, nil
	}
	verdicts := map[string]string{}
	fenced := false
	for _, line := range strings.Split(message, "\n") {
		// The verdict parser already requires balanced whole-line fences.
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fenced = !fenced
			continue
		}
		if fenced || !itemMarker.MatchString(line) {
			continue
		}
		m := itemLine.FindStringSubmatch(line)
		if m == nil || !declared[m[1]] {
			return nil, ErrDeclaration
		}
		if _, dup := verdicts[m[1]]; dup {
			return nil, ErrDeclaration
		}
		verdicts[m[1]] = m[2]
	}
	if len(verdicts) != len(addressed) {
		return nil, ErrDeclaration
	}
	approved := []string{}
	for _, id := range addressed {
		if verdicts[id] == ItemAddressed {
			approved = append(approved, id)
		}
	}
	return approved, nil
}

// ItemReview is the per-item section of an independent review proof of an
// external review repair candidate (reviewflow.Proof.ExternalReview): the
// round's items (FeedbackSHA256), the IDs the generator declared, and the
// declared IDs the review approved, each in round order. The proof binds it
// with the assignment digest (items and declaration) and the model evidence
// digest (the provider's final message, from which Approved was read).
type ItemReview struct {
	FeedbackSHA256 string   `json:"feedbackSHA256"`
	Addressed      []string `json:"addressed"`
	Approved       []string `json:"approved"`
}

// Shape checks what a reader without the items can: a digest, valid unique
// declared IDs within the round bound, and approved IDs that are a
// subsequence of the declared ones.
func (r ItemReview) Shape() bool {
	if !sha256Hex.MatchString(r.FeedbackSHA256) || r.Addressed == nil || r.Approved == nil || len(r.Addressed) > MaxThreadsLimit {
		return false
	}
	seen := map[string]bool{}
	for _, id := range r.Addressed {
		if !itemID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	next := 0
	for _, id := range r.Approved {
		for next < len(r.Addressed) && r.Addressed[next] != id {
			next++
		}
		if next == len(r.Addressed) {
			return false
		}
		next++
	}
	return true
}

// Binds reports whether r is a well-formed review of exactly items: their
// digest, and declared IDs canonical for them.
func (r ItemReview) Binds(items []Item) bool {
	digest, e := FeedbackDigest(items)
	if e != nil || !r.Shape() || digest != r.FeedbackSHA256 {
		return false
	}
	ids, e := Addressed(r.Addressed, items)
	return e == nil && slices.Equal(ids, r.Addressed)
}

// ApprovedSet returns the approved IDs of a review that Binds items.
func (r ItemReview) ApprovedSet(items []Item) (map[string]bool, error) {
	if !r.Binds(items) {
		return nil, ErrDeclaration
	}
	set := map[string]bool{}
	for _, id := range r.Approved {
		set[id] = true
	}
	return set, nil
}
