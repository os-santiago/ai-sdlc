package deliveryflow

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

var (
	deploymentsResource = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	podsResource        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
)

// ErrPrecondition reports a conditional patch the API server refused: a
// failed test operation (422) or a conflict (409). Nothing changed.
var ErrPrecondition = errors.New("deployment changed since it was observed")

// ErrRegistry reports a registry read that failed or was outside scope.
var ErrRegistry = errors.New("delivery registry unavailable or outside its pinned scope")

// ErrRegistryRedirect is an ErrRegistry: the internal registry redirected a
// read to another host (object storage serving blobs through presigned
// URLs), which the controller never follows. The OpenShift registry stops
// redirecting with spec.disableRedirect: true
// (docs/operations/openshift.md#delivery-registry). It names no URL.
var ErrRegistryRedirect = fmt.Errorf("%w: the registry redirected a read to another host (registry-redirect-refused; set the "+
	"OpenShift image registry's spec.disableRedirect to true)", ErrRegistry)

// HTTPRegistry reads image facts from the one pinned delivery registry. It
// refuses a reference to any other registry or repository prefix.
//
// zot (the zero Mode): plain HTTP to an in-cluster, demo-grade registry,
// anonymous, exactly as before the mode existed.
//
// internal (the OpenShift integrated registry): TLS verified against the
// service CA bundle in CAFile only, authenticated as the controller's own
// ServiceAccount (system:image-puller in the delivery namespace) with the
// projected token in TokenFile, read on every inspection (it rotates) and
// sent only to the registry host over TLS. Every request to another host
// or over plain HTTP is refused.
//
// external: TLS verified against the system roots, anonymous; Insecure
// (explicit, operator-chosen) admits plain HTTP or an unverified
// certificate, as the push task's crane --insecure does.
//
// No credential is logged or returned: every failure is ErrRegistry.
type HTTPRegistry struct {
	// Registry is the pinned registry (installer or chart value): host:port
	// for zot, host[:port][/path] for internal and external.
	Registry string
	// Transport replaces the base transport (tests); internal and external
	// still pass every request through the scheme and host guard.
	Transport http.RoundTripper
	// Mode is the registry mode (zero value: zot).
	Mode project.RegistryMode
	// Insecure admits plain HTTP or unverified TLS (external only).
	Insecure bool
	// CAFile is the PEM bundle that verifies the internal registry.
	CAFile string
	// TokenFile is the projected ServiceAccount token the internal registry
	// authenticates.
	TokenFile string
	// dial replaces the base transport's dialer (tests: a registry name
	// served by a local TLS server, with the TLS configuration unchanged).
	dial func(ctx context.Context, network, address string) (net.Conn, error)
}

// Inspect resolves module:tag to its manifest digest and reads the revision
// label of the image fetched by digest (the library verifies the fetched
// manifest against that digest).
func (r HTTPRegistry) Inspect(ctx context.Context, image, tag string) (ImageFacts, error) {
	zot := r.Mode == "" || r.Mode == project.RegistryZot
	host := r.Registry
	nameOptions := []name.Option{name.Insecure, name.StrictValidation}
	if !zot {
		if !project.ValidRegistryFor(r.Mode, r.Registry) || (r.Insecure && r.Mode != project.RegistryExternal) {
			return ImageFacts{}, ErrRegistry
		}
		host = project.RegistryHost(r.Registry)
		if !r.Insecure {
			nameOptions = []name.Option{name.StrictValidation}
		}
	}
	if r.Registry == "" || !strings.HasPrefix(image, r.Registry+"/") || !sha40.MatchString(tag) {
		return ImageFacts{}, ErrRegistry
	}
	digest, err := name.NewDigest(image, nameOptions...)
	if err != nil || digest.RegistryStr() != host || !strings.HasPrefix(digest.Context().Name(), r.Registry+"/") {
		return ImageFacts{}, ErrRegistry
	}
	tagged, err := name.NewTag(digest.Context().Name()+":"+tag, nameOptions...)
	if err != nil || tagged.RegistryStr() != host {
		return ImageFacts{}, ErrRegistry
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	options := []remote.Option{remote.WithContext(ctx)}
	if zot {
		transport := r.Transport
		if transport == nil {
			transport = &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
				ResponseHeaderTimeout: 10 * time.Second, MaxResponseHeaderBytes: 64 << 10}
		}
		options = append(options, remote.WithTransport(transport))
	} else {
		transport, auth, err := r.secureTransport(host)
		if err != nil {
			return ImageFacts{}, ErrRegistry
		}
		// Each inspection has its own connections; none outlives it.
		defer transport.closeIdle()
		options = append(options, remote.WithTransport(transport), remote.WithAuth(auth))
	}
	// refused keeps a refused redirect distinguishable; every other failure
	// is ErrRegistry, and no library error (which may quote a URL) leaves.
	refused := func(err error) error {
		if errors.Is(err, ErrRegistryRedirect) {
			return ErrRegistryRedirect
		}
		return ErrRegistry
	}
	head, err := remote.Head(tagged, options...)
	if err != nil {
		return ImageFacts{}, refused(err)
	}
	described, err := remote.Get(digest, options...)
	if err != nil {
		return ImageFacts{}, refused(err)
	}
	img, err := described.Image()
	if err != nil {
		return ImageFacts{}, refused(err)
	}
	config, err := img.ConfigFile()
	if err != nil || config == nil {
		return ImageFacts{}, refused(err)
	}
	return ImageFacts{TagDigest: head.Digest.String(), Revision: config.Config.Labels[revisionLabelName]}, nil
}

// maxRegistryFileBytes bounds the CA bundle and the token read.
const maxRegistryFileBytes = 1 << 20

func readRegistryFile(path string) ([]byte, error) {
	if path == "" {
		return nil, ErrRegistry
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrRegistry
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxRegistryFileBytes+1))
	if err != nil || len(raw) > maxRegistryFileBytes {
		return nil, ErrRegistry
	}
	return raw, nil
}

// secureTransport is the internal or external registry's transport and
// credential: TLS 1.2 or later, no proxy, bounded, behind registryGuard.
func (r HTTPRegistry) secureTransport(host string) (registryGuard, authn.Authenticator, error) {
	auth := authn.Anonymous
	config := &tls.Config{MinVersion: tls.VersionTLS12}
	if r.Mode == project.RegistryInternal {
		pem, err := readRegistryFile(r.CAFile)
		if err != nil {
			return registryGuard{}, nil, err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return registryGuard{}, nil, ErrRegistry
		}
		config.RootCAs = roots
		if r.TokenFile == "" {
			return registryGuard{}, nil, ErrRegistry
		}
		auth = serviceAccountToken{path: r.TokenFile}
	} else if r.Insecure {
		// The operator's explicit choice, as crane --insecure in the push
		// task: no credential is sent to an external registry.
		config.InsecureSkipVerify = true //nolint:gosec // delivery.registryInsecure, external only
	}
	base := r.Transport
	if base == nil {
		dial := r.dial
		if dial == nil {
			dial = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
		}
		base = &http.Transport{Proxy: nil, DialContext: dial,
			TLSClientConfig: config, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 10 * time.Second,
			IdleConnTimeout: 30 * time.Second, MaxResponseHeaderBytes: 64 << 10}
	}
	return registryGuard{inner: base, host: host, plainHTTP: r.Insecure, pinHost: r.Mode == project.RegistryInternal}, auth, nil
}

// registryGuard refuses a request over plain HTTP (unless the registry is
// explicitly insecure) and, with pinHost, a request to any other host than
// the registry: the library's fallback from HTTPS to HTTP for private
// addresses, a token realm or a redirect elsewhere never carries a
// credential out of the registry or downgrades its TLS.
type registryGuard struct {
	inner     http.RoundTripper
	host      string
	plainHTTP bool
	pinHost   bool
}

func (g registryGuard) RoundTrip(request *http.Request) (*http.Response, error) {
	if g.pinHost && request.URL.Host != g.host && request.Response != nil {
		// A redirect (net/http sets Response on the follow-up request).
		return nil, ErrRegistryRedirect
	}
	if (request.URL.Scheme != "https" && !(g.plainHTTP && request.URL.Scheme == "http")) || (g.pinHost && request.URL.Host != g.host) {
		return nil, ErrRegistry
	}
	return g.inner.RoundTrip(request)
}

// closeIdle closes the base transport's idle connections.
func (g registryGuard) closeIdle() {
	if closer, ok := g.inner.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

// serviceAccountToken authenticates to the internal registry as the
// controller's ServiceAccount, as docker login does (any user name, the
// token as the password), reading the projected token on every use.
type serviceAccountToken struct{ path string }

func (s serviceAccountToken) Authorization() (*authn.AuthConfig, error) {
	raw, err := readRegistryFile(s.path)
	if err != nil {
		return nil, ErrRegistry
	}
	token := strings.TrimSpace(string(raw))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, ErrRegistry
	}
	return &authn.AuthConfig{Username: "ai-sdlc-delivery-controller", Password: token}, nil
}

// ResolveRegistryAddress returns the IPv4 address and port of the pinned
// registry for the CI push task (CI pods have no DNS).
func ResolveRegistryAddress(ctx context.Context, registry string, lookup func(context.Context, string) ([]string, error)) (string, error) {
	host, port, err := net.SplitHostPort(registry)
	if err != nil || !validPort(port) {
		return "", ErrRegistry
	}
	if address, err := netip.ParseAddr(host); err == nil {
		if !address.Is4() {
			return "", ErrRegistry
		}
		return registry, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addresses, err := lookup(ctx, host)
	if err != nil {
		return "", ErrRegistry
	}
	var found string
	for _, value := range addresses {
		if address, err := netip.ParseAddr(value); err == nil && address.Is4() {
			if found != "" && found != value {
				// A ClusterIP Service has exactly one address.
				return "", ErrRegistry
			}
			found = value
		}
	}
	if found == "" {
		return "", ErrRegistry
	}
	return net.JoinHostPort(found, port), nil
}

// HTTPProber performs one bounded GET without redirects, proxies or
// credentials, and discards at most 64 KiB of the body.
type HTTPProber struct{ Client *http.Client }

func (p HTTPProber) Get(ctx context.Context, url string) (int, error) {
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true,
			DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext, MaxResponseHeaderBytes: 64 << 10},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	return response.StatusCode, nil
}

// KubeCluster implements Cluster with a dynamic client whose identity may
// get, list and watch Deployments, ReplicaSets and Pods in the production
// namespace and patch only the manifest's Deployments. Patches go through
// Patcher, a REST client for apps/v1 (NewPatcher), sent once: client-go
// would otherwise resend a patch after a 5xx with Retry-After, and the
// resend's refused test operation would look like the first patch never
// applied.
type KubeCluster struct {
	Client  dynamic.Interface
	Patcher rest.Interface
}

// NewPatcher returns the apps/v1 REST client KubeCluster patches with.
func NewPatcher(config *rest.Config) (rest.Interface, error) {
	c := dynamic.ConfigFor(config)
	c.GroupVersion = &schema.GroupVersion{Group: "apps", Version: "v1"}
	c.APIPath = "/apis"
	return rest.RESTClientFor(c)
}

func (k KubeCluster) GetDeployment(ctx context.Context, namespace, name string) (Deployment, error) {
	object, err := k.Client.Resource(deploymentsResource).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return Deployment{}, err
	}
	var d appsv1.Deployment
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &d); err != nil {
		return Deployment{}, err
	}
	return deploymentOf(&d), nil
}

func deploymentOf(d *appsv1.Deployment) Deployment {
	out := Deployment{UID: string(d.UID), Generation: d.Generation, ObservedGeneration: d.Status.ObservedGeneration,
		UpdatedReplicas: d.Status.UpdatedReplicas, ReadyReplicas: d.Status.ReadyReplicas, AvailableReplicas: d.Status.AvailableReplicas,
		UnavailableReplicas: d.Status.UnavailableReplicas, Replicas: 1}
	if d.Spec.Replicas != nil {
		out.Replicas = *d.Spec.Replicas
	}
	if d.Spec.Selector != nil && len(d.Spec.Selector.MatchExpressions) == 0 {
		out.Selector = d.Spec.Selector.MatchLabels
	}
	for _, c := range d.Spec.Template.Spec.Containers {
		out.Containers = append(out.Containers, Container{Name: c.Name, Image: c.Image})
	}
	for _, c := range d.Status.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" {
			out.ProgressDeadlineExceeded = true
		}
	}
	return out
}

func (k KubeCluster) PatchDeployment(ctx context.Context, namespace, name string, patch []byte) (Deployment, error) {
	if k.Patcher == nil {
		return Deployment{}, errors.New("deployment patcher required")
	}
	raw, err := k.Patcher.Patch(types.JSONPatchType).Namespace(namespace).Resource("deployments").Name(name).
		Param("fieldManager", "ai-sdlc-delivery-controller").MaxRetries(0).Body(patch).Do(ctx).Raw()
	if err := patchError(err); err != nil {
		return Deployment{}, err
	}
	var d appsv1.Deployment
	if err := json.Unmarshal(raw, &d); err != nil {
		return Deployment{}, err
	}
	return deploymentOf(&d), nil
}

func (k KubeCluster) ListPods(ctx context.Context, namespace string, selector map[string]string) ([]Pod, error) {
	if len(selector) == 0 {
		return nil, errors.New("deployment selector required")
	}
	options := metav1.ListOptions{LabelSelector: labels.SelectorFromSet(selector).String(), Limit: 200}
	var pods []Pod
	for {
		list, err := k.Client.Resource(podsResource).Namespace(namespace).List(ctx, options)
		if err != nil {
			return nil, err
		}
		for _, item := range list.Items {
			var p corev1.Pod
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &p); err != nil {
				return nil, err
			}
			pods = append(pods, podOf(&p))
		}
		// Every page: a later page may hold a pod on another digest.
		if options.Continue = list.GetContinue(); options.Continue == "" {
			break
		}
	}
	return pods, nil
}

// podOf reports a pod's UID, readiness (the Ready condition), termination
// and its containers' image IDs, readiness and restart counts.
func podOf(p *corev1.Pod) Pod {
	pod := Pod{Name: p.Name, UID: string(p.UID), Terminating: p.DeletionTimestamp != nil}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			pod.Ready = true
		}
	}
	for _, c := range p.Status.ContainerStatuses {
		pod.Containers = append(pod.Containers, PodContainer{Name: c.Name, ImageID: c.ImageID, Ready: c.Ready, RestartCount: c.RestartCount})
	}
	return pod
}

// patchError classifies a Deployment patch error: a refused test operation
// (422 Invalid) or a conflict (409) is ErrPrecondition, nothing changed.
func patchError(err error) error {
	if apierrors.IsInvalid(err) || apierrors.IsConflict(err) {
		return ErrPrecondition
	}
	return err
}
