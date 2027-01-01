package modelmailbox

import "errors"

// MaxRequestMessages is the most messages one chat request may carry.
const MaxRequestMessages = 256

// Envelope and request refusal rules (issue #1842). Each names, from a closed
// list, the first rule an envelope or its request payload broke, in the order
// Decode, Envelope.Validate and ValidateRequest (or ValidateToolRequest) check
// them. They label read and refusal diagnostics only and carry no payload,
// model, digest or identity value. Every refusal these functions return names
// one of them; RefusalRule reads it.
const (
	// RuleSize: the envelope is larger than its decode bound.
	RuleSize = "size"
	// RuleFields: the envelope is not one JSON object with exactly the nine
	// envelope members, each present once and not null.
	RuleFields = "fields"
	// RuleEncoding: a member has the wrong JSON type or the payload is not
	// valid base64.
	RuleEncoding = "encoding"
	// RuleVersion: the protocol version or the envelope kind differs.
	RuleVersion = "version"
	// RuleIdentity: the envelope names another attempt or pod, or the reader's
	// own identity is invalid.
	RuleIdentity = "identity"
	// RuleSequence: the sequence is zero or past the call (or tool call) cap.
	RuleSequence = "sequence"
	// RuleExpired: the envelope's window (ExpiresAt) passed on the validating
	// clock.
	RuleExpired = "expired"
	// RuleDigest: requestSHA256 is malformed or does not bind the payload.
	RuleDigest = "digest"
	// RuleStatus: a request carries a status, or a response an unsupported one.
	RuleStatus = "status"
	// RuleResponse: a response payload is empty, too large or not JSON.
	RuleResponse = "response"
	// RuleRequestSize: the request payload is empty or over its byte cap.
	RuleRequestSize = "request-size"
	// RuleRequestShape: the request payload is not exactly one JSON object
	// with unique members.
	RuleRequestShape = "request-shape"
	// RuleField: the request has a member outside the allowlist.
	RuleField = "field"
	// RuleModel: the chat request's model is missing, not a string or too long.
	RuleModel = "model"
	// RuleMessages: the chat request's messages are missing, not an array, or
	// fewer than 1 or more than MaxRequestMessages.
	RuleMessages = "messages"
	// RuleStream: the chat request asks for streaming.
	RuleStream = "stream"
	// RuleTool: a tool request's tool or target is missing or too long.
	RuleTool = "tool"
)

// Rules lists every refusal rule, in check order.
var Rules = []string{RuleSize, RuleFields, RuleEncoding, RuleVersion, RuleIdentity, RuleSequence, RuleExpired, RuleDigest, RuleStatus,
	RuleResponse, RuleRequestSize, RuleRequestShape, RuleField, RuleModel, RuleMessages, RuleStream, RuleTool}

// refusal is an envelope or request refusal naming its rule. Its text is
// fixed per rule; it never holds the refused bytes.
type refusal struct{ rule string }

func (r refusal) Error() string { return "mailbox refused: " + r.rule }

func refused(rule string) error { return refusal{rule} }

// RefusalRule returns the rule a Decode, Validate, ValidateRequest or
// ValidateToolRequest refusal names, or "" for any other error.
func RefusalRule(err error) string {
	var r refusal
	if errors.As(err, &r) {
		return r.rule
	}
	return ""
}
