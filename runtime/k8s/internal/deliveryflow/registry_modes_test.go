package deliveryflow

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

const (
	internalTestRegistry = project.OpenShiftRegistry + "/ai-sdlc-production"
	externalTestRegistry = "registry.example.net:8443/delivery"
	// testToken is a placeholder, not a credential.
	testToken = "placeholder-service-account-token"
)

// testCA is a throwaway CA and a server certificate for names.
type testCA struct {
	pem    []byte
	server tls.Certificate
}

func newTestCA(t *testing.T, names ...string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test service CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &serverKey.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		server: tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: serverKey}}
}

// tokenRegistry is an in-memory registry behind the OpenShift integrated
// registry's authentication: a Bearer challenge whose realm exchanges
// docker login credentials (the token as the password) for the token.
type tokenRegistry struct {
	inner http.Handler
	realm string
	mu    sync.Mutex
	// unauthorized counts registry requests without the token.
	unauthorized int
	authorized   int
}

func (r *tokenRegistry) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if request.URL.Path == "/openshift/token" {
		_, password, ok := request.BasicAuth()
		if !ok || password != testToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": password})
		return
	}
	r.mu.Lock()
	if request.Header.Get("Authorization") != "Bearer "+testToken {
		r.unauthorized++
		r.mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+r.realm+`"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	r.authorized++
	r.mu.Unlock()
	r.inner.ServeHTTP(w, request)
}

// pushRevision writes an image with the revision label through a plain
// HTTP server on the same in-memory registry and returns its digest.
func pushRevision(t *testing.T, handler http.Handler, repository string) v1.Hash {
	t.Helper()
	writer := httptest.NewServer(handler)
	defer writer.Close()
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	config, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	config.Config.Labels = map[string]string{revisionLabelName: testSHA}
	if img, err = mutate.ConfigFile(img, config); err != nil {
		t.Fatal(err)
	}
	tag, err := name.NewTag(strings.TrimPrefix(writer.URL, "http://")+"/"+repository+":"+testSHA, name.Insecure)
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
	return digest
}

// dialRecorder serves every registry name from one local server and
// records the addresses dialed.
type dialRecorder struct {
	mu     sync.Mutex
	target string
	dialed []string
}

func (d *dialRecorder) dial(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	d.dialed = append(d.dialed, address)
	d.mu.Unlock()
	return (&net.Dialer{}).DialContext(ctx, network, d.target)
}

func writeFile(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The internal registry is read over TLS verified against the service CA
// bundle only, authenticated with the controller's projected token, which
// goes nowhere but the registry host.
func TestHTTPRegistryReadsTheInternalRegistryOverServiceCATLSWithTheToken(t *testing.T) {
	host := project.OpenShiftRegistry
	ca := newTestCA(t, "image-registry.openshift-image-registry.svc")
	inner := registry.New()
	auth := &tokenRegistry{inner: inner, realm: "https://" + host + "/openshift/token"}
	server := httptest.NewUnstartedServer(auth)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{ca.server}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()
	digest := pushRevision(t, inner, "ai-sdlc-production/rest-villains")
	image := internalTestRegistry + "/rest-villains@" + digest.String()
	dialer := &dialRecorder{target: server.Listener.Addr().String()}
	reader := func() HTTPRegistry {
		return HTTPRegistry{Registry: internalTestRegistry, Mode: project.RegistryInternal, CAFile: writeFile(t, "ca.crt", ca.pem),
			TokenFile: writeFile(t, "token", []byte(testToken+"\n")), dial: dialer.dial}
	}

	facts, err := reader().Inspect(context.Background(), image, testSHA)
	if err != nil || facts.TagDigest != digest.String() || facts.Revision != testSHA {
		t.Fatal(facts, err)
	}
	if auth.authorized == 0 {
		t.Fatal("the registry was read without the token")
	}
	for _, address := range dialer.dialed {
		if address != host {
			t.Fatal("dialed outside the registry", address)
		}
	}

	for label, change := range map[string]func(*HTTPRegistry){
		"another CA":     func(r *HTTPRegistry) { r.CAFile = writeFile(t, "other.crt", newTestCA(t, "x.example").pem) },
		"no CA bundle":   func(r *HTTPRegistry) { r.CAFile = "" },
		"empty bundle":   func(r *HTTPRegistry) { r.CAFile = writeFile(t, "empty.crt", nil) },
		"missing bundle": func(r *HTTPRegistry) { r.CAFile = filepath.Join(t.TempDir(), "absent") },
		"no token":       func(r *HTTPRegistry) { r.TokenFile = "" },
		"empty token":    func(r *HTTPRegistry) { r.TokenFile = writeFile(t, "empty", []byte("\n")) },
		"missing token":  func(r *HTTPRegistry) { r.TokenFile = filepath.Join(t.TempDir(), "absent") },
		"wrong token":    func(r *HTTPRegistry) { r.TokenFile = writeFile(t, "wrong", []byte("other")) },
		"insecure":       func(r *HTTPRegistry) { r.Insecure = true },
		"other ns":       func(r *HTTPRegistry) { r.Registry = project.OpenShiftRegistry + "/team-prod" },
	} {
		t.Run(label, func(t *testing.T) {
			r := reader()
			change(&r)
			if _, err := r.Inspect(context.Background(), image, testSHA); !errors.Is(err, ErrRegistry) {
				t.Fatal("inspected", err)
			}
		})
	}

	// A realm on another host never receives the token: the request is
	// refused before it is dialed.
	auth.realm = "https://token.evil.example/openshift/token"
	dialer.dialed = nil
	if _, err := reader().Inspect(context.Background(), image, testSHA); !errors.Is(err, ErrRegistry) {
		t.Fatal("inspected through a foreign realm", err)
	}
	for _, address := range dialer.dialed {
		if address != host {
			t.Fatal("dialed a foreign realm", address)
		}
	}
	// References outside the namespace's repositories are refused.
	r := reader()
	for _, foreign := range []string{project.OpenShiftRegistry + "/team-prod/rest-villains@" + digest.String(),
		"image-registry.openshift-image-registry.svc.cluster.local:5000/ai-sdlc-production/rest-villains@" + digest.String(),
		internalTestRegistry + "/rest-villains:latest"} {
		if _, err := r.Inspect(context.Background(), foreign, testSHA); !errors.Is(err, ErrRegistry) {
			t.Fatal("foreign reference inspected", foreign)
		}
	}
}

// The external registry is read over TLS verified against the system roots,
// anonymously; only an explicit insecure selection admits plain HTTP or an
// unverified certificate.
func TestHTTPRegistryReadsTheExternalRegistry(t *testing.T) {
	ca := newTestCA(t, "registry.example.net")
	inner := registry.New()
	var authorization []string
	var mu sync.Mutex
	recordAuth := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		mu.Lock()
		if value := request.Header.Get("Authorization"); value != "" {
			authorization = append(authorization, value)
		}
		mu.Unlock()
		inner.ServeHTTP(w, request)
	})
	tlsServer := httptest.NewUnstartedServer(recordAuth)
	tlsServer.TLS = &tls.Config{Certificates: []tls.Certificate{ca.server}, MinVersion: tls.VersionTLS12}
	tlsServer.StartTLS()
	defer tlsServer.Close()
	var plainRequests atomic.Int64
	plainServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		plainRequests.Add(1)
		recordAuth.ServeHTTP(w, request)
	}))
	defer plainServer.Close()
	digest := pushRevision(t, inner, "delivery/rest-villains")
	image := externalTestRegistry + "/rest-villains@" + digest.String()
	tlsDial := &dialRecorder{target: tlsServer.Listener.Addr().String()}
	plainDial := &dialRecorder{target: plainServer.Listener.Addr().String()}
	external := HTTPRegistry{Registry: externalTestRegistry, Mode: project.RegistryExternal}

	// Verified TLS: the test CA is not a system root, so it is refused...
	verified := external
	verified.dial = tlsDial.dial
	if _, err := verified.Inspect(context.Background(), image, testSHA); !errors.Is(err, ErrRegistry) {
		t.Fatal("an untrusted certificate was accepted", err)
	}
	// ...and plain HTTP is never a fallback, even for a private address,
	// for which the library tries HTTPS and then plain HTTP: the guard
	// refuses the plain request, so the plain server is never asked.
	private := HTTPRegistry{Registry: "10.0.0.5:8443/delivery", Mode: project.RegistryExternal, dial: plainDial.dial}
	if name.MustParseReference("10.0.0.5:8443/delivery/x:y").Context().Scheme() != "http" {
		t.Fatal("the library no longer falls back to plain HTTP for private addresses; pick another host")
	}
	if _, err := private.Inspect(context.Background(), "10.0.0.5:8443/delivery/rest-villains@"+digest.String(), testSHA); !errors.Is(err, ErrRegistry) {
		t.Fatal("plain HTTP was accepted without insecure", err)
	}
	if plainRequests.Load() != 0 {
		t.Fatal("a plain HTTP request reached the registry without insecure:", plainRequests.Load())
	}
	// With insecure, the same private registry is read over plain HTTP.
	private.Insecure = true
	if facts, err := private.Inspect(context.Background(), "10.0.0.5:8443/delivery/rest-villains@"+digest.String(), testSHA); err != nil || facts.Revision != testSHA {
		t.Fatal("insecure private registry", facts, err)
	}
	if plainRequests.Load() == 0 {
		t.Fatal("the insecure read did not use plain HTTP")
	}
	plainRequests.Store(0)
	// A trusted certificate (a transport trusting the CA stands in for the
	// system roots) is read, anonymously, behind the scheme guard.
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca.pem)
	trusted := external
	trusted.Transport = &http.Transport{DialContext: tlsDial.dial, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	facts, err := trusted.Inspect(context.Background(), image, testSHA)
	if err != nil || facts.TagDigest != digest.String() || facts.Revision != testSHA {
		t.Fatal(facts, err)
	}
	// Explicitly insecure: plain HTTP, or an unverified certificate.
	for label, dial := range map[string]*dialRecorder{"plain": plainDial, "unverified": tlsDial} {
		insecure := external
		insecure.Insecure, insecure.dial = true, dial.dial
		facts, err := insecure.Inspect(context.Background(), image, testSHA)
		if err != nil || facts.TagDigest != digest.String() || facts.Revision != testSHA {
			t.Fatal(label, facts, err)
		}
	}
	if len(authorization) != 0 {
		t.Fatal("a credential was sent to the external registry")
	}
	// Outside the registry path, or another host.
	for _, foreign := range []string{"registry.example.net:8443/other/rest-villains@" + digest.String(),
		"registry.example.net/delivery/rest-villains@" + digest.String(), "registry.example.net:8443/deliveryx/rest-villains@" + digest.String()} {
		if _, err := trusted.Inspect(context.Background(), foreign, testSHA); !errors.Is(err, ErrRegistry) {
			t.Fatal("foreign reference inspected", foreign)
		}
	}
	// An invalid pinned registry for the mode reads nothing.
	for _, bad := range []HTTPRegistry{{Registry: internalTestRegistry, Mode: project.RegistryExternal},
		{Registry: externalTestRegistry, Mode: project.RegistryInternal}, {Registry: externalTestRegistry, Mode: "other"}} {
		bad.Transport = trusted.Transport
		if _, err := bad.Inspect(context.Background(), strings.Replace(image, externalTestRegistry, bad.Registry, 1), testSHA); !errors.Is(err, ErrRegistry) {
			t.Fatal("read with an invalid registry", bad.Registry, bad.Mode)
		}
	}
}

func TestRegistryGuardRefusesDowngradesAndForeignHosts(t *testing.T) {
	reached := 0
	inner := roundTripper(func(*http.Request) (*http.Response, error) {
		reached++
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	request := func(url string) *http.Request {
		r, _ := http.NewRequest(http.MethodGet, url, nil)
		return r
	}
	pinned := registryGuard{inner: inner, host: project.OpenShiftRegistry, pinHost: true}
	if _, err := pinned.RoundTrip(request("https://" + project.OpenShiftRegistry + "/v2/")); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"http://" + project.OpenShiftRegistry + "/v2/", "https://evil.example/v2/",
		"https://image-registry.openshift-image-registry.svc/v2/", "ftp://" + project.OpenShiftRegistry + "/"} {
		if _, err := pinned.RoundTrip(request(url)); !errors.Is(err, ErrRegistry) {
			t.Error("passed", url)
		}
	}
	external := registryGuard{inner: inner, host: "registry.example.net"}
	if _, err := external.RoundTrip(request("https://cdn.example.org/blob")); err != nil {
		t.Fatal("a TLS redirect target of an anonymous external registry was refused", err)
	}
	if _, err := external.RoundTrip(request("http://registry.example.net/v2/")); !errors.Is(err, ErrRegistry) {
		t.Fatal("plain HTTP passed")
	}
	insecure := registryGuard{inner: inner, host: "registry.example.net:5000", plainHTTP: true}
	if _, err := insecure.RoundTrip(request("http://registry.example.net:5000/v2/")); err != nil {
		t.Fatal(err)
	}
	if reached != 3 {
		t.Fatal("requests reached the transport:", reached)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestServiceAccountTokenIsReadOnEveryUse(t *testing.T) {
	path := writeFile(t, "token", []byte(testToken))
	auth := serviceAccountToken{path: path}
	config, err := auth.Authorization()
	if err != nil || config.Password != testToken || config.Username == "" {
		t.Fatal("token not read", err)
	}
	if err := os.WriteFile(path, []byte("rotated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if config, err = auth.Authorization(); err != nil || config.Password != "rotated" {
		t.Fatal("rotated token not read", err)
	}
	for _, bad := range [][]byte{nil, []byte(" \n"), []byte("a b"), []byte(strings.Repeat("a", maxRegistryFileBytes+1))} {
		if err := os.WriteFile(path, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := auth.Authorization(); !errors.Is(err, ErrRegistry) {
			t.Error("accepted a bad token file of", len(bad), "bytes")
		}
	}
	// Errors never carry the token or its path content.
	if err := os.WriteFile(path, []byte("x y"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Authorization(); err == nil || strings.Contains(err.Error(), "x y") {
		t.Fatal(err)
	}
}

func TestImageRequestNamesInternalAndExternalRegistriesByHost(t *testing.T) {
	runID := store.DeliveryRunID("merge-"+strings.Repeat("a", 64), "rest-villains")
	base := func(registry string, mode project.RegistryMode, address string) ImageRequest {
		return ImageRequest{Name: PipelineRunName(runID), RunID: runID, Repository: testRepo, Revision: testSHA, Module: "rest-villains",
			BaseImage: registry + "/superheroes-jvm-base@sha256:" + strings.Repeat("e", 64), Registry: registry, RegistryMode: mode,
			RegistryAddress: address, RuntimeClass: "ai-sdlc-offline"}
	}
	for _, good := range []ImageRequest{
		base(internalTestRegistry, project.RegistryInternal, project.OpenShiftRegistry),
		base(externalTestRegistry, project.RegistryExternal, "registry.example.net:8443"),
		base("registry.example.net/delivery", project.RegistryExternal, "registry.example.net"),
		base(testRegistry, project.RegistryZot, "10.96.200.50:5000"),
	} {
		object, err := good.PipelineRun()
		if err != nil {
			t.Fatal(good.RegistryMode, err)
		}
		params := object["spec"].(map[string]any)["params"].([]any)
		if last := params[len(params)-1].(map[string]any); last["name"] != "registry-address" || last["value"] != good.RegistryAddress {
			t.Fatal(last)
		}
	}
	for label, bad := range map[string]ImageRequest{
		"internal by address":   base(internalTestRegistry, project.RegistryInternal, "172.30.0.10:5000"),
		"internal other host":   base(internalTestRegistry, project.RegistryInternal, "registry.example.net:8443"),
		"internal full path":    base(internalTestRegistry, project.RegistryInternal, internalTestRegistry),
		"internal other ns":     base(project.OpenShiftRegistry+"/kube-system", project.RegistryInternal, project.OpenShiftRegistry),
		"external by address":   base(externalTestRegistry, project.RegistryExternal, "203.0.113.7:8443"),
		"external without port": base(externalTestRegistry, project.RegistryExternal, "registry.example.net"),
		"external as internal":  base(externalTestRegistry, project.RegistryInternal, "registry.example.net:8443"),
		"zot by host":           base(testRegistry, project.RegistryZot, "registry.ai-sdlc-delivery.svc.cluster.local:5000"),
		"unknown mode":          base(externalTestRegistry, "other", "registry.example.net:8443"),
	} {
		if _, err := bad.PipelineRun(); err == nil {
			t.Error("accepted", label)
		}
	}
}

// internalHarness delivers through the integrated registry: the pipeline is
// given the registry host, never a resolved address, and the released image
// lies under the delivery namespace's repositories.
func internalHarness(t *testing.T, registry string) *harness {
	h := newHarness(t)
	delivery := testDelivery()
	delivery.Registry = registry
	delivery.BaseImage = registry + "/superheroes-jvm-base@sha256:" + strings.Repeat("e", 64)
	h.installed.Delivery = delivery
	h.c.Settings.Registry, h.c.Settings.RegistryMode, h.c.Settings.RegistryAddress = registry, project.RegistryInternal, ""
	h.c.Lookup = func(context.Context, string) ([]string, error) {
		t.Fatal("an internal registry was resolved")
		return nil, nil
	}
	h.pipelines.status = func(name string) map[string]any {
		return finishedRun(name, "True", testSHA, registry+"/rest-villains@sha256:"+newDigest, 0)
	}
	// Production runs the previous release of the same registry.
	h.cluster.deployment.Containers[1].Image = strings.Replace(oldImage, testRegistry, registry, 1)
	return h
}

func TestControllerBuildsIntoTheInternalRegistryByHost(t *testing.T) {
	h := internalHarness(t, internalTestRegistry)
	state, run := h.deliverVillains(t)
	if len(h.pipelines.created) != 1 {
		t.Fatal(state, run)
	}
	params := h.pipelines.created[0]["spec"].(map[string]any)["params"].([]any)
	if last := params[len(params)-1].(map[string]any); last["value"] != project.OpenShiftRegistry {
		t.Fatal(last)
	}
	if run.State != store.DeliverySucceeded || h.cluster.deployment.Containers[1].Image != internalTestRegistry+"/rest-villains@sha256:"+newDigest {
		t.Fatal(state, run)
	}
	if len(h.registry.calls) == 0 || !strings.HasPrefix(h.registry.calls[0], internalTestRegistry+"/rest-villains@") {
		t.Fatal(h.registry.calls)
	}
}

func TestControllerRefusesAnotherNamespacesInternalRegistry(t *testing.T) {
	h := internalHarness(t, project.OpenShiftRegistry+"/team-prod")
	_, run := h.deliverVillains(t)
	if run == nil || run.State != store.DeliveryStopped || run.Reason != "registry-mismatch" || len(h.pipelines.created) != 0 || len(h.registry.calls) != 0 {
		t.Fatal(run, h.pipelines.created)
	}
}

// Object storage behind the integrated registry answers blob reads with a
// redirect to a presigned URL on another host. The controller never
// follows it (the token stays on the registry host and the egress allows
// only the registry), and names the refusal and its fix, never the URL.
func TestHTTPRegistryRefusesAnInternalRegistryRedirectByName(t *testing.T) {
	host := project.OpenShiftRegistry
	ca := newTestCA(t, "image-registry.openshift-image-registry.svc")
	inner := registry.New()
	const presigned = "https://bucket.storage.example.com/docker/registry/v2/blobs/data?X-Amz-Signature=presigned-placeholder"
	redirecting := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodGet && strings.Contains(request.URL.Path, "/blobs/") {
			http.Redirect(w, request, presigned, http.StatusTemporaryRedirect)
			return
		}
		inner.ServeHTTP(w, request)
	})
	auth := &tokenRegistry{inner: redirecting, realm: "https://" + host + "/openshift/token"}
	server := httptest.NewUnstartedServer(auth)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{ca.server}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()
	digest := pushRevision(t, inner, "ai-sdlc-production/rest-villains")
	dialer := &dialRecorder{target: server.Listener.Addr().String()}
	r := HTTPRegistry{Registry: internalTestRegistry, Mode: project.RegistryInternal, CAFile: writeFile(t, "ca.crt", ca.pem),
		TokenFile: writeFile(t, "token", []byte(testToken)), dial: dialer.dial}
	_, err := r.Inspect(context.Background(), internalTestRegistry+"/rest-villains@"+digest.String(), testSHA)
	if !errors.Is(err, ErrRegistryRedirect) || !errors.Is(err, ErrRegistry) {
		t.Fatal("a redirect was not named", err)
	}
	if strings.Contains(err.Error(), "storage.example.com") || strings.Contains(err.Error(), "presigned") || !strings.Contains(err.Error(), "disableRedirect") {
		t.Fatal("the refusal quotes the redirect or lacks the hint:", err)
	}
	for _, address := range dialer.dialed {
		if address != host {
			t.Fatal("followed a redirect to", address)
		}
	}
	if auth.authorized == 0 {
		t.Fatal("the registry itself was not read")
	}
}

func TestControllerNamesARefusedRegistryRedirectWithoutRetrying(t *testing.T) {
	h := internalHarness(t, internalTestRegistry)
	h.registry.err = ErrRegistryRedirect
	var lines []string
	h.c.Log = func(line string) { lines = append(lines, line) }
	_, run := h.deliverVillains(t)
	if run.State != store.DeliveryFailed || run.Reason != "registry-unavailable" || len(h.registry.calls) != 1 {
		t.Fatal(run, h.registry.calls)
	}
	found := false
	for _, line := range lines {
		if strings.HasPrefix(line, "delivery-registry-redirect-refused module=rest-villains ") && strings.Contains(line, "disableRedirect=true") {
			found = true
		}
	}
	if !found {
		t.Fatal("no redirect line", lines)
	}
}
