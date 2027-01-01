package planning

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/service"
)

// Under the installer's feature-on configuration, every relay route that
// targets the orchestrator reaches the orchestrator's own signed inbox
// through the runtime boundary. The inbox, not the boundary, answers: with no
// mounted policy here it refuses with policy_unavailable, which proves the
// command got past every route and boundary check into authentication.
func TestFeatureOnInstallReachesTheOrchestratorInboxes(t *testing.T) {
	raw, err := os.ReadFile("../../../../internal/platform/service/testdata/external-review-install-config.json")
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
	var routes map[string]string
	if err := json.Unmarshal([]byte(config["AI_SDLC_RELAY_ROUTES"]), &routes); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	SignedRoutes(&bootstrap.Component{Name: "orchestrator"}, intake.Config{})(mux)
	handler := service.RuntimeBoundary(mux)
	reached := map[string]bool{}
	for operation, endpoint := range routes {
		u, err := url.Parse(endpoint)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(u.Host, "ai-sdlc-orchestrator:") {
			continue
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, u.Path, strings.NewReader("{}")))
		var answer map[string]string
		if json.Unmarshal(w.Body.Bytes(), &answer) != nil || answer["error"] != "policy_unavailable" {
			t.Fatalf("%s did not reach its inbox: %d %s", operation, w.Code, w.Body.String())
		}
		reached[operation] = true
	}
	for _, operation := range []string{"plan-admission", "repair-candidate", "stop-rejected-work", "repair-external-review"} {
		if !reached[operation] {
			t.Fatal("orchestrator route not exercised", operation)
		}
	}
}
