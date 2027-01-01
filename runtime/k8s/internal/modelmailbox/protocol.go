// Package modelmailbox transports untrusted model data without granting network
// or credential access to an executor. It does not authorize provider calls.
package modelmailbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"
)

const (
	Version          = "ai-sdlc.model-mailbox/v1"
	MaxRequestBytes  = 128 * 1024
	MaxResponseBytes = 256 * 1024
	MaxEnvelopeBytes = MaxResponseBytes*4/3 + 4096
	// MaxRequests is the most model calls one generation allocation may make
	// (#968, raised to 64 by #1003): the work item cap, split between a first
	// attempt and its repair reserve. Every call's request and reserved response stay within
	// MaxRequestBytes and MaxResponseBytes, so the allocation's byte bounds
	// below are exactly MaxRequests calls' worth and never bind first.
	MaxRequests = 64
	// MaxAllocationInputBytes and MaxAllocationOutputBytes bound one
	// allocation's cumulative request and reserved response bytes (8 MiB and
	// 16 MiB; migration 0060_model_call_cap_64.sql).
	MaxAllocationInputBytes  = MaxRequests * MaxRequestBytes
	MaxAllocationOutputBytes = MaxRequests * MaxResponseBytes
	// Generator tool calls (Tekton catalog runs on the candidate tree): the
	// request carries the candidate diff, the response a bounded summary.
	MaxToolRequestBytes  = 800 * 1024
	MaxToolResponseBytes = 16 * 1024
	MaxToolEnvelopeBytes = MaxToolRequestBytes*4/3 + 4096
	MaxToolCalls         = 16
)

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,127}$`)
var uidPattern = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

type Identity struct{ Attempt, PodUID string }

func (id Identity) Validate() error {
	if !idPattern.MatchString(id.Attempt) || !uidPattern.MatchString(id.PodUID) {
		return errors.New("invalid mailbox identity")
	}
	return nil
}

// Payload is base64 in JSON so its exact bytes survive envelope serialization.
// RequestSHA256 binds the request bytes for both request and response envelopes.
type Envelope struct {
	Version       string `json:"version"`
	Kind          string `json:"kind"`
	Attempt       string `json:"attempt"`
	PodUID        string `json:"podUID"`
	Sequence      uint64 `json:"sequence"`
	RequestSHA256 string `json:"requestSHA256"`
	Status        int    `json:"status"`
	ExpiresAt     int64  `json:"expiresAt"`
	Payload       []byte `json:"payload"`
}

func Digest(body []byte) string { sum := sha256.Sum256(body); return hex.EncodeToString(sum[:]) }

// truncatedTurn is the fixed completion the broker hands the engine, in place
// of a model answer the upstream cut at its token limit (issue #1846): an
// empty assistant message whose finish_reason names the cut ("length", the
// OpenAI-compatible name), with no content and no tool call, so no partial
// answer (half of a write_file argument) ever reaches the engine. The model
// gateway composes every answer it forwards itself (its own id and creation
// time), so no forwarded answer has these bytes: the ledger counts a
// generation's truncated turns by their digest (TruncatedTurnDigest).
const truncatedTurn = `{"id":"ai-sdlc-answer-truncated","object":"chat.completion","model":"ai-sdlc","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"length"}]}`

// TruncatedTurn returns a fresh copy of the truncated turn's bytes.
func TruncatedTurn() []byte { return []byte(truncatedTurn) }

// TruncatedTurnDigest is Digest(TruncatedTurn()).
var TruncatedTurnDigest = Digest([]byte(truncatedTurn))

func (e Envelope) Validate(id Identity, kind string) error {
	switch {
	case e.Version != Version || e.Kind != kind:
		return refused(RuleVersion)
	case id.Validate() != nil || e.Attempt != id.Attempt || e.PodUID != id.PodUID:
		return refused(RuleIdentity)
	case e.Sequence == 0 || e.Sequence > MaxRequests:
		return refused(RuleSequence)
	case e.ExpiresAt <= time.Now().UnixMilli():
		return refused(RuleExpired)
	}
	digest, err := hex.DecodeString(e.RequestSHA256)
	if err != nil || len(digest) != 32 || hex.EncodeToString(digest) != e.RequestSHA256 {
		return refused(RuleDigest)
	}
	if kind == "request" {
		if e.Status != 0 {
			return refused(RuleStatus)
		}
		if Digest(e.Payload) != e.RequestSHA256 {
			return refused(RuleDigest)
		}
		return ValidateRequest(e.Payload)
	} else if kind == "response" {
		if len(e.Payload) == 0 || len(e.Payload) > MaxResponseBytes || !json.Valid(e.Payload) {
			return refused(RuleResponse)
		}
		switch e.Status {
		case 200, 400, 401, 403, 429, 500, 502, 503, 504:
		default:
			return refused(RuleStatus)
		}
	} else if kind == "tool-request" {
		if e.Sequence > MaxToolCalls {
			return refused(RuleSequence)
		}
		if e.Status != 0 {
			return refused(RuleStatus)
		}
		if Digest(e.Payload) != e.RequestSHA256 {
			return refused(RuleDigest)
		}
		return ValidateToolRequest(e.Payload)
	} else if kind == "tool-response" {
		if e.Sequence > MaxToolCalls {
			return refused(RuleSequence)
		}
		if len(e.Payload) == 0 || len(e.Payload) > MaxToolResponseBytes || !json.Valid(e.Payload) {
			return refused(RuleResponse)
		}
		switch e.Status {
		case 200, 400, 403, 429, 500, 504:
		default:
			return refused(RuleStatus)
		}
	} else {
		return refused(RuleVersion)
	}
	return nil
}

// ValidateToolRequest checks the shape of a generator tool call: an object
// with only tool, target, packages and diff. The controller authorizes it
// against the manifest; the mailbox only bounds and transports it.
func ValidateToolRequest(raw []byte) error {
	if len(raw) == 0 || len(raw) > MaxToolRequestBytes {
		return refused(RuleRequestSize)
	}
	fields, err := objectFields(raw)
	if err != nil {
		return refused(RuleRequestShape)
	}
	allowed := map[string]bool{"tool": true, "target": true, "packages": true, "diff": true}
	for key := range fields {
		if !allowed[key] {
			return refused(RuleField)
		}
	}
	var tool, target string
	if json.Unmarshal(fields["tool"], &tool) != nil || len(tool) == 0 || len(tool) > 64 ||
		json.Unmarshal(fields["target"], &target) != nil || len(target) == 0 || len(target) > 256 {
		return refused(RuleTool)
	}
	return nil
}

// Decode rejects duplicate, case-variant, unknown and missing envelope fields.
func Decode(raw []byte) (Envelope, error) { return DecodeWithin(raw, MaxEnvelopeBytes) }

// DecodeWithin is Decode with an explicit size bound (tool requests are larger).
func DecodeWithin(raw []byte, limit int) (Envelope, error) {
	var e Envelope
	if len(raw) > limit {
		return e, refused(RuleSize)
	}
	fields, err := objectFields(raw)
	if err != nil || len(fields) != 9 {
		return e, refused(RuleFields)
	}
	for _, key := range []string{"version", "kind", "attempt", "podUID", "sequence", "requestSHA256", "status", "payload", "expiresAt"} {
		if value, ok := fields[key]; !ok || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return e, refused(RuleFields)
		}
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return e, refused(RuleEncoding)
	}
	return e, nil
}

func ValidateRequest(raw []byte) error {
	if len(raw) == 0 || len(raw) > MaxRequestBytes {
		return refused(RuleRequestSize)
	}
	fields, err := objectFields(raw)
	if err != nil {
		return refused(RuleRequestShape)
	}
	allowed := map[string]bool{"model": true, "messages": true, "temperature": true, "stream": true, "tools": true, "max_tokens": true, "tool_choice": true}
	for key := range fields {
		if !allowed[key] {
			return refused(RuleField)
		}
	}
	var model string
	if json.Unmarshal(fields["model"], &model) != nil || len(model) == 0 || len(model) > 128 {
		return refused(RuleModel)
	}
	var messages []json.RawMessage
	if json.Unmarshal(fields["messages"], &messages) != nil || len(messages) == 0 || len(messages) > MaxRequestMessages {
		return refused(RuleMessages)
	}
	if value, ok := fields["stream"]; ok && !bytes.Equal(bytes.TrimSpace(value), []byte("false")) {
		return refused(RuleStream)
	}
	return nil
}

func objectFields(raw []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errors.New("expected JSON object")
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		token, err = d.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, errors.New("invalid JSON key")
		}
		if _, exists := fields[key]; exists {
			return nil, errors.New("duplicate JSON key")
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		fields[key] = value
	}
	if token, err = d.Token(); err != nil || token != json.Delim('}') {
		return nil, errors.New("invalid JSON object")
	}
	if _, err = d.Token(); err != io.EOF {
		return nil, errors.New("expected one JSON object")
	}
	return fields, nil
}
