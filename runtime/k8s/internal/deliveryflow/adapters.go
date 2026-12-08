package deliveryflow

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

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

// HTTPRegistry reads image facts from the one pinned delivery registry over
// plain HTTP (an in-cluster, demo-grade registry). It refuses a reference
// to any other host, and holds no credential: pulls are anonymous.
type HTTPRegistry struct {
	// Registry is the pinned host:port (installer or chart value).
	Registry  string
	Transport http.RoundTripper
}

// Inspect resolves module:tag to its manifest digest and reads the revision
// label of the image fetched by digest (the library verifies the fetched
// manifest against that digest).
func (r HTTPRegistry) Inspect(ctx context.Context, image, tag string) (ImageFacts, error) {
	if r.Registry == "" || !strings.HasPrefix(image, r.Registry+"/") || !sha40.MatchString(tag) {
		return ImageFacts{}, ErrRegistry
	}
	digest, err := name.NewDigest(image, name.Insecure, name.StrictValidation)
	if err != nil || digest.RegistryStr() != r.Registry {
		return ImageFacts{}, ErrRegistry
	}
	tagged, err := name.NewTag(digest.Context().Name()+":"+tag, name.Insecure, name.StrictValidation)
	if err != nil || tagged.RegistryStr() != r.Registry {
		return ImageFacts{}, ErrRegistry
	}
	transport := r.Transport
	if transport == nil {
		transport = &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			ResponseHeaderTimeout: 10 * time.Second, MaxResponseHeaderBytes: 64 << 10}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	options := []remote.Option{remote.WithContext(ctx), remote.WithTransport(transport)}
	head, err := remote.Head(tagged, options...)
	if err != nil {
		return ImageFacts{}, ErrRegistry
	}
	described, err := remote.Get(digest, options...)
	if err != nil {
		return ImageFacts{}, ErrRegistry
	}
	img, err := described.Image()
	if err != nil {
		return ImageFacts{}, ErrRegistry
	}
	config, err := img.ConfigFile()
	if err != nil || config == nil {
		return ImageFacts{}, ErrRegistry
	}
	return ImageFacts{TagDigest: head.Digest.String(), Revision: config.Config.Labels[revisionLabelName]}, nil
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
