package podtransport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
)

const maxPodBytes = 1024 * 1024

var containerIDPattern = regexp.MustCompile(`^[a-z0-9-]+://[a-f0-9]{32,128}$`)
var imageIDPattern = regexp.MustCompile(`^([a-zA-Z0-9][a-zA-Z0-9./:_-]*@)?sha256:[a-f0-9]{64}$`)

// Binding is supplied by the trusted controller, never by an executor. Current
// signed execution authority and durable lifecycle ownership remain caller duties.
type Binding struct {
	Namespace, WorkerImage, MailboxImage, PodUID string
	// RuntimeClass is the installation's sandbox RuntimeClass; it is required.
	// Admission is what that class's admission adds to each pod, as observed by
	// the preflight; the observed pod must equal the template plus exactly that.
	RuntimeClass              string
	Admission                 RuntimeClassAdmission
	Assignment, Profile, ADev []byte
}

type instance struct{ ID, ImageID, Image string }

// Session captures the exact initially observed container instances. A new
// session is not a retry or a replacement for durable assignment authority.
type Session struct {
	client                               *Client
	expected                             core.Pod
	identity                             modelmailbox.Identity
	expires                              time.Time
	instances                            map[string]instance
	sourceSHA, assignmentDigest, treeSHA string
	reviewProfile                        *executor.Profile
	// helper is the container fixed helpers run in; empty means mailbox.
	helper string
}

func Bind(ctx context.Context, c *Client, b Binding) (*Session, error) {
	if c == nil || c.http == nil || c.config == nil {
		return nil, ErrTransport
	}
	if len(b.Assignment) == 0 || len(b.Assignment) > executor.MaxWireAssignmentBytes || len(b.Profile) == 0 || len(b.Profile) > executor.MaxProfileBytes || len(b.ADev) == 0 || len(b.ADev) > 64*1024 {
		return nil, ErrTransport
	}
	b.Assignment = append([]byte(nil), b.Assignment...)
	b.Profile = append([]byte(nil), b.Profile...)
	b.ADev = append([]byte(nil), b.ADev...)
	w, err := executor.Compile(b.Namespace, b.WorkerImage, b.MailboxImage, b.RuntimeClass, b.Assignment, b.Profile, b.ADev, time.Now())
	if err != nil {
		return nil, ErrTransport
	}
	a, err := executor.ParseAssignment(b.Assignment, modelmailbox.Digest(b.Assignment), time.Now())
	if err != nil {
		return nil, ErrTransport
	}
	id := modelmailbox.Identity{Attempt: fmt.Sprintf("%s-%d", a.WorkItemID, a.Attempt), PodUID: b.PodUID}
	if id.Validate() != nil {
		return nil, ErrTransport
	}
	raw, err := json.Marshal(w.Pod)
	if err != nil {
		return nil, ErrTransport
	}
	s := &Session{client: c, identity: id, expires: time.UnixMilli(a.ExpiresAt), sourceSHA: a.SourceSHA, assignmentDigest: modelmailbox.Digest(b.Assignment), treeSHA: a.TreeSHA256}
	if profile, e := executor.ParseReviewProfile(b.Profile, a.ProfileSHA256); e == nil {
		s.reviewProfile = &profile
	}
	if authority.DecodeStrict(raw, &s.expected) != nil {
		return nil, ErrTransport
	}
	applyDefaults(&s.expected.Spec)
	if !applyAdmission(&s.expected.Spec, b.Admission) {
		return nil, ErrTransport
	}
	observed, err := s.observe(ctx, false)
	if err != nil {
		return nil, err
	}
	s.instances = observed
	return s, nil
}

// These are exact API defaults observed on the supported Kubernetes 1.35
// profile, not fields ignored wholesale. Additional admission changes fail.
// PodDefaultsForTest applies the API server defaults the transport expects
// to a created Pod, for other packages' fake API servers.
func PodDefaultsForTest(s *core.PodSpec) { applyDefaults(s) }

func applyDefaults(s *core.PodSpec) {
	// The API server defaults only an unset policy: a pod that states one
	// (the repository-tests and browser pods' None) keeps it.
	if s.DNSPolicy == "" {
		s.DNSPolicy = core.DNSClusterFirst
	}
	s.SchedulerName = "default-scheduler"
	s.ServiceAccountName = "default"
	s.DeprecatedServiceAccount = "default"
	priority := int32(0)
	s.Priority = &priority
	preemption := core.PreemptLowerPriority
	s.PreemptionPolicy = &preemption
	seconds := int64(300)
	s.Tolerations = []core.Toleration{
		{Key: "node.kubernetes.io/not-ready", Operator: core.TolerationOpExists, Effect: core.TaintEffectNoExecute, TolerationSeconds: &seconds},
		{Key: "node.kubernetes.io/unreachable", Operator: core.TolerationOpExists, Effect: core.TaintEffectNoExecute, TolerationSeconds: &seconds},
	}
	defaultContainer := func(c *core.Container) {
		c.TerminationMessagePath = "/dev/termination-log"
		c.TerminationMessagePolicy = core.TerminationMessageReadFile
		c.Resources.Requests[core.ResourceEphemeralStorage] = c.Resources.Limits[core.ResourceEphemeralStorage].DeepCopy()
		for j := range c.Env {
			if c.Env[j].ValueFrom != nil && c.Env[j].ValueFrom.FieldRef != nil {
				c.Env[j].ValueFrom.FieldRef.APIVersion = "v1"
			}
		}
	}
	for i := range s.InitContainers {
		defaultContainer(&s.InitContainers[i])
	}
	for i := range s.Containers {
		defaultContainer(&s.Containers[i])
	}
	for i := range s.Volumes {
		if d := s.Volumes[i].DownwardAPI; d != nil {
			mode := int32(0644)
			d.DefaultMode = &mode
			for j := range d.Items {
				if d.Items[j].FieldRef != nil {
					d.Items[j].FieldRef.APIVersion = "v1"
				}
			}
		}
	}
}

func (s *Session) podURL() string {
	return s.client.base + "/api/v1/namespaces/" + s.expected.Namespace + "/pods/" + s.expected.Name
}

type observation struct {
	instances        map[string]instance
	workerExitCode   *int32
	workerTerminalID string
	// workerMessage is the terminated worker's termination message,
	// untrusted (executor.ParseSCCTermination).
	workerMessage string
}

func (s *Session) observe(ctx context.Context, allowWorkerExit bool) (map[string]instance, error) {
	observed, err := s.inspect(ctx, allowWorkerExit)
	return observed.instances, err
}

// readPod is one GET of the session's pod within request's 5-second bound.
// A 403 is ErrPermission; a certificate or TLS refusal keeps its cause; any
// other failure is ErrTransport.
func (s *Session) readPod(ctx context.Context) ([]byte, int, error) {
	if !time.Now().Before(s.expires) {
		return nil, 0, ErrTransport
	}
	ctx, cancel := context.WithDeadline(ctx, minDeadline(time.Now().Add(5*time.Second), s.expires))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.podURL(), nil)
	if err != nil {
		return nil, 0, ErrTransport
	}
	req.Header.Set("Accept", "application/json")
	if s.client.config.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+s.client.config.BearerToken)
	}
	response, err := s.client.http.Do(req)
	if err != nil {
		if tlsRefusal(err) {
			// A certificate or TLS verification failure keeps its cause so
			// inspect can refuse it like the exec path does (tlsRefusal).
			return nil, 0, err
		}
		return nil, 0, ErrTransport
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusForbidden {
		return nil, response.StatusCode, ErrPermission
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxPodBytes+1))
	if err != nil || ctx.Err() != nil {
		return nil, 0, ErrTransport
	}
	return raw, response.StatusCode, nil
}

func (s *Session) inspect(ctx context.Context, allowWorkerExit bool) (observation, error) {
	if !time.Now().Before(s.expires) {
		return observation{}, ErrTransport
	}
	raw, status, err := retryTransient(ctx, s.expires, func() ([]byte, int, error) { return s.readPod(ctx) })
	if err != nil && tlsRefusal(err) {
		// A certificate or TLS verification failure is a configuration
		// fault, as on the exec path: not an unread pod.
		return observation{}, ErrTransport
	}
	if (err != nil && !errors.Is(err, ErrPermission)) || (err == nil && transientStatus(status)) {
		// The pod could not be read (after retryTransient's own repeats):
		// nothing was observed. An expired session or an ended ctx is not
		// such a failure. Every answer that was read is validated below.
		if ctx.Err() == nil && time.Now().Before(s.expires) {
			return observation{}, errPodUnavailable
		}
	}
	if err != nil {
		return observation{}, err
	}
	if status != 200 {
		return observation{}, ErrTransport
	}
	var pod core.Pod
	if len(raw) > maxPodBytes || authority.DecodeStrict(raw, &pod) != nil {
		return observation{}, ErrTransport
	}
	pod = platformObserved(pod, s.expected)
	if string(pod.UID) != s.identity.PodUID || pod.Name != s.expected.Name || pod.Namespace != s.expected.Namespace || pod.DeletionTimestamp != nil || pod.Status.Phase != core.PodRunning || pod.Spec.NodeName == "" || !reflect.DeepEqual(pod.Labels, s.expected.Labels) || !reflect.DeepEqual(pod.Annotations, s.expected.Annotations) {
		return observation{}, ErrTransport
	}
	// Scheduling selects nodeName. Every other specification field must match
	// the compiled template plus the exact supported API defaults above.
	pod.Spec.NodeName = ""
	canonicalTolerations(&pod.Spec)
	if !equality.Semantic.DeepEqual(pod.Spec, s.expected.Spec) || len(pod.Status.ContainerStatuses) != 2 || len(pod.Status.EphemeralContainerStatuses) != 0 {
		return observation{}, ErrTransport
	}
	// A running pod has completed exactly its compiled init sequence; those
	// terminated instances are part of the baseline and may never change.
	initialized, err := observeInit(s.expected.Spec.InitContainers, pod.Status.InitContainerStatuses, true)
	if err != nil || !initialized.complete {
		return observation{}, ErrTransport
	}
	instances := initialized.instances
	var workerExitCode *int32
	var workerTerminalID, workerMessage string
	expectedImages := map[string]string{}
	for _, container := range s.expected.Spec.Containers {
		expectedImages[container.Name] = container.Image
	}
	for _, status := range pod.Status.ContainerStatuses {
		stateOK := status.State.Running != nil && status.State.Terminated == nil && status.State.Waiting == nil
		if allowWorkerExit && status.Name == "worker" && status.State.Terminated != nil && status.State.Running == nil && status.State.Waiting == nil {
			// The worker may consume the final response and exit before the
			// post-publication GET. This is not candidate acceptance evidence.
			stateOK = true
			code := status.State.Terminated.ExitCode
			workerExitCode = &code
			workerTerminalID = status.State.Terminated.ContainerID
			workerMessage = status.State.Terminated.Message
		}
		if (status.Name != "worker" && status.Name != "mailbox") || status.RestartCount != 0 || !stateOK || !containerIDPattern.MatchString(status.ContainerID) || len(status.ImageID) > 1024 || !imageIDPattern.MatchString(status.ImageID) || len(status.Image) == 0 || len(status.Image) > 1024 {
			return observation{}, ErrTransport
		}
		// The supported kind/containerd profile reports its actual manifest
		// digest in ImageID, while Image may be an imported tag. Require that
		// content digest, not the tag, to match the compiler's immutable pin.
		// Multi-platform index pins need explicit platform resolution first.
		image := expectedImages[status.Name]
		if !imageMatchesPin(status.Image, status.ImageID, image) {
			return observation{}, ErrTransport
		}
		if _, duplicate := instances[status.Name]; duplicate {
			return observation{}, ErrTransport
		}
		instances[status.Name] = instance{status.ContainerID, status.ImageID, status.Image}
	}
	if s.instances != nil && !reflect.DeepEqual(instances, s.instances) {
		return observation{}, ErrTransport
	}
	if ctx.Err() != nil || !time.Now().Before(s.expires) {
		return observation{}, ErrTransport
	}
	return observation{instances: instances, workerExitCode: workerExitCode, workerTerminalID: workerTerminalID, workerMessage: workerMessage}, nil
}

// initInstances are the session's baseline init container instances.
func (s *Session) initInstances() map[string]instance {
	result := map[string]instance{}
	for _, c := range s.expected.Spec.InitContainers {
		if observed, ok := s.instances[c.Name]; ok {
			result[c.Name] = observed
		}
	}
	return result
}

func minDeadline(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
