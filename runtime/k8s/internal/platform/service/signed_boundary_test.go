package service

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
)

// The installer's feature-on render (tools/test_external_review_install.py
// keeps this fixture equal to the chart's runtime ConfigMap).
func featureOnInstall(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("testdata/external-review-install-config.json")
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]string
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	for key, value := range config {
		t.Setenv(key, value)
	}
	return config
}

// Every route the relay delivers under the installed configuration must reach
// the receiving component's handler. The external review hand-off once failed
// at this boundary: the route and grant were installed, the orchestrator
// registered its inbox, and the boundary answered 503 before the inbox ran.
func TestFeatureOnInstallRoutesPassTheRuntimeBoundary(t *testing.T) {
	config := featureOnInstall(t)
	var routes map[string]string
	if err := json.Unmarshal([]byte(config["AI_SDLC_RELAY_ROUTES"]), &routes); err != nil {
		t.Fatal(err)
	}
	if _, ok := routes["repair-external-review"]; !ok {
		t.Fatal("fixture does not enable external review repair")
	}
	enabled := bootstrap.SignedOperations()
	if len(enabled) != len(routes) {
		t.Fatalf("relay catalog %v differs from routes %v", enabled, routes)
	}
	for operation, endpoint := range routes {
		u, err := url.Parse(endpoint)
		if err != nil || u.Path != "/internal/"+operation || !slices.Contains(enabled, operation) {
			t.Fatal("route outside the signed catalog", operation)
		}
		called := false
		handler := RuntimeBoundary(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, u.Path, nil))
		if !called {
			t.Fatal("installed route closed at the runtime boundary", operation, w.Code)
		}
	}
}

// The boundary admits exactly the relay's catalog for every combination of
// capability flags: never a route the relay cannot deliver, never closing one
// it delivers.
func TestRuntimeBoundaryAdmitsExactlyTheSignedOperations(t *testing.T) {
	flags := []string{"AI_SDLC_INDEPENDENT_REVIEW", "AI_SDLC_PUBLICATION", "AI_SDLC_MERGE", "AI_SDLC_EXTERNAL_REVIEW", "AI_SDLC_BUILD", "AI_SDLC_PROVENANCE", "AI_SDLC_RELEASE"}
	operations := authority.OperationNames()
	for _, mode := range []string{"", "maintenance", "shadow", "candidate", "verification"} {
		for mask := 0; mask < 1<<len(flags); mask++ {
			t.Setenv("AI_SDLC_RUNTIME_MODE", mode)
			for i, flag := range flags {
				t.Setenv(flag, map[bool]string{true: "true", false: "false"}[mask&(1<<i) != 0])
			}
			enabled := bootstrap.SignedOperations()
			for _, operation := range operations {
				called := false
				handler := RuntimeBoundary(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/internal/"+operation, nil))
				if called != slices.Contains(enabled, operation) || (!called && w.Code != http.StatusServiceUnavailable) {
					t.Fatalf("mode %q mask %b: %s admitted=%v", mode, mask, operation, called)
				}
				for _, variant := range []string{"/internal/" + operation + "?x=1", "/internal/" + operation + "/x"} {
					called = false
					handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, variant, nil))
					if called {
						t.Fatal("variant admitted", variant)
					}
				}
				called = false
				handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPut, "/internal/"+operation, nil))
				if called {
					t.Fatal("non-POST admitted", operation)
				}
			}
		}
	}
	// Reset every flag so the closing check runs under a valid mode: only
	// merge is missing, and the rest of the catalog must still open.
	for flag, value := range map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true",
		"AI_SDLC_MERGE": "false", "AI_SDLC_EXTERNAL_REVIEW": "true", "AI_SDLC_BUILD": "false", "AI_SDLC_PROVENANCE": "false", "AI_SDLC_RELEASE": "false"} {
		t.Setenv(flag, value)
	}
	enabled := bootstrap.SignedOperations()
	if !slices.Contains(enabled, "publish-candidate") || slices.Contains(enabled, "repair-external-review") {
		t.Fatal("external review route opened without merge", enabled)
	}
}

// Expected catalogs for representative installations, written out rather
// than derived from bootstrap.SignedOperations, so a capability gate dropped
// from the shared list (for example review repair opened without independent
// review) fails here and at the boundary.
func TestSignedOperationsMatchTheReviewedInstallations(t *testing.T) {
	base := []string{"admit-issue", "plan-admission"}
	verification := append(slices.Clone(base), "execute-work", "verify-artifact")
	review := append(slices.Clone(verification), "repair-candidate", "stop-rejected-work")
	publication := append(slices.Clone(review), "publish-candidate")
	external := append(slices.Clone(publication), "repair-external-review")
	build := append(slices.Clone(publication), "build-merged")
	release := append(slices.Clone(build), "verify-built", "promote-artifact", "deploy-release", "record-deployment", "record-production")
	for _, c := range []struct {
		name  string
		flags map[string]string
		want  []string
	}{
		{"maintenance", map[string]string{"AI_SDLC_RUNTIME_MODE": "maintenance"}, nil},
		{"unset", map[string]string{}, nil},
		{"invalid mode", map[string]string{"AI_SDLC_RUNTIME_MODE": "active"}, nil},
		{"shadow", map[string]string{"AI_SDLC_RUNTIME_MODE": "shadow"}, base},
		{"candidate", map[string]string{"AI_SDLC_RUNTIME_MODE": "candidate"}, append(slices.Clone(base), "execute-work")},
		{"candidate ignores review", map[string]string{"AI_SDLC_RUNTIME_MODE": "candidate", "AI_SDLC_INDEPENDENT_REVIEW": "true"}, append(slices.Clone(base), "execute-work")},
		{"verification", map[string]string{"AI_SDLC_RUNTIME_MODE": "verification"}, verification},
		{"verification review not true", map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "false"}, verification},
		{"independent review", map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true"}, review},
		{"publication", map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true"}, publication},
		{"publication without review is an invalid mode", map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_PUBLICATION": "true"}, nil},
		{"merge", map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true", "AI_SDLC_MERGE": "true"}, publication},
		{"external review", map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true", "AI_SDLC_MERGE": "true", "AI_SDLC_EXTERNAL_REVIEW": "true"}, external},
		{"external review without merge", map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true", "AI_SDLC_EXTERNAL_REVIEW": "true"}, publication},
		{"build", map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true", "AI_SDLC_MERGE": "true", "AI_SDLC_BUILD": "true"}, build},
		{"release", map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true", "AI_SDLC_MERGE": "true", "AI_SDLC_BUILD": "true", "AI_SDLC_PROVENANCE": "true", "AI_SDLC_RELEASE": "true"}, release},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, flag := range []string{"AI_SDLC_RUNTIME_MODE", "AI_SDLC_INDEPENDENT_REVIEW", "AI_SDLC_PUBLICATION", "AI_SDLC_MERGE", "AI_SDLC_EXTERNAL_REVIEW", "AI_SDLC_BUILD", "AI_SDLC_PROVENANCE", "AI_SDLC_RELEASE"} {
				t.Setenv(flag, c.flags[flag])
			}
			got, want := slices.Clone(bootstrap.SignedOperations()), slices.Clone(c.want)
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			for _, operation := range authority.OperationNames() {
				called := false
				RuntimeBoundary(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })).
					ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/internal/"+operation, nil))
				if called != slices.Contains(want, operation) {
					t.Fatalf("boundary admitted=%v for %s", called, operation)
				}
			}
		})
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

// A refusal is logged and counted with a closed reason and a catalog
// operation name; request text never reaches the line.
func TestBoundaryRefusalIsDiagnosableWithoutRequestText(t *testing.T) {
	featureOnInstall(t)
	t.Setenv("AI_SDLC_EXTERNAL_REVIEW", "false")
	const series = `ai_sdlc_receiver_rejections_total{component="orchestrator",operation="repair-external-review",reason="operation-not-enabled"}`
	before := counterValue(t, series)
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, nil)).With("component", "orchestrator")
	handler := runtimeBoundary(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("refused route reached") }), boundaryRefusals(logger, "orchestrator"))
	for _, path := range []string{"/internal/repair-external-review", "/internal/secret-token-value", "/internal/repair-external-review?token=secret-token-value"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatal("refusal status", path, w.Code)
		}
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || strings.Contains(out.String(), "secret-token-value") {
		t.Fatalf("refusal lines: %q", out.String())
	}
	want := [][2]string{{"repair-external-review", metrics.RejectOperationNotEnabled}, {metrics.Other, metrics.RejectMaintenance}, {metrics.Other, metrics.RejectMaintenance}}
	for i, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil || entry["msg"] != "delivery rejected" || entry["component"] != "orchestrator" ||
			entry["operation"] != want[i][0] || entry["reason"] != want[i][1] || entry["method"] != http.MethodPost {
			t.Fatalf("refusal line %d: %s", i, line)
		}
	}
	if counterValue(t, series) != before+1 {
		t.Fatal("refusal not counted once")
	}
}
