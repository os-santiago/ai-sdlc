package publication

import (
	"errors"
	"testing"
)

// StopError carries only the classes Writer returns; any other text is a
// plain ErrPublication with no class.
func TestStopErrorAcceptsOnlyWriterClasses(t *testing.T) {
	for _, class := range []string{StopTransport, StopResponse, StopMismatch, StopFence, "status-invalid", "status-422", "status-5xx", "status-1xx"} {
		e := StopError(class)
		if StopClass(e) != class || !errors.Is(e, ErrPublication) {
			t.Fatal("writer class", class, e)
		}
	}
	for _, class := range []string{"", "status-", "status-418", "status-+422", "status-0422", "status-600", "status-4xx5", "transport ", "body: secret"} {
		e := StopError(class)
		if StopClass(e) != "" || !errors.Is(e, ErrPublication) {
			t.Fatal("unbounded class", class, StopClass(e))
		}
	}
}
