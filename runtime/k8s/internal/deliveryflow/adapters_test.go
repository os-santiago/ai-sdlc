package deliveryflow

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

// The registry adapter reads the revision tag's digest and the image's
// revision label from an in-memory registry over plain HTTP.
func TestHTTPRegistryReadsTagDigestAndRevisionLabel(t *testing.T) {
	server := httptest.NewServer(registry.New())
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	config, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	config.Config.Labels = map[string]string{revisionLabelName: testSHA}
	img, err = mutate.ConfigFile(img, config)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := name.NewTag(host+"/rest-villains:"+testSHA, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	digest, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	r := HTTPRegistry{Registry: host}
	facts, err := r.Inspect(context.Background(), host+"/rest-villains@"+digest.String(), testSHA)
	if err != nil || facts.TagDigest != digest.String() || facts.Revision != testSHA {
		t.Fatal(facts, err)
	}
	// Another tag (another revision) is not there.
	if _, err := r.Inspect(context.Background(), host+"/rest-villains@"+digest.String(), strings.Repeat("d", 40)); err == nil {
		t.Fatal("a missing revision tag was inspected")
	}
	// A digest the registry does not hold.
	if _, err := r.Inspect(context.Background(), host+"/rest-villains@sha256:"+strings.Repeat("0", 64), testSHA); err == nil {
		t.Fatal("a missing manifest was inspected")
	}
}

func TestHTTPProberDoesNotFollowRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/q/health/ready":
			w.WriteHeader(200)
			_, _ = w.Write([]byte(strings.Repeat("x", 1<<17)))
		case "/moved":
			http.Redirect(w, r, "/q/health/ready", http.StatusFound)
		default:
			w.WriteHeader(503)
		}
	}))
	defer server.Close()
	for path, want := range map[string]int{"/q/health/ready": 200, "/moved": 302, "/api/villains/random": 503} {
		if got, err := (HTTPProber{}).Get(context.Background(), server.URL+path); err != nil || got != want {
			t.Fatal(path, got, err)
		}
	}
	u, _ := url.Parse(server.URL)
	u.Host = "127.0.0.1:1"
	if _, err := (HTTPProber{}).Get(context.Background(), u.String()); err == nil {
		t.Fatal("an unreachable service answered")
	}
}

func TestDeploymentConversion(t *testing.T) {
	replicas := int32(2)
	d := deploymentOf(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{UID: deployUID, Generation: 4},
		Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "v"}},
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "rest-villains", Image: oldImage}}}}},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 4, UpdatedReplicas: 2, ReadyReplicas: 2, AvailableReplicas: 2,
			Conditions: []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}}}})
	if d.UID != deployUID || d.Replicas != 2 || !rolledOut(d) || !d.ProgressDeadlineExceeded || d.Selector["app"] != "v" || d.Containers[0].Image != oldImage {
		t.Fatal(d)
	}
	// A selector with expressions is not a plain label set: no pod list.
	expressions := deploymentOf(&appsv1.Deployment{Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "v"},
		MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "x", Operator: metav1.LabelSelectorOpExists}}}}})
	if expressions.Selector != nil || rolledOut(expressions) {
		t.Fatal(expressions)
	}
}

// A patch is sent exactly once: a 5xx with Retry-After is an uncertain
// outcome, never resent (a resend's refused test would read as "not
// applied"); a 422 is a precondition failure; the answer is decoded.
func TestKubeClusterPatchesOnce(t *testing.T) {
	var requests int
	status := http.StatusServiceUnavailable
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != http.MethodPatch || r.URL.Path != "/apis/apps/v1/namespaces/ai-sdlc-production/deployments/rest-villains" ||
			r.Header.Get("Content-Type") != "application/json-patch+json" || r.URL.Query().Get("fieldManager") != "ai-sdlc-delivery-controller" {
			t.Error("unexpected request", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		switch status {
		case http.StatusServiceUnavailable:
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","code":503,"reason":"ServiceUnavailable"}`))
		case http.StatusUnprocessableEntity:
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","code":422,"reason":"Invalid"}`))
		default:
			_, _ = w.Write([]byte(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"uid":"` + deployUID + `","generation":4},"spec":{"template":{"spec":{"containers":[{"name":"rest-villains","image":"` + newImage + `"}]}}}}`))
		}
	}))
	defer server.Close()
	patcher, err := NewPatcher(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	k := KubeCluster{Patcher: patcher}
	if _, err := k.PatchDeployment(context.Background(), "ai-sdlc-production", "rest-villains", []byte(`[]`)); err == nil || errors.Is(err, ErrPrecondition) || requests != 1 {
		t.Fatal("503", err, requests)
	}
	status, requests = http.StatusUnprocessableEntity, 0
	if _, err := k.PatchDeployment(context.Background(), "ai-sdlc-production", "rest-villains", []byte(`[]`)); !errors.Is(err, ErrPrecondition) || requests != 1 {
		t.Fatal("422", err, requests)
	}
	status, requests = http.StatusOK, 0
	d, err := k.PatchDeployment(context.Background(), "ai-sdlc-production", "rest-villains", []byte(`[]`))
	if err != nil || d.UID != deployUID || d.Generation != 4 || d.Containers[0].Image != newImage || requests != 1 {
		t.Fatal("200", d, err, requests)
	}
}

// The pod adapter reports each pod's UID, readiness, termination and every
// container's restart count (the production soak compares them).
func TestPodOfReportsRestartsAndReadiness(t *testing.T) {
	now := metav1.Now()
	ready := podOf(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "rest-villains-1", UID: "11111111-1111-4111-8111-111111111111"},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}, {Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "rest-villains", ImageID: "sha256:" + newDigest, Ready: true, RestartCount: 3}, {Name: "sidecar", RestartCount: 1}}}})
	if ready.Name != "rest-villains-1" || ready.UID != "11111111-1111-4111-8111-111111111111" || !ready.Ready || ready.Terminating || len(ready.Containers) != 2 ||
		ready.Containers[0] != (PodContainer{Name: "rest-villains", ImageID: "sha256:" + newDigest, Ready: true, RestartCount: 3}) || ready.Containers[1].RestartCount != 1 {
		t.Fatal(ready)
	}
	leaving := podOf(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "rest-villains-0", DeletionTimestamp: &now},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "rest-villains", RestartCount: 9}}}})
	if leaving.Ready || !leaving.Terminating || leaving.UID != "" || leaving.Containers[0].RestartCount != 9 {
		t.Fatal(leaving)
	}
}
