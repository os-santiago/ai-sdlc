package project

import (
	"fmt"
	"regexp"
	"strings"
)

// Service is a backing service (a database, a broker, a registry) that the
// repository's tests reach over the pod's loopback, in place of Quarkus Dev
// Services or Testcontainers, which need a container engine the offline
// verifier does not have. It runs as a native sidecar of every
// repository-tests pod, in the same gVisor sandbox (no network beyond
// loopback), and the test command starts only once its TCP port accepts a
// connection.
//
// Every field is reviewed installation configuration: the image, its
// arguments and its environment come only from the manifest, never from the
// repository, an issue or model output, and a candidate cannot change them.
// Values are not secrets: they are visible in the pod spec and in the
// verifier's settings, so a service must use throwaway test credentials.
//
// Service is a renderer-neutral definition: it holds no Kubernetes types and
// this package does not build pods. The repository-tests pod compiler renders
// it as a native sidecar (repositorytests.serviceSidecars); a Tekton task
// renderer can map the same value to a Task's sidecars, with the same
// identity, security, volume and readiness rules.
type Service struct {
	// Name is the sidecar's name suffix (container service-<name>).
	Name string `json:"name"`
	// Image is the service image pinned by digest.
	Image string `json:"image"`
	// Args replace the image's CMD; the image's ENTRYPOINT is kept.
	Args []string `json:"args,omitempty"`
	// Env is the service's own reviewed environment. The tests container
	// never receives it; verification.env configures the tests.
	Env map[string]string `json:"env,omitempty"`
	// User and Group are the numeric identity the service runs as. Root is
	// refused for both: the verifier namespace enforces the restricted Pod
	// Security profile. Group defaults to User.
	User  int64  `json:"user"`
	Group *int64 `json:"group,omitempty"`
	// Port is the loopback TCP port the tests use; it is also the
	// readiness check.
	Port int `json:"port"`
	// ReadySeconds bounds the wait for Port to accept a connection.
	ReadySeconds int `json:"readySeconds"`
	// WritablePaths are the directories the service writes (data, sockets,
	// temporary files). Each is mounted from the service's own empty,
	// size-limited volume, fresh for every pod.
	WritablePaths []string `json:"writablePaths,omitempty"`
	// WritableRootFilesystem opts out of the read-only root filesystem for
	// an image that cannot run without writing outside WritablePaths.
	WritableRootFilesystem bool `json:"writableRootFilesystem,omitempty"`
	// CPU, Memory and EphemeralStorage are the service container's requests
	// and limits (equal); EphemeralStorage also bounds its volume.
	CPU              string `json:"cpu"`
	Memory           string `json:"memory"`
	EphemeralStorage string `json:"ephemeralStorage"`
}

// Bounds of Verification.Services.
const (
	MaxServices             = 6
	MaxServiceArgs          = 32
	MaxServiceEnv           = 16
	MaxServiceWritablePaths = 8
	MinServicePort          = 1024
	MaxServicePort          = 65535
	MinServiceReadySeconds  = 1
	// MaxServiceReadySeconds keeps the readiness wait small next to the test
	// timeout: the services start while the tree is imported, and the whole
	// verification must fit the signed command's lifetime.
	MaxServiceReadySeconds = 180
	maxServiceID           = 1<<31 - 1
)

// Budget of a verification with services. A run pod's deadline (pulls, the
// import wait, the longest service readiness, every repetition, the analysis
// and a margin) must fit the signed verification command's lifetime, or a
// run that could still finish would end as a failure instead of a decision.
const (
	// MaxVerificationSeconds is verification.MaxCommandAge in seconds.
	MaxVerificationSeconds = 1800
	// RunOverheadSeconds is the fixed part of a run pod's deadline:
	// repositorytests.PullSeconds + ReadySeconds + MarginSeconds.
	RunOverheadSeconds = 600
)

// ErrServiceBudget refuses a manifest with services whose longest run (the
// candidate, with every repetition and the analysis) cannot fit the signed
// verification command's lifetime.
var ErrServiceBudget = fmt.Errorf("%w: with verification.services, the candidate run's deadline (600 s of pulls, import wait and margin + the longest readySeconds + repeat x timeoutSeconds + analysis) exceeds the 1800 s verification command lifetime; lower timeoutSeconds, repeat, readySeconds or the analysis", ErrManifest)

// LongestRunSeconds is the deadline of the longest run pod, the candidate:
// RunOverheadSeconds, the longest service readiness, every repetition's
// timeout and the analysis.
func (v Verification) LongestRunSeconds() int {
	analysis := 0
	if v.Analysis != nil {
		analysis = len(v.Analysis.Commands) * v.Analysis.TimeoutSeconds
	}
	return RunOverheadSeconds + v.ServiceReadySeconds() + v.Repeat*v.TimeoutSeconds + analysis
}

var (
	serviceName = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,13}[a-z0-9])?$`)
	// serviceExcluded are kernel, device and runtime locations a service
	// volume may not cover.
	serviceExcluded = []string{"/proc", "/sys", "/dev", "/run/secrets", "/var/run/secrets"}
)

// GroupID is the service's numeric group.
func (s Service) GroupID() int64 {
	if s.Group == nil {
		return s.User
	}
	return *s.Group
}

// ServiceReadySeconds is the longest service readiness bound, 0 without
// services. The services start together, so the runner waits at most this
// long for all of them.
func (v Verification) ServiceReadySeconds() int {
	longest := 0
	for _, s := range v.Services {
		longest = max(longest, s.ReadySeconds)
	}
	return longest
}

// servicesProblem names the refused verification.services entry by index.
func servicesProblem(services []Service) error {
	if len(services) > MaxServices {
		return sizeErr("verification.services", len(services), 0, MaxServices)
	}
	names, ports := map[string]bool{}, map[int]bool{}
	for i, s := range services {
		field := fmt.Sprintf("verification.services[%d]", i)
		if err := s.validate(field); err != nil {
			return err
		}
		if names[s.Name] {
			return invalid(field+".name", "repeats an earlier service")
		}
		if ports[s.Port] {
			return invalid(field+".port", "%d repeats an earlier service's port", s.Port)
		}
		names[s.Name], ports[s.Port] = true, true
	}
	return nil
}

// expandable reports a value that Kubernetes would rewrite: $(NAME) refers to
// another variable and $$ collapses to $. A reviewed value must run exactly
// as written, so '$' is refused.
func expandable(value string) bool { return strings.ContainsRune(value, '$') }

// validate refuses a service, naming its fields under field (for example
// verification.services[0]). Values (image, arguments, environment) are never
// named: only positions, variable names in the reviewed character set and
// integers.
func (s Service) validate(field string) error {
	switch {
	case !serviceName.MatchString(s.Name):
		return invalid(field+".name", "must start with a lowercase letter and be a DNS label of at most 15 characters")
	case !pinnedImage.MatchString(s.Image) || len(s.Image) > 512:
		return invalid(field+".image", "must be a reference of at most 512 bytes pinned by @sha256 digest")
	case s.User < 1 || s.User > maxServiceID:
		return invalid(field+".user", "%d is outside 1..%d", s.User, maxServiceID)
	case s.Group != nil && (*s.Group < 1 || *s.Group > maxServiceID):
		return invalid(field+".group", "%d is outside 1..%d", *s.Group, maxServiceID)
	case s.Port < MinServicePort || s.Port > MaxServicePort:
		return outside(field+".port", s.Port, MinServicePort, MaxServicePort)
	case s.ReadySeconds < MinServiceReadySeconds || s.ReadySeconds > MaxServiceReadySeconds:
		return outside(field+".readySeconds", s.ReadySeconds, MinServiceReadySeconds, MaxServiceReadySeconds)
	case !cpuQuantity.MatchString(s.CPU):
		return invalid(field+".cpu", cpuForm)
	case !byteQuantity.MatchString(s.Memory):
		return invalid(field+".memory", byteForm)
	case !byteQuantity.MatchString(s.EphemeralStorage):
		return invalid(field+".ephemeralStorage", byteForm)
	case len(s.Args) > MaxServiceArgs:
		return sizeErr(field+".args", len(s.Args), 0, MaxServiceArgs)
	case len(s.Env) > MaxServiceEnv:
		return sizeErr(field+".env", len(s.Env), 0, MaxServiceEnv)
	case len(s.WritablePaths) > MaxServiceWritablePaths:
		return sizeErr(field+".writablePaths", len(s.WritablePaths), 0, MaxServiceWritablePaths)
	}
	for i, arg := range s.Args {
		if arg == "" || len(arg) > 1024 || strings.IndexFunc(arg, hiddenRune) >= 0 || expandable(arg) {
			return invalid(field+".args", "argument %d must be 1..1024 bytes without control, format or $ characters", i)
		}
	}
	for _, name := range sortedKeys(s.Env) {
		value := s.Env[name]
		if !envName.MatchString(name) || strings.HasPrefix(name, "LD_") {
			return invalid(field+".env", "has a variable name outside [A-Z][A-Z0-9_]{0,63} or an LD_* name")
		}
		if value == "" || len(value) > MaxEnvValueBytes || strings.IndexFunc(value, hiddenRune) >= 0 || expandable(value) {
			return invalid(keyField(field+".env", name), "must be 1..%d bytes without control, format or $ characters", MaxEnvValueBytes)
		}
	}
	for i, p := range s.WritablePaths {
		entry := fmt.Sprintf("%s.writablePaths[%d]", field, i)
		if len(p) < 2 || len(p) > MaxToolchainRootBytes || p[0] != '/' || cleanPath(p[1:]) != nil {
			return invalid(entry, "is not an absolute, clean directory of 2..%d bytes other than /", MaxToolchainRootBytes)
		}
		for _, excluded := range serviceExcluded {
			if underRoot(excluded, p) {
				return invalid(entry, "is or is under %s", excluded)
			}
		}
		// Distinct and not nested, so every mount has its own directory.
		for j, other := range s.WritablePaths[:i] {
			if underRoot(other, p) || underRoot(p, other) {
				return invalid(entry, "is, contains or lies under writablePaths[%d]", j)
			}
		}
	}
	return nil
}
