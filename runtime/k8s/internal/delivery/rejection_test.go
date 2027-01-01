package delivery

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
)

func TestReceiverOperationLabelsAreTheAuthorityCatalog(t *testing.T) {
	got, want := slices.Clone(metrics.ReceiverOperations), authority.OperationNames()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("metric operations %v differ from the authority catalog %v", got, want)
	}
}

// The outbox keeps the receiver's closed code, so an exhausted row names the
// refusal; any other answer stays the bare class and no response text is kept.
func TestRelayRecordsOnlyClosedReceiverCodes(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":"runtime_in_maintenance","delivery":"disabled"}`: "receiver_rejected:runtime_in_maintenance",
		`{"error":"authority_denied"}`:                             "receiver_rejected:authority_denied",
		`{"error":"policy_unavailable"}`:                           "receiver_rejected:policy_unavailable",
		`{"error":"secret-token-value"}`:                           "receiver_rejected",
		`404 page not found`:                                       "receiver_rejected",
		`{"error":"` + strings.Repeat("a", 4096) + `"}`:            "receiver_rejected",
		``: "receiver_rejected",
	} {
		if got := receiverRejected(strings.NewReader(body)); got != want {
			t.Fatalf("%q recorded as %q", body, got)
		}
	}
}

// Every inbox refusal is logged and counted with the registered operation and
// a closed reason; the envelope never reaches the line.
func TestInboxRejectionIsDiagnosableWithoutRequestText(t *testing.T) {
	const series = `ai_sdlc_receiver_rejections_total{component="orchestrator",operation="repair-external-review",reason="policy-unavailable"}`
	before := counterValue(t, series)
	var out bytes.Buffer
	previous := rejectionLog
	rejectionLog = slog.New(slog.NewJSONHandler(&out, nil))
	defer func() { rejectionLog = previous }()
	in := Inbox{Target: "orchestrator"}
	handler := in.Handler(func() (authority.Policy, authority.Identity, error) {
		return authority.Policy{}, authority.Identity{}, http.ErrNoLocation
	},
		"repair-external-review", "/internal/repair-external-review", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/internal/repair-external-review", strings.NewReader(`{"secret":"secret-token-value"}`)))
	w2 := httptest.NewRecorder()
	handler.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/internal/repair-external-review?secret-token-value", nil))
	if w.Code != http.StatusServiceUnavailable || w2.Code != http.StatusNotFound || strings.Contains(out.String(), "secret-token-value") {
		t.Fatalf("unexpected refusal: %d %d %s", w.Code, w2.Code, out.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	want := []string{metrics.RejectPolicyUnavailable, metrics.RejectUnknownOperation}
	if len(lines) != len(want) {
		t.Fatalf("lines: %q", out.String())
	}
	for i, line := range lines {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) != nil || entry["msg"] != "delivery rejected" || entry["component"] != "orchestrator" ||
			entry["operation"] != "repair-external-review" || entry["reason"] != want[i] {
			t.Fatalf("line %d: %s", i, line)
		}
	}
	for _, code := range []string{"unknown_operation", "policy_unavailable", "identity_unavailable", "invalid_envelope", "authority_denied", "event_conflict", "delivery_unavailable"} {
		if !slices.Contains(metrics.ReceiverRejectionReasons, strings.ReplaceAll(code, "_", "-")) || !receiverCodes[code] {
			t.Fatal("inbox code outside the closed reasons", code)
		}
	}
	if counterValue(t, series) != before+1 {
		t.Fatal("inbox refusal not counted once")
	}
}

// counterValue reads one series from the shared registry (0 when absent), so
// assertions count increments and survive -count=N.
func counterValue(t *testing.T, series string) float64 {
	t.Helper()
	var scrape strings.Builder
	metrics.Default.Write(&scrape)
	for _, line := range strings.Split(scrape.String(), "\n") {
		if value, ok := strings.CutPrefix(line, series+" "); ok {
			v, err := strconv.ParseFloat(value, 64)
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
	}
	return 0
}
