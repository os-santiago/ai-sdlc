package podtransport

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// createRefusal is a create that provably created nothing: the API server
// answered the POST with a definitive refusal (a quota, RBAC or admission
// denial, or an invalid object), or the transport never sent the POST. The
// API server persists an object only after authorization, admission and
// quota accept it, so such an answer proves no object exists under the
// planned name. A ledger may record the effect as not sent instead of
// leaving it uncertain (issue #1186). Timeouts, 5xx and 409 never count.
type createRefusal struct {
	reason string
	cause  error
}

func (e createRefusal) Error() string { return "create refused: " + e.reason }
func (e createRefusal) Unwrap() error { return e.cause }

// createRefusalReasons are the bounded refusal reasons, safe for logs and
// stage names.
var createRefusalReasons = map[string]bool{
	"quota": true, "forbidden": true, "invalid": true, "not-found": true,
	"isolation": true, "config-unverified": true,
}

// CreateRefusal reports whether err is a create that provably created
// nothing, with its bounded reason (for example quota).
func CreateRefusal(err error) (string, bool) {
	var refused createRefusal
	if errors.As(err, &refused) && createRefusalReasons[refused.reason] {
		return refused.reason, true
	}
	return "", false
}

// KnownCreateRefusal reports whether reason is a bounded refusal reason.
func KnownCreateRefusal(reason string) bool { return createRefusalReasons[reason] }

// refusedCreate classifies a create's answer: nil unless the status is a
// definitive refusal. Only the Status reason and a fixed quota marker are
// read from the body; no API text leaves this function.
func refusedCreate(status int, body []byte) error {
	switch status {
	case http.StatusForbidden:
		var s struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(body, &s) == nil && strings.Contains(s.Message, "exceeded quota") {
			return createRefusal{reason: "quota", cause: ErrPermission}
		}
		return createRefusal{reason: "forbidden", cause: ErrPermission}
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return createRefusal{reason: "invalid", cause: ErrTransport}
	case http.StatusNotFound:
		return createRefusal{reason: "not-found", cause: ErrTransport}
	}
	return nil
}
