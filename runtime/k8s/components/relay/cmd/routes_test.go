package main

import (
	"encoding/json"
	"os"
	"testing"
)

func TestProvenanceRelayRequiresExactlyEnabledRoutes(t *testing.T) {
	for k, v := range map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true", "AI_SDLC_MERGE": "true", "AI_SDLC_BUILD": "true"} {
		t.Setenv(k, v)
	}
	routes := map[string]string{}
	for _, op := range []string{"admit-issue", "plan-admission", "execute-work", "verify-artifact", "repair-candidate", "stop-rejected-work", "publish-candidate", "build-merged"} {
		routes[op] = "http://component/internal/" + op
	}
	encode := func() string { raw, _ := json.Marshal(routes); return string(raw) }
	for _, flag := range []string{"", "false", "true", "invalid"} {
		t.Setenv("AI_SDLC_PROVENANCE", flag)
		delete(routes, "verify-built")
		_, e := reviewedRoutes(encode())
		if (e == nil) != (flag == "" || flag == "false") {
			t.Fatal("base route ceiling", flag, e)
		}
		routes["verify-built"] = "http://verifier/internal/verify-built"
		_, e = reviewedRoutes(encode())
		if (e == nil) != (flag == "true") {
			t.Fatal("provenance route ceiling", flag, e)
		}
	}
	t.Setenv("AI_SDLC_PROVENANCE", "true")
	for _, key := range []string{"AI_SDLC_BUILD", "AI_SDLC_MERGE", "AI_SDLC_PUBLICATION", "AI_SDLC_INDEPENDENT_REVIEW"} {
		t.Setenv(key, "false")
		if _, e := reviewedRoutes(encode()); e == nil {
			t.Fatal("missing predecessor accepted", key)
		}
		t.Setenv(key, "true")
	}
	routes["promote-artifact"] = "http://release-manager/internal/promote-artifact"
	if _, e := reviewedRoutes(encode()); e == nil {
		t.Fatal("disabled downstream route accepted")
	}
}

func TestReleaseRelayRequiresCompleteRouteCatalog(t *testing.T) {
	for k, v := range map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true", "AI_SDLC_MERGE": "true", "AI_SDLC_BUILD": "true", "AI_SDLC_PROVENANCE": "true", "AI_SDLC_RELEASE": "true"} {
		t.Setenv(k, v)
	}
	routes := map[string]string{}
	for _, op := range []string{"admit-issue", "plan-admission", "execute-work", "verify-artifact", "repair-candidate", "stop-rejected-work", "publish-candidate", "build-merged", "verify-built", "promote-artifact", "deploy-release", "record-deployment", "record-production"} {
		routes[op] = "http://component/internal/" + op
	}
	encode := func() string { raw, _ := json.Marshal(routes); return string(raw) }
	if actual, e := reviewedRoutes(encode()); e != nil || len(actual) != 13 {
		t.Fatal("complete release routes denied", e)
	}
	for op, value := range routes {
		delete(routes, op)
		if _, e := reviewedRoutes(encode()); e == nil {
			t.Fatal("missing route accepted", op)
		}
		routes[op] = value
	}
	routes["advance-arbitrary"] = "http://component/internal/advance-arbitrary"
	if _, e := reviewedRoutes(encode()); e == nil {
		t.Fatal("unreviewed route accepted")
	}
	delete(routes, "advance-arbitrary")
	for _, flag := range []string{"", "false", "invalid"} {
		t.Setenv("AI_SDLC_RELEASE", flag)
		if _, e := reviewedRoutes(encode()); e == nil {
			t.Fatal("disabled release routes accepted", flag)
		}
	}
}

// The external review derivation route is required exactly when the
// installation enables it, and never without merge.
func TestExternalReviewRelayRouteFollowsTheInstallation(t *testing.T) {
	for k, v := range map[string]string{"AI_SDLC_RUNTIME_MODE": "verification", "AI_SDLC_INDEPENDENT_REVIEW": "true", "AI_SDLC_PUBLICATION": "true", "AI_SDLC_MERGE": "true"} {
		t.Setenv(k, v)
	}
	routes := map[string]string{}
	for _, op := range []string{"admit-issue", "plan-admission", "execute-work", "verify-artifact", "repair-candidate", "stop-rejected-work", "publish-candidate"} {
		routes[op] = "http://component/internal/" + op
	}
	encode := func() string { raw, _ := json.Marshal(routes); return string(raw) }
	for _, flag := range []string{"", "false", "true"} {
		t.Setenv("AI_SDLC_EXTERNAL_REVIEW", flag)
		delete(routes, "repair-external-review")
		if _, e := reviewedRoutes(encode()); (e == nil) != (flag != "true") {
			t.Fatal("base routes", flag, e)
		}
		routes["repair-external-review"] = "http://orchestrator/internal/repair-external-review"
		if _, e := reviewedRoutes(encode()); (e == nil) != (flag == "true") {
			t.Fatal("external review route", flag, e)
		}
	}
	t.Setenv("AI_SDLC_MERGE", "false")
	if _, e := reviewedRoutes(encode()); e == nil {
		t.Fatal("external review route without merge")
	}
}

// The relay accepts the installer's feature-on routes and refuses a route
// whose path differs from POST /internal/<operation>, the only path the
// receiver's runtime boundary admits.
func TestRelayRoutesMatchTheReceiverBoundary(t *testing.T) {
	raw, err := os.ReadFile("../../../internal/platform/service/testdata/external-review-install-config.json")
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
	routes, err := reviewedRoutes(config["AI_SDLC_RELAY_ROUTES"])
	if err != nil || routes["repair-external-review"] == "" {
		t.Fatal("installed feature-on routes refused", err)
	}
	const host = "http://ai-sdlc-orchestrator:8082"
	for _, endpoint := range []string{
		host + "/internal/repair-external-review/", host + "/repair-external-review", host + "/internal/derive-external-review", host,
		host + "/internal%2Frepair-external-review", host + "/internal/repair%2Dexternal-review",
		host + "/internal/repair-external-review?x=1", host + "/internal/repair-external-review?", host + "/internal/repair-external-review#f",
		"http://user@ai-sdlc-orchestrator:8082/internal/repair-external-review", "ftp://ai-sdlc-orchestrator/internal/repair-external-review",
		"http:///internal/repair-external-review", "/internal/repair-external-review", "http:opaque/internal/repair-external-review",
	} {
		routes["repair-external-review"] = endpoint
		encoded, _ := json.Marshal(routes)
		if _, e := reviewedRoutes(string(encoded)); e == nil {
			t.Fatal("route outside the receiver boundary accepted", endpoint)
		}
	}
	routes["repair-external-review"] = "https://ai-sdlc-orchestrator.ai-sdlc-runtime.svc:8082/internal/repair-external-review"
	encoded, _ := json.Marshal(routes)
	if _, e := reviewedRoutes(string(encoded)); e != nil {
		t.Fatal("qualified https route refused", e)
	}
}
