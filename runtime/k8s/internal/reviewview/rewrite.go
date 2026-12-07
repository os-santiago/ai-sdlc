package reviewview

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/secretscan"
)

// compressedMarker is the marker the pinned SCC writes in a tool result it
// compresses (sc-agent-cli src/core/agent/message-history.ts
// compressToolResult: results over 10 KiB keep a 5000-character head and a
// 3000-character tail around it).
var compressedMarker = regexp.MustCompile(`\n\n\[\.\.\. Tool output compressed: [0-9]+ chars → 8000 chars to prevent memory saturation \.\.\.\]\n\n`)

// viewPrefix starts every rewritten read result.
const viewPrefix = "[ai-sdlc: "

// Rewrite returns the review chat request with each compressed whole-file
// read_file result of a file the candidate changed replaced by its
// changed-region-first view (View). A result qualifies when its tool call
// (matched by tool_call_id in an earlier assistant message) is read_file
// with a path in c and neither offset nor limit, and its content is a
// string with exactly one SCC compression marker. A request with nothing to
// rewrite is returned unchanged (the same bytes); a rewritten one keeps every
// other JSON value, re-serialized (key order and whitespace may differ), and
// is never larger. It reports how many
// results it rewrote. A request it cannot read is returned unchanged; the
// broker's own checks decide about it.
func (c Changes) Rewrite(raw []byte) ([]byte, int) {
	if len(c.Files) == 0 || !bytes.Contains(raw, []byte(`Tool output compressed`)) {
		return raw, 0
	}
	var fields map[string]json.RawMessage
	if authority.DecodeStrict(raw, &fields) != nil || fields == nil {
		return raw, 0
	}
	var messages []json.RawMessage
	if authority.DecodeStrict(fields["messages"], &messages) != nil {
		return raw, 0
	}
	reads := map[string]string{}
	rewritten := 0
	for i, message := range messages {
		var m map[string]json.RawMessage
		if authority.DecodeStrict(message, &m) != nil {
			return raw, 0
		}
		var role string
		if json.Unmarshal(m["role"], &role) != nil {
			continue
		}
		switch role {
		case "assistant":
			collectReads(m["tool_calls"], reads)
		case "tool":
			var id, content string
			if json.Unmarshal(m["tool_call_id"], &id) != nil || json.Unmarshal(m["content"], &content) != nil {
				continue
			}
			name, ok := reads[id]
			if !ok {
				continue
			}
			f, ok := c.file(name)
			if !ok {
				continue
			}
			// The view is no longer than content; JSON escapes can still
			// make it longer encoded, so its limit shrinks by the excess.
			var encoded []byte
			for limit, try := len(content), 0; try < 4 && encoded == nil; try++ {
				view, ok := View(f, content, limit)
				if !ok {
					break
				}
				e, err := encodeVerbatim(view)
				if err != nil {
					break
				}
				if excess := len(e) - len(m["content"]); excess > 0 {
					limit -= excess + 16
					continue
				}
				encoded = e
			}
			if encoded == nil {
				continue
			}
			m["content"] = encoded
			replaced, err := encodeVerbatim(m)
			if err != nil {
				return raw, 0
			}
			messages[i] = replaced
			rewritten++
		}
	}
	if rewritten == 0 {
		return raw, 0
	}
	var err error
	if fields["messages"], err = encodeVerbatim(messages); err != nil {
		return raw, 0
	}
	out, err := encodeVerbatim(fields)
	if err != nil || len(out) > len(raw) {
		return raw, 0
	}
	return out, rewritten
}

// collectReads records the whole-file read_file calls of one assistant
// message's tool_calls, by call id; any other call with a recorded id
// removes it.
func collectReads(raw json.RawMessage, reads map[string]string) {
	var calls []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &calls) != nil {
		return
	}
	for _, call := range calls {
		// A later call with the same id replaces the earlier one, whatever
		// it is, so a result never takes another read's file.
		delete(reads, call.ID)
		if call.Function.Name != "read_file" || call.ID == "" {
			continue
		}
		var args map[string]json.RawMessage
		if json.Unmarshal([]byte(call.Function.Arguments), &args) != nil {
			continue
		}
		var name string
		if json.Unmarshal(args["path"], &name) != nil || name == "" {
			continue
		}
		if _, ok := args["offset"]; ok {
			continue
		}
		if _, ok := args["limit"]; ok {
			continue
		}
		reads[call.ID] = name
	}
}

// View returns the changed-region-first view of a compressed read result of
// f: a header that says the hunks are the candidate's changes, the changed
// hunks (MaxHunkBytes at most, the rest named by line range), then the
// compressed result with its head shortened so that the view is no longer
// than limit bytes (at most len(content)). It reports false when content is
// not one SCC-compressed result, or already a view, or when the shortened
// result would not fit.
func View(f File, content string, limit int) (string, bool) {
	if strings.HasPrefix(content, viewPrefix) {
		return "", false
	}
	marks := compressedMarker.FindAllStringIndex(content, -1)
	if len(marks) != 1 || len(f.Hunks) == 0 {
		return "", false
	}
	head, rest := content[:marks[0][0]], content[marks[0][0]:]
	budget := min(MaxHunkBytes, len(content)/2)
	section := hunkSection(f, budget)
	const shortened = "\n[ai-sdlc: the head of the compressed output below is shortened to make room for the changes above.]"
	prefix := fmt.Sprintf("%s%s is larger than the read output limit, so this read was compressed. The candidate changed this file: its changed hunks, from the verified candidate diff, come first, numbered by candidate line (\"+\" added, \"-\" removed, \" \" unchanged context). Read any other part with read_file offset and limit.]\n", viewPrefix, f.Path) +
		section +
		"[ai-sdlc: end of the candidate's changes. The compressed read_file output follows.]\n"
	room := min(limit, len(content)) - len(prefix) - len(rest)
	if room < 0 {
		return "", false
	}
	if len(head) > room {
		room -= len(shortened)
		if room < 0 {
			return "", false
		}
		cut := head[:room]
		if n := strings.LastIndexByte(cut, '\n'); n >= 0 {
			cut = cut[:n]
		}
		for !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
		head = cut + shortened
	}
	return prefix + head + rest, true
}

// hunkSection renders f's hunks within budget bytes. Hunks are shown whole
// and in order; those that do not fit are named by their candidate line
// ranges so the review can read them.
func hunkSection(f File, budget int) string {
	var b strings.Builder
	var left []string
	for i, h := range f.Hunks {
		text := renderHunk(h)
		if len(left) == 0 && b.Len()+len(text) <= budget-200 {
			b.WriteString(text)
			continue
		}
		if len(left) < 10 {
			first, last := h.NewRange()
			left = append(left, fmt.Sprintf("%d-%d", first, last))
		} else if len(left) == 10 {
			left = append(left, fmt.Sprintf("and %d more", len(f.Hunks)-i))
		}
	}
	if len(left) > 0 {
		fmt.Fprintf(&b, "[ai-sdlc: more changed hunks do not fit this view; read them at candidate lines %s.]\n", strings.Join(left, ", "))
	}
	return b.String()
}

// renderHunk writes one hunk, numbered by candidate line. Each line is
// redacted (secretscan.Redact, as diagnostics are) and cut to maxLineBytes.
func renderHunk(h candidate.Hunk) string {
	var b strings.Builder
	first, last := h.NewRange()
	fmt.Fprintf(&b, "@@ candidate lines %d-%d @@\n", first, last)
	for _, line := range h.Lines {
		text := secretscan.Redact(line.Text)
		if len(text) > maxLineBytes {
			text = text[:maxLineBytes]
			for !utf8.ValidString(text) {
				text = text[:len(text)-1]
			}
			text += " [...]"
		}
		if line.Kind == '-' {
			fmt.Fprintf(&b, "-      | %s\n", text)
		} else {
			fmt.Fprintf(&b, "%c%6d| %s\n", line.Kind, line.New, text)
		}
	}
	return b.String()
}

// encodeVerbatim is json.Marshal without HTML escaping.
func encodeVerbatim(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}
