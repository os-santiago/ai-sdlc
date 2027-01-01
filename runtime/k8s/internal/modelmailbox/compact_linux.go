package modelmailbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// MaxClientRequestBytes is the largest chat request the mailbox reads from
// the coding agent. The agent resends its whole conversation on every call,
// so a long generation (for example a review repair that read many files)
// can grow past MaxRequestBytes; the mailbox compacts such a request
// (CompactRequest) instead of refusing it, and refuses only what it cannot
// compact or what exceeds this bound.
const MaxClientRequestBytes = 1024 * 1024

// CompactHeadroomBytes is kept free below MaxRequestBytes in a compacted or
// near-limit request: the review broker appends one fixed note to a final
// turn and another to a format re-ask (under 1 KiB together), and the sent
// request must still fit one call.
const CompactHeadroomBytes = 2 * 1024

// CompactTargetBytes is the size CompactRequest brings a request down to.
const CompactTargetBytes = MaxRequestBytes - CompactHeadroomBytes

// ErrRequestTooLarge refuses a request that stays over CompactTargetBytes
// after every earlier tool result is compacted, or that is larger than
// MaxClientRequestBytes. The same request is refused every time.
var ErrRequestTooLarge = errors.New("model request too large")

// compactedToolResult is the text that replaces an earlier tool result. It
// names only sizes, never the removed content, and tells the model how to
// recover what it needs.
func compactedToolResult(size int) string {
	return fmt.Sprintf("[ai-sdlc: this earlier tool result (%d bytes) was removed to keep the model request under %d bytes. Call the tool again, for a smaller part, if you still need it.]", size, CompactTargetBytes)
}

// CompactRequest returns a chat request of at most CompactTargetBytes. A
// request already within it is returned unchanged (the same bytes). Otherwise
// the content of tool result messages (role "tool") is replaced by a fixed
// marker (compactedToolResult), oldest first, until the request fits: the
// system and user prompts (task, review findings, context), the assistant
// turns and their tool calls, every tool_call_id, the message count and
// order, and every other member keep their bytes, so the conversation stays
// well formed. The result is deterministic: the same request always compacts
// to the same bytes. It reports how many results it compacted, and refuses
// with ErrRequestTooLarge a request that does not fit even with every tool
// result compacted, as it does an oversized body that is not a chat request
// with messages: neither can ever fit.
func CompactRequest(raw []byte) ([]byte, int, error) {
	if len(raw) > MaxClientRequestBytes {
		return nil, 0, ErrRequestTooLarge
	}
	if len(raw) <= CompactTargetBytes {
		return raw, 0, nil
	}
	keys, values, err := orderedFields(raw)
	if err != nil {
		return nil, 0, ErrRequestTooLarge
	}
	index := -1
	for i, key := range keys {
		if key == "messages" {
			index = i
		}
	}
	var messages []json.RawMessage
	if index < 0 || json.Unmarshal(values[index], &messages) != nil || len(messages) == 0 {
		return nil, 0, ErrRequestTooLarge
	}
	size, compacted := len(raw), 0
	for i := 0; i < len(messages) && size > CompactTargetBytes; i++ {
		replaced, ok := compactToolMessage(messages[i])
		if !ok {
			continue
		}
		// The rebuilt request shrinks by at least this difference (it also
		// drops insignificant whitespace); the final size is checked below.
		size -= len(messages[i]) - len(replaced)
		messages[i] = replaced
		compacted++
	}
	if compacted == 0 {
		return nil, 0, ErrRequestTooLarge
	}
	joined := make([][]byte, len(messages))
	for i, message := range messages {
		joined[i] = message
	}
	values[index] = append(append([]byte("["), bytes.Join(joined, []byte(","))...), ']')
	compactedRaw := encodeOrdered(keys, values)
	if len(compactedRaw) > CompactTargetBytes {
		return nil, compacted, ErrRequestTooLarge
	}
	return compactedRaw, compacted, nil
}

// compactToolMessage replaces the content of one tool result message with the
// marker, keeping every other member's bytes and order. It reports false for
// any other message, an unreadable one, or one the marker would not shrink.
func compactToolMessage(message json.RawMessage) (json.RawMessage, bool) {
	keys, values, err := orderedFields(message)
	if err != nil {
		return nil, false
	}
	content := -1
	var role string
	for i, key := range keys {
		switch key {
		case "role":
			if json.Unmarshal(values[i], &role) != nil {
				return nil, false
			}
		case "content":
			content = i
		}
	}
	if role != "tool" || content < 0 {
		return nil, false
	}
	marker, _ := json.Marshal(compactedToolResult(len(values[content])))
	if len(marker) >= len(values[content]) {
		return nil, false
	}
	values[content] = marker
	return encodeOrdered(keys, values), true
}

// encodeOrdered writes a JSON object from orderedFields' keys and values,
// keeping their order and the values' bytes.
func encodeOrdered(keys []string, values []json.RawMessage) []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		encoded, _ := json.Marshal(key)
		b.Write(encoded)
		b.WriteByte(':')
		b.Write(values[i])
	}
	b.WriteByte('}')
	return b.Bytes()
}
