package sourcefetch

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

// Unavailable names exactly the forge availability failures (rate limits and
// 5xx answers), which say nothing about the pinned source; every other
// failure, including a 404 for a commit that is gone, is not one (#982).
func TestUnavailableClassifiesForgeAvailability(t *testing.T) {
	answer := func(status int, header map[string]string) error {
		r := &http.Response{StatusCode: status, Header: make(http.Header)}
		for k, v := range header {
			r.Header.Set(k, v)
		}
		return httpSourceError(r)
	}
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"429":                    {answer(429, nil), true},
		"403 primary rate limit": {answer(403, map[string]string{"X-RateLimit-Remaining": "0"}), true},
		"403 retry-after":        {answer(403, map[string]string{"Retry-After": "30"}), true},
		"500":                    {answer(500, nil), true},
		"502":                    {answer(502, nil), true},
		"503":                    {answer(503, nil), true},
		"wrapped 503":            {fmt.Errorf("fetch: %w", answer(503, nil)), true},
		"404":                    {answer(404, nil), false},
		"403 refused":            {answer(403, nil), false},
		"network":                {errNetwork, false},
		"contract":               {ErrSource, false},
		"credential rejected":    {errCredentialRejected, false},
		"other":                  {errors.New("x"), false},
		"nil":                    {nil, false},
	} {
		if got := Unavailable(c.err); got != c.want {
			t.Errorf("%s: Unavailable = %v, want %v", name, got, c.want)
		}
	}
}
