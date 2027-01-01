package project

import (
	"fmt"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Delivery declares how a merged change reaches the repository's production
// namespace: the delivery controller builds each affected module into an
// image on top of the reviewed, digest-pinned base image, pushes it to the
// delivery registry, patches the module's Deployment container to the
// released digest, waits for the rollout and runs HTTP smoke checks. It is
// optional and omitted when absent, so manifests without it keep their
// canonical form and digest. The section is reviewed installation
// configuration, bound by the manifest digest; it grants no authority by
// itself (the installer's --delivery option and the delivery controller's
// RBAC do), and Namespace must equal the authority policy environment
// (RequireEnvironment).
type Delivery struct {
	// Namespace is the production namespace the Deployments live in.
	Namespace string `json:"namespace"`
	// Registry is the delivery registry without a scheme or credentials:
	// host:port (a cluster DNS name or an IPv4 address) for the zot
	// registry, the integrated registry of Namespace on OpenShift, or an
	// external host[:port][/path] (registry.go). The delivery controller
	// refuses any registry but its pinned one.
	Registry string `json:"registry"`
	// BaseImage is the runtime base image in Registry, pinned by digest.
	BaseImage      string `json:"baseImage"`
	RolloutSeconds int    `json:"rolloutSeconds"`
	SmokeSeconds   int    `json:"smokeSeconds"`
	// SoakSeconds is the production soak window: after the first passing
	// smoke round, every smoke round must keep passing and the module's
	// pods must neither restart a container nor leave readiness for this
	// long, or the release is rolled back. 0 (the default, omitted so
	// manifests without it keep their canonical form and digest) certifies
	// on the first passing round.
	SoakSeconds int              `json:"soakSeconds,omitempty"`
	Modules     []DeliveryModule `json:"modules"`
}

// DeliveryModule is one deliverable module: a tekton.modules entry built
// into an image and rolled out to one container of one Deployment.
type DeliveryModule struct {
	// Name is the module directory, a key of tekton.modules, unless Path
	// names the directory; it also names the module's image repository in
	// the registry, hence a DNS label.
	Name string `json:"name"`
	// Path is the module directory the image is built from when it differs
	// from Name: another key of tekton.modules, for example "." for a
	// single-module repository whose pom.xml is at the root, whose name
	// cannot be a DNS label. Empty (the default, omitted so manifests
	// without it keep their canonical form and digest): Name.
	Path string `json:"path,omitempty"`
	// Paths select the module for a merge: a change to a matching path
	// delivers it. Each glob is within one publication allow pattern.
	Paths      []string `json:"paths"`
	Deployment string   `json:"deployment"`
	Container  string   `json:"container"`
	// Port is the container port the smoke checks reach.
	Port int `json:"port"`
	// NodePort is the node port (MinDeliveryNodePort to MaxDeliveryNodePort)
	// on which the production Service exposes the module outside the
	// cluster, for example the production role's NodePort on a local kind
	// evaluation; the installer derives the flow console's production link
	// from it. It grants nothing and the controller does not read it. 0 (the
	// default, omitted so manifests without it keep their canonical form and
	// digest) declares none.
	NodePort int `json:"nodePort,omitempty"`
	// Smoke are absolute request paths (no host, query or fragment) that
	// must answer 200 after a rollout.
	Smoke []string `json:"smoke"`
}

// Bounds of Delivery.
const (
	MinDeliveryRolloutSeconds = 30
	MaxDeliveryRolloutSeconds = 1800
	MinDeliverySmokeSeconds   = 10
	MaxDeliverySmokeSeconds   = 600
	MaxDeliverySoakSeconds    = 900
	MaxDeliveryModules        = 8
	MaxDeliveryPaths          = 16
	MaxDeliverySmoke          = 4
	MaxDeliverySmokeBytes     = 256
	// The Kubernetes default service node port range.
	MinDeliveryNodePort = 30000
	MaxDeliveryNodePort = 32767
)

var (
	// dnsLabel is an RFC 1123 label, as Kubernetes requires for namespace
	// and container names.
	dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	// registryAddress is host:port with a lowercase RFC 1123 host and a
	// port without leading zeros; the host is checked further below.
	registryAddress = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*):([1-9][0-9]{0,4})$`)
	numericLabel    = regexp.MustCompile(`^[0-9]+$`)
	// serviceHost is a Kubernetes Service DNS name: service.namespace.svc,
	// optionally followed by .cluster.local.
	serviceHost = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.svc(\.cluster\.local)?$`)
	// baseRepository is the repository of an image reference: one or more
	// OCI distribution path components, each starting and ending with an
	// alphanumeric character.
	baseRepository = regexp.MustCompile(`^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)*$`)
	// smokePath is an absolute path in a conservative character set: no
	// query, fragment, percent-encoding or authority.
	smokePath = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)
	// reservedNamespaces hold the cluster's, the platform's or the runtime's
	// own workloads (every namespace the chart, the installer and the deploy
	// assets create or use); production is never one of them. The chart also
	// refuses its own configurable runtime namespace.
	reservedNamespaces = []string{"default", "ai-sdlc-runtime", "ai-sdlc-ci", "ai-sdlc-dependencies", "ai-sdlc-delivery",
		"ai-sdlc-executors", "ai-sdlc-verifiers", "ai-sdlc-reviewers", "ai-sdlc-builds", "ai-sdlc-browser",
		"ai-sdlc-vuln-intake", "ai-sdlc-platform", "kind-registry", "local-path-storage", "cert-manager", "openshift",
		"konflux", "build-service", "integration-service", "release-service"}
	// reservedNamespacePrefixes are platform namespace families: Kubernetes,
	// OpenShift, Tekton (pipelines, resolvers, operator, results) and Konflux.
	reservedNamespacePrefixes = []string{"kube-", "openshift-", "tekton-", "konflux-"}
)

// DeliverySection returns a copy of the manifest's delivery section, or false
// when the manifest declares none.
func (m Manifest) DeliverySection() (Delivery, bool) {
	if m.Delivery == nil {
		return Delivery{}, false
	}
	d := *m.Delivery
	d.Modules = make([]DeliveryModule, len(m.Delivery.Modules))
	for i, module := range m.Delivery.Modules {
		module.Paths = slices.Clone(module.Paths)
		module.Smoke = slices.Clone(module.Smoke)
		d.Modules[i] = module
	}
	return d, true
}

// RequireEnvironment refuses a delivery whose namespace is not the authority
// policy's environment: the runtime delivers only to its bound environment.
func (d Delivery) RequireEnvironment(environment string) error {
	if environment == "" || d.Namespace != environment {
		return invalid("delivery.namespace", "must equal the authority policy environment")
	}
	return nil
}

// Module returns the declared module with the given name.
func (d Delivery) Module(name string) (DeliveryModule, bool) {
	for _, module := range d.Modules {
		if module.Name == name {
			return module, true
		}
	}
	return DeliveryModule{}, false
}

// Source is the module directory the reviewed Maven pipelines build: Path,
// or Name when Path is empty.
func (module DeliveryModule) Source() string {
	if module.Path != "" {
		return module.Path
	}
	return module.Name
}

// SelectModules returns the modules a merge that changed the given paths
// delivers, in declaration order: every module with a path glob matching a
// changed path, or every module when none matches (for example a change to
// a shared file). Unclean paths match nothing.
func (d Delivery) SelectModules(changed []string) []DeliveryModule {
	var selected []DeliveryModule
	for _, module := range d.Modules {
		if module.matchesAny(changed) {
			selected = append(selected, module)
		}
	}
	if len(selected) == 0 {
		return slices.Clone(d.Modules)
	}
	return selected
}

func (module DeliveryModule) matchesAny(changed []string) bool {
	for _, file := range changed {
		if cleanPath(file) != nil {
			continue
		}
		for _, glob := range module.Paths {
			if matchGlob(glob, file) {
				return true
			}
		}
	}
	return false
}

// ValidRegistry reports whether registry is host:port with a port from 1 to
// 65535 and a cluster-local host: a Service DNS name (name.namespace.svc or
// name.namespace.svc.cluster.local) or a private (RFC 1918) IPv4 address.
// Loopback, link-local (including cloud metadata), unspecified and public
// addresses, localhost, short names, a scheme, userinfo, a path, a query and
// IPv6 literals are refused: images are pushed from inside the cluster and
// must never leave it.
func ValidRegistry(registry string) bool {
	match := registryAddress.FindStringSubmatch(registry)
	if match == nil {
		return false
	}
	host, port := match[1], match[len(match)-1]
	if n, err := strconv.Atoi(port); err != nil || n > 65535 || len(host) > 253 {
		return false
	}
	labels := strings.Split(host, ".")
	// A host with a numeric last label is an address, never a DNS name: it
	// must be an IPv4 address in dotted decimal. The pattern admits no ':',
	// so only IPv4 parses, and ParseAddr refuses leading zeros.
	if numericLabel.MatchString(labels[len(labels)-1]) {
		address, err := netip.ParseAddr(host)
		return err == nil && address.IsPrivate()
	}
	return serviceHost.MatchString(host)
}

// ValidSmokePath reports whether p is a clean absolute request path without
// a host, query, fragment or percent-encoding.
func ValidSmokePath(p string) bool {
	return len(p) <= MaxDeliverySmokeBytes && smokePath.MatchString(p) && path.Clean(p) == p
}

func validNamespace(namespace string) bool {
	if !dnsLabel.MatchString(namespace) || slices.Contains(reservedNamespaces, namespace) {
		return false
	}
	for _, prefix := range reservedNamespacePrefixes {
		if strings.HasPrefix(namespace, prefix) {
			return false
		}
	}
	return true
}

func (d Delivery) validate(m Manifest) error {
	// The integrated registry's repositories are the delivery namespace's.
	internalRegistry := strings.HasPrefix(d.Registry, OpenShiftRegistry+"/") && d.Registry != OpenShiftRegistry+"/"+d.Namespace
	switch {
	case !validNamespace(d.Namespace):
		return invalid("delivery.namespace", "must be a DNS label that is not a platform or runtime namespace")
	case !validDeliveryRegistry(d.Registry):
		return invalid("delivery.registry", "is not a registry address any delivery registry mode accepts")
	case internalRegistry:
		return invalid("delivery.registry", "names the integrated registry of a namespace other than delivery.namespace")
	case !pinnedImage.MatchString(d.BaseImage) || !strings.HasPrefix(d.BaseImage, d.Registry+"/") ||
		!baseRepository.MatchString(strings.TrimPrefix(strings.SplitN(d.BaseImage, "@", 2)[0], d.Registry+"/")):
		return invalid("delivery.baseImage", "must be an image of delivery.registry pinned by @sha256 digest")
	case d.RolloutSeconds < MinDeliveryRolloutSeconds || d.RolloutSeconds > MaxDeliveryRolloutSeconds:
		return outside("delivery.rolloutSeconds", d.RolloutSeconds, MinDeliveryRolloutSeconds, MaxDeliveryRolloutSeconds)
	case d.SmokeSeconds < MinDeliverySmokeSeconds || d.SmokeSeconds > MaxDeliverySmokeSeconds:
		return outside("delivery.smokeSeconds", d.SmokeSeconds, MinDeliverySmokeSeconds, MaxDeliverySmokeSeconds)
	case d.SoakSeconds < 0 || d.SoakSeconds > MaxDeliverySoakSeconds:
		return outside("delivery.soakSeconds", d.SoakSeconds, 0, MaxDeliverySoakSeconds)
	case len(d.Modules) == 0 || len(d.Modules) > MaxDeliveryModules:
		return sizeErr("delivery.modules", len(d.Modules), 1, MaxDeliveryModules)
	}
	names, sources, deployments, nodePorts := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[int]bool{}
	for i, module := range d.Modules {
		field := fmt.Sprintf("delivery.modules[%d]", i)
		if err := module.validate(m, field); err != nil {
			return err
		}
		// One image per module directory: two modules built from the same
		// directory would release one build under two names.
		switch {
		case names[module.Name]:
			return invalid(field+".name", "repeats an earlier module")
		case sources[module.Source()]:
			return invalid(field, "builds the same module directory as an earlier module")
		case deployments[module.Deployment]:
			return invalid(field+".deployment", "repeats an earlier module's deployment")
		case module.NodePort != 0 && nodePorts[module.NodePort]:
			return invalid(field+".nodePort", "%d repeats an earlier module's node port", module.NodePort)
		}
		names[module.Name], sources[module.Source()], deployments[module.Deployment] = true, true, true
		if module.NodePort != 0 {
			nodePorts[module.NodePort] = true
		}
	}
	return nil
}

func (module DeliveryModule) validate(m Manifest, field string) error {
	// The module is built by the reviewed Maven pipeline, so it must be a
	// declared tekton.modules entry (with its reviewed services and
	// switches), by Name or, when set, by Path; Name also names an image
	// repository, hence a DNS label. A Path is a different key (a Path equal
	// to Name would be a second spelling of the same module) and, as every
	// tekton.modules key, a relative directory without dot segments or ".".
	switch {
	case m.Tekton == nil:
		return invalid("delivery", "requires a tekton section (modules are built by the reviewed Maven pipeline)")
	case !dnsLabel.MatchString(module.Name):
		return invalid(field+".name", "must be a DNS label")
	case !dnsLabel.MatchString(module.Deployment):
		return invalid(field+".deployment", "must be a DNS label")
	case !dnsLabel.MatchString(module.Container):
		return invalid(field+".container", "must be a DNS label")
	case module.Port < 1 || module.Port > 65535:
		return outside(field+".port", module.Port, 1, 65535)
	case module.NodePort != 0 && (module.NodePort < MinDeliveryNodePort || module.NodePort > MaxDeliveryNodePort):
		return invalid(field+".nodePort", "%d is outside %d..%d (or 0 for none)", module.NodePort, MinDeliveryNodePort, MaxDeliveryNodePort)
	case len(module.Paths) == 0 || len(module.Paths) > MaxDeliveryPaths:
		return sizeErr(field+".paths", len(module.Paths), 1, MaxDeliveryPaths)
	case len(module.Smoke) == 0 || len(module.Smoke) > MaxDeliverySmoke:
		return sizeErr(field+".smoke", len(module.Smoke), 1, MaxDeliverySmoke)
	case module.Path != "" && (module.Path == module.Name || !TektonTargetPath(module.Path, true)):
		return invalid(field+".path", "must be a relative directory (or .) other than name")
	}
	if _, ok := m.Tekton.Modules[module.Source()]; !ok {
		return invalid(field, "builds a directory that is not a tekton.modules key")
	}
	seen := map[string]bool{}
	for i, glob := range module.Paths {
		entry := fmt.Sprintf("%s.paths[%d]", field, i)
		if err := validGlob(glob); err != nil {
			return asField(entry, err)
		}
		if seen[glob] {
			return invalid(entry, "repeats an earlier pattern")
		}
		if !m.Publication.allowsGlob(glob) || m.Publication.deniesGlob(glob) {
			return invalid(entry, "is not within one publication.allow pattern, or a deny pattern covers it")
		}
		seen[glob] = true
	}
	seen = map[string]bool{}
	for i, p := range module.Smoke {
		entry := fmt.Sprintf("%s.smoke[%d]", field, i)
		if !ValidSmokePath(p) {
			return invalid(entry, "must be a clean absolute request path of at most %d bytes without query, fragment or percent-encoding", MaxDeliverySmokeBytes)
		}
		if seen[p] {
			return invalid(entry, "repeats an earlier path")
		}
		seen[p] = true
	}
	return nil
}

// allowsGlob reports whether every path glob matches is matched by one
// publication allow pattern: a module is selected only by changes the
// factory can publish.
func (p Publication) allowsGlob(glob string) bool {
	for _, allow := range p.Allow {
		if globWithin(glob, allow) {
			return true
		}
	}
	return false
}

// deniesGlob reports whether a deny pattern (the publication's or the
// always-denied repository automation) covers every path glob matches: such
// a glob could never select its module.
func (p Publication) deniesGlob(glob string) bool {
	for _, deny := range append(append([]string{}, alwaysDenied...), p.Deny...) {
		if globWithin(glob, deny) {
			return true
		}
	}
	return false
}

// globWithin reports whether every path inner matches is also matched by
// outer. It is conservative: it may refuse a containment that holds (for
// example "Foo*.java" within "*.java"), never accept one that does not. A
// `**` in outer absorbs any run of inner segments; a `**` in inner is
// absorbed only by a `**` in outer; a single segment is within an outer
// segment that is `*`, equal to it, or, when it is literal, matches it.
func globWithin(inner, outer string) bool {
	in, out := strings.Split(inner, "/"), strings.Split(outer, "/")
	memo := map[[2]int]bool{}
	var within func(i, j int) bool
	within = func(i, j int) bool {
		key := [2]int{i, j}
		if value, ok := memo[key]; ok {
			return value
		}
		var result bool
		switch {
		case j == len(out):
			result = i == len(in)
		case out[j] == "**":
			result = within(i, j+1) || (i < len(in) && within(i+1, j))
		case i == len(in) || in[i] == "**":
			result = false
		default:
			result = segmentWithin(in[i], out[j]) && within(i+1, j+1)
		}
		memo[key] = result
		return result
	}
	return within(0, 0)
}

func segmentWithin(inner, outer string) bool {
	if outer == "*" || inner == outer {
		return true
	}
	if strings.ContainsAny(inner, "*?") {
		return false
	}
	ok, err := path.Match(outer, inner)
	return err == nil && ok
}
