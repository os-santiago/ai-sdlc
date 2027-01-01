package externalreview

import (
	"bytes"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// EncodeItems is the journal serialization of a round's sanitized items:
// exactly the bytes FeedbackDigest binds.
func EncodeItems(items []Item) ([]byte, error) { return encode(items) }

// DecodeItems reads a round's journaled items. It accepts only the canonical
// encoding EncodeItems writes, so the bytes, the digest and the items agree.
func DecodeItems(raw []byte) ([]Item, error) {
	var items []Item
	if authority.DecodeStrict(raw, &items) != nil {
		return nil, ErrFeedback
	}
	canonical, e := encode(items)
	if e != nil || !bytes.Equal(canonical, raw) {
		return nil, ErrFeedback
	}
	return items, nil
}
