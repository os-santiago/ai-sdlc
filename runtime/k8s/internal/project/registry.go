package project

import (
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

// RegistryMode selects the delivery registry (docs/operations/openshift.md
// #delivery-registry, tools/delivery_registry.py): the chart value
// delivery.registryMode, given to the delivery controller as
// AI_SDLC_DELIVERY_REGISTRY_MODE.
type RegistryMode string

const (
	// RegistryZot is the in-cluster zot registry (plain HTTP, host:port),
	// the default and the behaviour before the mode existed.
	RegistryZot RegistryMode = "zot"
	// RegistryInternal is the OpenShift integrated registry, one repository
	// prefix per delivery namespace, over TLS verified against the
	// cluster's service CA.
	RegistryInternal RegistryMode = "internal"
	// RegistryExternal is an operator-chosen registry host[:port][/path],
	// over TLS verified against the system roots unless explicitly
	// insecure.
	RegistryExternal RegistryMode = "external"
	// OpenShiftRegistry is the integrated registry's Service as image
	// references name it.
	OpenShiftRegistry = "image-registry.openshift-image-registry.svc:5000"
)

var (
	// externalRegistry is tools/delivery_registry.py EXTERNAL_REGISTRY:
	// a lowercase RFC 1123 host, an optional port without leading zeros
	// and optional OCI path components.
	externalRegistry = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*)(:([1-9][0-9]{0,4}))?((/[a-z0-9]+([._-][a-z0-9]+)*)*)$`)
	// reservedRegistryServices are the other modes' Services: an external
	// registry never names them, in any DNS form.
	reservedRegistryServices = []string{"registry.ai-sdlc-delivery", "image-registry.openshift-image-registry"}
)

// ParseRegistryMode reads a registry mode; empty is zot.
func ParseRegistryMode(value string) (RegistryMode, bool) {
	switch RegistryMode(value) {
	case "", RegistryZot:
		return RegistryZot, true
	case RegistryInternal, RegistryExternal:
		return RegistryMode(value), true
	}
	return "", false
}

// ValidRegistryFor reports whether registry is a valid pinned delivery
// registry of mode: ValidRegistry for zot (unchanged), the integrated
// registry of one namespace for internal, host[:port][/path] for external.
func ValidRegistryFor(mode RegistryMode, registry string) bool {
	switch mode {
	case RegistryZot:
		return ValidRegistry(registry)
	case RegistryInternal:
		namespace, ok := strings.CutPrefix(registry, OpenShiftRegistry+"/")
		return ok && validNamespace(namespace)
	case RegistryExternal:
		return validExternalRegistry(registry)
	}
	return false
}

// validDeliveryRegistry is the manifest's grammar: a registry some mode
// accepts. The manifest does not name the mode; every component loads it,
// and the delivery controller (the only one that reads or builds images)
// refuses a manifest whose registry is not its pinned registry of its mode.
func validDeliveryRegistry(registry string) bool {
	return ValidRegistry(registry) || ValidRegistryFor(RegistryInternal, registry) || ValidRegistryFor(RegistryExternal, registry)
}

// RegistryHost returns the host[:port] of a registry (its part before the
// first path separator).
func RegistryHost(registry string) string {
	host, _, _ := strings.Cut(registry, "/")
	return host
}

// validExternalRegistry mirrors tools/delivery_registry.py select for
// external, and is stricter in one respect (localhost is refused): not the
// zot or integrated registry Service, and a host with a
// numeric last label is a dotted-decimal IPv4 address that is not loopback,
// link-local, unspecified, multicast, reserved or broadcast. A scheme,
// userinfo, a tag, a digest, a query and IPv6 literals are refused.
func validExternalRegistry(registry string) bool {
	match := externalRegistry.FindStringSubmatch(registry)
	if match == nil || len(registry) > 255 {
		return false
	}
	host, port := match[1], match[6]
	if len(host) > 253 {
		return false
	}
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n > 65535 {
			return false
		}
	}
	// localhost is the controller's own pod, never a registry.
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	for _, service := range reservedRegistryServices {
		if host == service || strings.HasPrefix(host, service+".") {
			return false
		}
	}
	labels := strings.Split(host, ".")
	if numericLabel.MatchString(labels[len(labels)-1]) {
		address, err := netip.ParseAddr(host)
		return err == nil && address.Is4() && !address.IsLoopback() && !address.IsLinkLocalUnicast() &&
			!address.IsUnspecified() && !address.IsMulticast() && !netip.MustParsePrefix("240.0.0.0/4").Contains(address)
	}
	return true
}
