package project

import (
	"strings"
	"testing"
)

const internalRegistry = OpenShiftRegistry + "/ai-sdlc-production"

func TestParseRegistryMode(t *testing.T) {
	for value, want := range map[string]RegistryMode{"": RegistryZot, "zot": RegistryZot, "internal": RegistryInternal, "external": RegistryExternal} {
		if mode, ok := ParseRegistryMode(value); !ok || mode != want {
			t.Error(value, mode, ok)
		}
	}
	for _, value := range []string{"Zot", "local", "openshift", " internal", "external "} {
		if _, ok := ParseRegistryMode(value); ok {
			t.Error(value, "accepted")
		}
	}
}

func TestZotModeIsValidRegistry(t *testing.T) {
	for _, registry := range []string{deliveryRegistry, "10.96.0.5:5000", "registry.ns.svc:5000/ns", "registry.example:5000", internalRegistry, ""} {
		if ValidRegistryFor(RegistryZot, registry) != ValidRegistry(registry) {
			t.Error(registry)
		}
	}
	if ValidRegistryFor("", deliveryRegistry) || ValidRegistryFor("other", deliveryRegistry) {
		t.Error("an unknown mode accepted a registry")
	}
}

func TestInternalRegistryIsOneDeliveryNamespace(t *testing.T) {
	for _, registry := range []string{internalRegistry, OpenShiftRegistry + "/team-prod"} {
		if !ValidRegistryFor(RegistryInternal, registry) {
			t.Error(registry, "refused")
		}
	}
	for _, registry := range []string{
		OpenShiftRegistry, OpenShiftRegistry + "/", OpenShiftRegistry + "/a/b", OpenShiftRegistry + "/Prod",
		OpenShiftRegistry + "/openshift-config", OpenShiftRegistry + "/kube-system", OpenShiftRegistry + "/ai-sdlc-runtime",
		"image-registry.openshift-image-registry.svc.cluster.local:5000/ai-sdlc-production",
		"image-registry.openshift-image-registry.svc:5001/ai-sdlc-production", deliveryRegistry, "registry.example.net/delivery",
	} {
		if ValidRegistryFor(RegistryInternal, registry) {
			t.Error(registry, "accepted")
		}
	}
}

func TestExternalRegistryGrammar(t *testing.T) {
	for _, registry := range []string{
		"registry.example.net", "registry.example.net/delivery", "registry.example.net:8443/team/delivery",
		"quay.io/org", "registry:5000", "10.0.0.5:5000", "203.0.113.7", "a.b-c.example/x_y.z-w",
		strings.Repeat("a", 63) + ".example",
	} {
		if !ValidRegistryFor(RegistryExternal, registry) {
			t.Error(registry, "refused")
		}
	}
	for _, registry := range []string{
		"", "https://registry.example.net", "user:pass@registry.example.net", "registry.example.net:0", "registry.example.net:65536",
		"registry.example.net:08443", "Registry.example.net", "registry.example.net/Team", "registry.example.net/a//b",
		"registry.example.net/a/", "registry.example.net/a:tag", "registry.example.net/a@sha256:" + strings.Repeat("a", 64),
		"registry.example.net?x=1", "[::1]:5000", "registry..example", "-registry.example", strings.Repeat("a", 64) + ".example",
		"registry.example.net/a__b", "registry.example.net/a--b",
		// The other modes' registries, in every DNS form.
		deliveryRegistry, "registry.ai-sdlc-delivery:5000", "registry.ai-sdlc-delivery.svc:5000/x", internalRegistry,
		"image-registry.openshift-image-registry.svc.cluster.local:5000",
		// localhost and addresses that are not routable.
		"localhost:5000", "localhost", "a.localhost:5000", "127.0.0.1:5000", "0.0.0.0:5000", "169.254.169.254", "224.0.0.1:5000",
		"240.0.0.1:5000", "255.255.255.255:5000", "10.96.5:5000", "10.096.0.5:5000", "example.123",
		strings.Repeat("a.", 127) + "aa",
	} {
		if ValidRegistryFor(RegistryExternal, registry) {
			t.Error(registry, "accepted")
		}
	}
}

func TestRegistryHost(t *testing.T) {
	for registry, want := range map[string]string{deliveryRegistry: deliveryRegistry, internalRegistry: OpenShiftRegistry,
		"registry.example.net/a/b": "registry.example.net", "registry.example.net:8443": "registry.example.net:8443"} {
		if got := RegistryHost(registry); got != want {
			t.Error(registry, got)
		}
	}
}

func TestManifestAdmitsEveryModesRegistry(t *testing.T) {
	for _, registry := range []string{internalRegistry, "registry.example.net/delivery", "registry.example.net:8443"} {
		t.Run(registry, func(t *testing.T) {
			m := withDelivery()
			m.Delivery.Registry = registry
			m.Delivery.BaseImage = registry + "/team/base@sha256:" + strings.Repeat("b", 64)
			if err := parsesDelivery(t, m); err != nil {
				t.Fatal("refused:", err)
			}
		})
	}
}

func TestManifestRefusesAnotherNamespacesInternalRegistry(t *testing.T) {
	for _, registry := range []string{OpenShiftRegistry + "/team-prod", OpenShiftRegistry + "/ai-sdlc-production/x"} {
		m := withDelivery()
		m.Delivery.Registry = registry
		m.Delivery.BaseImage = registry + "/base@sha256:" + strings.Repeat("b", 64)
		if err := parsesDelivery(t, m); err == nil {
			t.Error(registry, "accepted")
		}
	}
	// The base image lies in the registry, under its whole path.
	m := withDelivery()
	m.Delivery.Registry = "registry.example.net/delivery"
	m.Delivery.BaseImage = "registry.example.net/other/base@sha256:" + strings.Repeat("b", 64)
	if err := parsesDelivery(t, m); err == nil {
		t.Error("a base image outside the registry path accepted")
	}
}
