package podtransport

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	networking "k8s.io/api/networking/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// refusalServer answers the deny-all policy list (or two policies, when
// isolated is false) and every POST with status and body; GETs of a named
// object get getStatus and getBody.
func refusalServer(t *testing.T, isolated bool, status int, body string, getStatus int, getBody string) (*Client, *atomic.Int32) {
	t.Helper()
	posts := &atomic.Int32{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/networkpolicies"):
			policy := networking.NetworkPolicy{ObjectMeta: meta.ObjectMeta{Name: "deny-all", Namespace: VerifierNamespace}, Spec: networking.NetworkPolicySpec{PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress, networking.PolicyTypeEgress}}}
			list := networking.NetworkPolicyList{Items: []networking.NetworkPolicy{policy}}
			if !isolated {
				other := policy
				other.Name = "allow-all"
				list.Items = append(list.Items, other)
			}
			writeResource(w, 200, list)
		case r.Method == http.MethodPost:
			posts.Add(1)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		case r.Method == http.MethodGet:
			w.WriteHeader(getStatus)
			_, _ = w.Write([]byte(getBody))
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{APIServer: server.URL, CA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), BearerToken: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	return client, posts
}

func refusalRun(t *testing.T, client *Client) *TestsRun {
	t.Helper()
	p, source := testsFixturePod()
	run, err := PlanTestsRun(client, p, RuntimeClassAdmission{}, source, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// The beta's verification create (issue #1186): the API server refused the
// ConfigMap with 403 "exceeded quota", which proves nothing was persisted.
const quotaRefusal = `{"kind":"Status","apiVersion":"v1","status":"Failure","message":"configmaps \"verify-x-inputs\" is forbidden: exceeded quota: verifier-bounds, requested: configmaps=1, used: configmaps=4, limited: configmaps=4","reason":"Forbidden","code":403}`

func TestADefinitiveCreateRefusalProvesNoObject(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		reason string
	}{
		{403, quotaRefusal, "quota"},
		{403, `{"kind":"Status","message":"configmaps is forbidden: User cannot create","reason":"Forbidden","code":403}`, "forbidden"},
		{403, `not json`, "forbidden"},
		{422, `{"kind":"Status","reason":"Invalid","code":422}`, "invalid"},
		{400, ``, "invalid"},
		{404, ``, "not-found"},
	} {
		client, posts := refusalServer(t, true, c.status, c.body, 404, "")
		uid, err := refusalRun(t, client).CreateConfig(context.Background())
		reason, refused := CreateRefusal(err)
		if uid != "" || !refused || reason != c.reason || posts.Load() != 1 {
			t.Fatal(c.status, c.reason, uid, reason, refused, err)
		}
		if strings.Contains(err.Error(), "verifier-bounds") || strings.Contains(err.Error(), "User") {
			t.Fatal("API text leaked into the error", err)
		}
	}
	// A 403 keeps ErrPermission for existing callers.
	client, _ := refusalServer(t, true, 403, quotaRefusal, 404, "")
	if _, err := refusalRun(t, client).CreateConfig(context.Background()); !errors.Is(err, ErrPermission) {
		t.Fatal("403 lost ErrPermission", err)
	}
}

func TestAnAmbiguousCreateAnswerIsNeverARefusal(t *testing.T) {
	for _, status := range []int{409, 429, 500, 503, 504, 200} {
		client, _ := refusalServer(t, true, status, `{"kind":"Status"}`, 404, "")
		uid, err := refusalRun(t, client).CreateConfig(context.Background())
		if _, refused := CreateRefusal(err); err == nil || refused || uid != "" {
			t.Fatal(status, uid, err)
		}
	}
}

func TestACreateNeverSentIsARefusal(t *testing.T) {
	client, posts := refusalServer(t, false, 201, ``, 404, "")
	run := refusalRun(t, client)
	_, err := run.CreateConfig(context.Background())
	if reason, refused := CreateRefusal(err); !refused || reason != "isolation" {
		t.Fatal("config", err)
	}
	_, err = run.CreatePod(context.Background(), testsPodUID)
	if reason, refused := CreateRefusal(err); !refused || reason != "isolation" {
		t.Fatal("pod", err)
	}
	// With isolation, a pod whose config cannot be read is never posted.
	client, posts = refusalServer(t, true, 201, ``, 404, "")
	_, err = refusalRun(t, client).CreatePod(context.Background(), testsPodUID)
	if reason, refused := CreateRefusal(err); !refused || reason != "config-unverified" || posts.Load() != 0 {
		t.Fatal("unverified config", err, posts.Load())
	}
	if _, ok := CreateRefusal(errors.New("other")); ok || KnownCreateRefusal("sensitive") {
		t.Fatal("unbounded refusal")
	}
}

func TestObserveVerificationProvesAbsenceOrNamesTheObject(t *testing.T) {
	command := "verification-" + strings.Repeat("a", 32) + strings.Repeat("0", 32)
	name := "verify-" + strings.Repeat("a", 32) + "-inputs"
	ctx := context.Background()
	client, _ := refusalServer(t, true, 0, "", 404, `{"kind":"Status","code":404}`)
	if uid, present, err := client.ObserveVerification(ctx, command, "config", name); err != nil || present || uid != "" {
		t.Fatal("absence", uid, present, err)
	}
	object := `{"kind":"ConfigMap","apiVersion":"v1","metadata":{"name":"` + name + `","namespace":"ai-sdlc-verifiers","uid":"55555555-5555-4555-8555-555555555555","annotations":{"ai-sdlc.io/command":"` + command + `"}}}`
	client, _ = refusalServer(t, true, 0, "", 200, object)
	if uid, present, err := client.ObserveVerification(ctx, command, "config", name); err != nil || !present || uid != "55555555-5555-4555-8555-555555555555" {
		t.Fatal("present", uid, present, err)
	}
	// Another object, kind, namespace or request, or any other answer,
	// resolves nothing (issue #1188: adoption requires the command
	// annotation).
	for _, c := range []struct {
		status int
		body   string
	}{
		{200, strings.Replace(object, `"`+name+`"`, `"verify-`+strings.Repeat("b", 32)+`-inputs"`, 1)},
		{200, strings.Replace(object, `"ConfigMap"`, `"Pod"`, 1)},
		{200, strings.Replace(object, `ai-sdlc-verifiers`, `default`, 1)},
		{200, strings.Replace(object, `55555555-5555-4555-8555-555555555555`, `x`, 1)},
		{200, strings.Replace(object, `"`+command+`"`, `"verification-`+strings.Repeat("f", 64)+`"`, 1)},
		{200, strings.Replace(object, `,"annotations":{"ai-sdlc.io/command":"`+command+`"}`, ``, 1)},
		{403, ``}, {500, ``}, {410, ``},
	} {
		client, _ = refusalServer(t, true, 0, "", c.status, c.body)
		if _, _, err := client.ObserveVerification(ctx, command, "config", name); err == nil {
			t.Fatal("unresolved answer accepted", c.status, c.body)
		}
	}
	other := "verification-" + strings.Repeat("c", 64)
	for _, bad := range [][3]string{{command, "config", "verify-" + strings.Repeat("a", 32) + "-baseline"}, {command, "secret", name}, {command, "config", "kube-root-ca.crt"}, {other, "config", name}, {"not-a-command", "config", name}} {
		if _, _, err := client.ObserveVerification(ctx, bad[0], bad[1], bad[2]); err == nil {
			t.Fatal("unbound name observed", bad)
		}
	}
}

func TestObserveReviewProvesAbsenceOrNamesTheRunsObject(t *testing.T) {
	work, assignment := "11111111-1111-4111-8111-111111111111", strings.Repeat("d", 64)
	config, pod := "assignment-"+strings.Repeat("d", 32), "executor-"+work+"-1"
	ctx := context.Background()
	client, _ := refusalServer(t, true, 0, "", 404, `{"kind":"Status","code":404}`)
	for _, c := range [][2]string{{"config", config}, {"pod", pod}} {
		if uid, present, err := client.ObserveReview(ctx, c[0], c[1], work, assignment); err != nil || present || uid != "" {
			t.Fatal("absence", c, uid, present, err)
		}
	}
	object := `{"kind":"Pod","apiVersion":"v1","metadata":{"name":"` + pod + `","namespace":"ai-sdlc-reviewers","uid":"55555555-5555-4555-8555-555555555555","labels":{"ai-sdlc.io/work-item":"` + work + `"},"annotations":{"ai-sdlc.io/assignment-sha256":"` + assignment + `"}}}`
	client, _ = refusalServer(t, true, 0, "", 200, object)
	if uid, present, err := client.ObserveReview(ctx, "pod", pod, work, assignment); err != nil || !present || uid != "55555555-5555-4555-8555-555555555555" {
		t.Fatal("present", uid, present, err)
	}
	for _, body := range []string{
		strings.Replace(object, `"ai-sdlc-reviewers"`, `"ai-sdlc-executors"`, 1),
		strings.Replace(object, `"Pod"`, `"ConfigMap"`, 1),
		strings.Replace(object, `"`+assignment+`"`, `"`+strings.Repeat("e", 64)+`"`, 1),
		strings.Replace(object, `"ai-sdlc.io/work-item":"`+work+`"`, `"ai-sdlc.io/work-item":"other"`, 1),
	} {
		client, _ = refusalServer(t, true, 0, "", 200, body)
		if _, _, err := client.ObserveReview(ctx, "pod", pod, work, assignment); err == nil {
			t.Fatal("foreign object adopted", body)
		}
	}
	for _, bad := range [][4]string{{"pod", "executor-" + work + "-2", work, assignment}, {"config", "assignment-" + strings.Repeat("e", 32), work, assignment}, {"import", pod, work, assignment}, {"pod", pod, "x", assignment}, {"config", config, work, "x"}} {
		if _, _, err := client.ObserveReview(ctx, bad[0], bad[1], bad[2], bad[3]); err == nil {
			t.Fatal("unbound name observed", bad)
		}
	}
}
