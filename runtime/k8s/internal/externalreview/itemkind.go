package externalreview

import "regexp"

// Item kind discriminator (issue #964, stage 2). One repair round's items
// are exactly one kind:
//   - review items: the thread field is the forge's review thread ID
//     (threadID, "PRRT_…"), produced by Triage;
//   - check items: the thread field is a CI-failure evidence item ID
//     ("CHECK_" + 24 lowercase hex, cifailure.ItemID), produced by
//     cifailure.Items.
//
// Check items are never review threads: they are not replied to, resolved
// or owned as threads (the replies journal and its column constraint stay
// PRRT_ only). Everything else — the lineage, derivation command, fences,
// declaration, per-item review and republication — is shared, so the shape
// checks below admit either kind and a round's items must be one kind.

// checkItemID is the check-failure evidence item ID shape
// (cifailure.ValidItemID; the packages cannot import each other).
var checkItemID = regexp.MustCompile(`^CHECK_[a-f0-9]{24}$`)

// itemID reports whether s is a well-formed item thread field of either
// kind.
func itemID(s string) bool {
	return threadID.MatchString(s) || checkItemID.MatchString(s)
}

// ItemsKind names the kind of a set of round items: "check" when every
// item's thread field is a check-failure item ID, "review" when every one
// is a forge review thread ID. It is "" for an empty or mixed set and for
// any other thread field: a round's items are always exactly one kind.
func ItemsKind(items []Item) string {
	kind := ""
	for _, it := range items {
		k := ""
		switch {
		case threadID.MatchString(it.Thread):
			k = "review"
		case checkItemID.MatchString(it.Thread):
			k = "check"
		}
		if k == "" || (kind != "" && kind != k) {
			return ""
		}
		kind = k
	}
	return kind
}
