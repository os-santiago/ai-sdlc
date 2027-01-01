package project

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

const deliveryRegistry = "registry.ai-sdlc-delivery.svc.cluster.local:5000"

func withDelivery() Manifest {
	m := withTekton()
	m.Publication.Allow = []string{"rest-villains/src/main/java/**", "rest-villains/src/test/java/**",
		"rest-heroes/src/main/java/**", "**/*.go"}
	m.Tekton.Modules["rest-heroes"] = TektonModule{Services: []string{"postgres"}}
	m.Delivery = &Delivery{
		Namespace: "ai-sdlc-production", Registry: deliveryRegistry,
		BaseImage:      deliveryRegistry + "/superheroes-jvm-base@sha256:" + strings.Repeat("b", 64),
		RolloutSeconds: 300, SmokeSeconds: 120,
		Modules: []DeliveryModule{
			{Name: "rest-villains", Paths: []string{"rest-villains/src/main/java/**", "rest-villains/src/test/java/**"},
				Deployment: "rest-villains", Container: "rest-villains", Port: 8084,
				Smoke: []string{"/q/health/ready", "/api/villains/random"}},
			{Name: "rest-heroes", Paths: []string{"rest-heroes/src/main/java/**"},
				Deployment: "rest-heroes", Container: "rest-heroes", Port: 8083,
				Smoke: []string{"/q/health/ready", "/api/heroes/random"}},
		},
	}
	return m
}

func parsesDelivery(t *testing.T, m Manifest) error {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ParseManifest(raw)
	return err
}

func TestDeliverySectionRoundTripsAndChangesOnlyItsDigest(t *testing.T) {
	m := withDelivery()
	raw, _ := json.Marshal(m)
	parsed, err := ParseManifest(raw)
	if err != nil || parsed.Digest() != m.Digest() || parsed.Delivery == nil || len(parsed.Delivery.Modules) != 2 {
		t.Fatal("round trip", err)
	}
	without := m
	without.Delivery = nil
	if m.Digest() == without.Digest() {
		t.Fatal("the section is not bound into the digest")
	}
	// Canonical form accepted by the parser (installed bytes are canonical).
	if again, err := ParseManifest(parsed.Canonical()); err != nil || again.Digest() != m.Digest() {
		t.Fatal("canonical form refused", err)
	}
}

// A soak window of 0 (the default) is not encoded, so a delivery section
// written before soakSeconds existed keeps its canonical bytes and digest; a
// non-zero window is encoded and bound into the digest.
func TestDeliverySoakSecondsIsOmittedAtZeroAndBound(t *testing.T) {
	m := withDelivery()
	if strings.Contains(string(m.Canonical()), "soakSeconds") {
		t.Fatal("a zero soak window is encoded")
	}
	explicit := strings.Replace(string(m.Canonical()), `"smokeSeconds":`, `"soakSeconds":0,"smokeSeconds":`, 1)
	if parsed, err := ParseManifest([]byte(explicit)); err != nil || parsed.Digest() != m.Digest() {
		t.Fatal("an explicit zero soak window changed the digest", err)
	}
	soaked := withDelivery()
	soaked.Delivery.SoakSeconds = 300
	raw := soaked.Canonical()
	parsed, err := ParseManifest(raw)
	if err != nil || !strings.Contains(string(raw), `"soakSeconds":300`) || parsed.Delivery.SoakSeconds != 300 || soaked.Digest() == m.Digest() {
		t.Fatal("soak window round trip", err)
	}
	if d, _ := parsed.DeliverySection(); d.SoakSeconds != 300 {
		t.Fatal("the delivery section copy lost the soak window")
	}
}

// A module's node port of 0 (the default) is not encoded, so a delivery
// section written before nodePort existed keeps its canonical bytes and
// digest; a declared port is bound into the digest, must lie in the service
// node port range and is unique across modules.
func TestDeliveryNodePortIsOmittedAtZeroBoundAndUnique(t *testing.T) {
	m := withDelivery()
	if strings.Contains(string(m.Canonical()), "nodePort") {
		t.Fatal("a zero node port is encoded")
	}
	explicit := strings.Replace(string(m.Canonical()), `"port":8084`, `"nodePort":0,"port":8084`, 1)
	if parsed, err := ParseManifest([]byte(explicit)); err != nil || parsed.Digest() != m.Digest() {
		t.Fatal("an explicit zero node port changed the digest", err)
	}
	declared := withDelivery()
	declared.Delivery.Modules[0].NodePort = 30084
	raw := declared.Canonical()
	parsed, err := ParseManifest(raw)
	if err != nil || !strings.Contains(string(raw), `"nodePort":30084`) || parsed.Delivery.Modules[0].NodePort != 30084 ||
		declared.Digest() == m.Digest() {
		t.Fatal("node port round trip", err)
	}
	if section, _ := parsed.DeliverySection(); section.Modules[0].NodePort != 30084 {
		t.Fatal("the delivery section copy lost the node port")
	}
	for _, port := range []int{MinDeliveryNodePort, MaxDeliveryNodePort} {
		bound := withDelivery()
		bound.Delivery.Modules[0].NodePort = port
		if err := parsesDelivery(t, bound); err != nil {
			t.Fatalf("node port %d refused: %v", port, err)
		}
	}
	for _, port := range []int{-1, 1, 8084, MinDeliveryNodePort - 1, MaxDeliveryNodePort + 1, 65536} {
		bad := withDelivery()
		bad.Delivery.Modules[0].NodePort = port
		if err := parsesDelivery(t, bad); err == nil {
			t.Fatalf("node port %d accepted", port)
		}
	}
	both := withDelivery()
	both.Delivery.Modules[0].NodePort, both.Delivery.Modules[1].NodePort = 30084, 30083
	if err := parsesDelivery(t, both); err != nil {
		t.Fatal("distinct node ports refused", err)
	}
	both.Delivery.Modules[1].NodePort = 30084
	if err := parsesDelivery(t, both); err == nil {
		t.Fatal("a node port shared by two modules accepted")
	}
}

// An absent section leaves every existing manifest's canonical bytes and
// digest unchanged: the same pinned digests as before the section existed.
func TestAbsentDeliveryKeepsCanonicalFormAndDigest(t *testing.T) {
	for _, m := range []Manifest{generic(), withTekton()} {
		if strings.Contains(string(m.Canonical()), "delivery") {
			t.Fatal("absent delivery section is encoded")
		}
		withNil := m
		withNil.Delivery = nil
		if string(withNil.Canonical()) != string(m.Canonical()) {
			t.Fatal("canonical form changed")
		}
	}
	if generic().Digest() != "130030f755518f0193dfcc67a1b5dd9cad34658086af0829d0ba3db64599b7f1" {
		t.Fatal("generic digest changed:", generic().Digest())
	}
	raw, err := os.ReadFile("../../../../examples/ai-sdlc-sample.project.json")
	if err != nil {
		t.Fatal(err)
	}
	sample, err := ParseManifest(raw)
	if err != nil || sample.Digest() != "c9abcac215ab52940e0b7299130c0e547c741c2441113a3b053b2c01406284f9" {
		t.Fatal("sample digest changed", err)
	}
	// An explicit null is the absent section, and is not re-encoded.
	withNull := strings.Replace(string(generic().Canonical()), `{"version"`, `{"delivery":null,"version"`, 1)
	parsed, err := ParseManifest([]byte(withNull))
	if err != nil || parsed.Delivery != nil || parsed.Digest() != generic().Digest() {
		t.Fatal("null delivery", err)
	}
}

func TestInvalidDeliverySectionsAreRefused(t *testing.T) {
	long := strings.Repeat("a", 64)
	for name, change := range map[string]func(*Manifest){
		// namespace
		"namespace empty":        func(m *Manifest) { m.Delivery.Namespace = "" },
		"namespace upper":        func(m *Manifest) { m.Delivery.Namespace = "AI-SDLC-production" },
		"namespace dot":          func(m *Manifest) { m.Delivery.Namespace = "ai.sdlc" },
		"namespace leading dash": func(m *Manifest) { m.Delivery.Namespace = "-prod" },
		"namespace trailing":     func(m *Manifest) { m.Delivery.Namespace = "prod-" },
		"namespace too long":     func(m *Manifest) { m.Delivery.Namespace = long },
		"namespace kube":         func(m *Manifest) { m.Delivery.Namespace = "kube-system" },
		"namespace kube other":   func(m *Manifest) { m.Delivery.Namespace = "kube-anything" },
		"namespace default":      func(m *Manifest) { m.Delivery.Namespace = "default" },
		"namespace runtime":      func(m *Manifest) { m.Delivery.Namespace = "ai-sdlc-runtime" },
		"namespace ci":           func(m *Manifest) { m.Delivery.Namespace = "ai-sdlc-ci" },
		"namespace registry":     func(m *Manifest) { m.Delivery.Namespace = "ai-sdlc-delivery" },
		// base image
		"base tag":        func(m *Manifest) { m.Delivery.BaseImage = deliveryRegistry + "/superheroes-jvm-base:1.24" },
		"base short":      func(m *Manifest) { m.Delivery.BaseImage = deliveryRegistry + "/base@sha256:abc" },
		"base other host": func(m *Manifest) { m.Delivery.BaseImage = "quay.io/base@sha256:" + strings.Repeat("b", 64) },
		"base prefix host": func(m *Manifest) {
			m.Delivery.BaseImage = deliveryRegistry + "0/base@sha256:" + strings.Repeat("b", 64)
		},
		"base underscore": func(m *Manifest) {
			m.Delivery.BaseImage = deliveryRegistry + "/_base@sha256:" + strings.Repeat("b", 64)
		},
		"base dot end": func(m *Manifest) {
			m.Delivery.BaseImage = deliveryRegistry + "/team/base.@sha256:" + strings.Repeat("b", 64)
		},
		"base triple under": func(m *Manifest) {
			m.Delivery.BaseImage = deliveryRegistry + "/a___b@sha256:" + strings.Repeat("b", 64)
		},
		"base dash start": func(m *Manifest) {
			m.Delivery.BaseImage = deliveryRegistry + "/team/-base@sha256:" + strings.Repeat("b", 64)
		},
		"base no repo": func(m *Manifest) { m.Delivery.BaseImage = deliveryRegistry + "@sha256:" + strings.Repeat("b", 64) },
		// windows
		"rollout low":  func(m *Manifest) { m.Delivery.RolloutSeconds = MinDeliveryRolloutSeconds - 1 },
		"rollout high": func(m *Manifest) { m.Delivery.RolloutSeconds = MaxDeliveryRolloutSeconds + 1 },
		"smoke low":    func(m *Manifest) { m.Delivery.SmokeSeconds = MinDeliverySmokeSeconds - 1 },
		"smoke high":   func(m *Manifest) { m.Delivery.SmokeSeconds = MaxDeliverySmokeSeconds + 1 },
		"soak low":     func(m *Manifest) { m.Delivery.SoakSeconds = -1 },
		"soak high":    func(m *Manifest) { m.Delivery.SoakSeconds = MaxDeliverySoakSeconds + 1 },
		// modules
		"no modules": func(m *Manifest) { m.Delivery.Modules = nil },
		"too many modules": func(m *Manifest) {
			for i := len(m.Delivery.Modules); i <= MaxDeliveryModules; i++ {
				name := "module-" + string(rune('a'+i))
				m.Tekton.Modules[name] = TektonModule{Services: []string{"none"}}
				m.Delivery.Modules = append(m.Delivery.Modules, DeliveryModule{Name: name, Paths: []string{"**/*.go"},
					Deployment: name, Container: "app", Port: 8080, Smoke: []string{"/"}})
			}
		},
		"no tekton":         func(m *Manifest) { m.Tekton = nil },
		"undeclared module": func(m *Manifest) { m.Delivery.Modules[1].Name = "rest-fights" },
		"module not label": func(m *Manifest) {
			m.Tekton.Modules["a/b"] = TektonModule{Services: []string{"none"}}
			m.Delivery.Modules[1].Name = "a/b"
		},
		"duplicate module":  func(m *Manifest) { m.Delivery.Modules[1].Name = "rest-villains" },
		"duplicate deploy":  func(m *Manifest) { m.Delivery.Modules[1].Deployment = "rest-villains" },
		"deployment empty":  func(m *Manifest) { m.Delivery.Modules[0].Deployment = "" },
		"deployment upper":  func(m *Manifest) { m.Delivery.Modules[0].Deployment = "Rest-villains" },
		"deployment dotted": func(m *Manifest) { m.Delivery.Modules[0].Deployment = "rest.villains" },
		"deployment long":   func(m *Manifest) { m.Delivery.Modules[0].Deployment = long },
		"container empty":   func(m *Manifest) { m.Delivery.Modules[0].Container = "" },
		"container slash":   func(m *Manifest) { m.Delivery.Modules[0].Container = "a/b" },
		"container long":    func(m *Manifest) { m.Delivery.Modules[0].Container = long },
		"port zero":         func(m *Manifest) { m.Delivery.Modules[0].Port = 0 },
		"port negative":     func(m *Manifest) { m.Delivery.Modules[0].Port = -1 },
		"port big":          func(m *Manifest) { m.Delivery.Modules[0].Port = 65536 },
		"no paths":          func(m *Manifest) { m.Delivery.Modules[0].Paths = nil },
		"too many paths": func(m *Manifest) {
			m.Delivery.Modules[0].Paths = nil
			for i := 0; i <= MaxDeliveryPaths; i++ {
				m.Delivery.Modules[0].Paths = append(m.Delivery.Modules[0].Paths, "rest-villains/src/main/java/p"+string(rune('a'+i))+"/**")
			}
		},
		// Within the "**/*.go" allow pattern, but fully denied.
		"path denied": func(m *Manifest) {
			m.Publication.Deny = []string{"cmd/**"}
			m.Delivery.Modules[0].Paths = []string{"cmd/x/**/*.go"}
		},
		"path automation": func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{".github/**/*.go"} },
		"path codeowners": func(m *Manifest) {
			m.Publication.Allow = append(m.Publication.Allow, "**")
			m.Delivery.Modules[0].Paths = []string{"docs/CODEOWNERS"}
		},
		// Within the "**/*.go" allow pattern, but not valid globs.
		"path double double": func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"cmd/**/**/x.go"} },
		"path git within":    func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"cmd/.git/x.go"} },
		"path many doubles":  func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"**/a/**/b/**/c/**/d/**/x.go"} },
		"duplicate path": func(m *Manifest) {
			m.Delivery.Modules[0].Paths = []string{"rest-villains/src/main/java/**", "rest-villains/src/main/java/**"}
		},
		"path traversal":    func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"rest-villains/../x/**"} },
		"path absolute":     func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"/rest-villains/**"} },
		"path class":        func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"rest-villains/[a-z]/**"} },
		"path broader":      func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"rest-villains/**"} },
		"path outside":      func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"rest-fights/src/main/java/**"} },
		"path resources":    func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"rest-villains/src/main/resources/**"} },
		"path inner double": func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"rest-villains/**/java/**"} },
		"path wildcard seg": func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"rest-villains/src/*/java/**"} },
		"path git":          func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"rest-villains/.git/**"} },
		"no smoke":          func(m *Manifest) { m.Delivery.Modules[0].Smoke = nil },
		"too many smoke":    func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/a", "/b", "/c", "/d", "/e"} },
		"duplicate smoke":   func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/a", "/a"} },
		"smoke relative":    func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"q/health/ready"} },
		"smoke empty":       func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{""} },
		"smoke url":         func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"http://evil.example/q/health"} },
		"smoke authority":   func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"//evil.example/q/health"} },
		"smoke query":       func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/api/villains?x=1"} },
		"smoke fragment":    func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/api/villains#x"} },
		"smoke percent":     func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/api/%2e%2e/x"} },
		"smoke dot dot":     func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/api/../admin"} },
		"smoke dot":         func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/api/./x"} },
		"smoke trailing":    func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/api/"} },
		"smoke space":       func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/api/a b"} },
		"smoke backslash":   func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{`/api\x`} },
		"smoke too long": func(m *Manifest) {
			m.Delivery.Modules[0].Smoke = []string{"/" + strings.Repeat("a", MaxDeliverySmokeBytes)}
		},
		"smoke control":  func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/api\n"} },
		"smoke userinfo": func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/@evil.example"} },
	} {
		t.Run(name, func(t *testing.T) {
			m := withDelivery()
			change(&m)
			if err := parsesDelivery(t, m); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// Each invalid registry comes with a base image under it, so only the
// registry rule can refuse it.
// Every reserved namespace is refused by itself: the list is literal here,
// so dropping an entry from the code fails its own case.
func TestReservedDeliveryNamespacesAreRefused(t *testing.T) {
	for _, namespace := range []string{
		"default", "ai-sdlc-runtime", "ai-sdlc-ci", "ai-sdlc-dependencies", "ai-sdlc-delivery", "ai-sdlc-executors",
		"ai-sdlc-verifiers", "ai-sdlc-reviewers", "ai-sdlc-builds", "ai-sdlc-browser", "ai-sdlc-vuln-intake",
		"ai-sdlc-platform", "kind-registry", "local-path-storage", "cert-manager", "openshift", "konflux",
		"build-service", "integration-service", "release-service",
		// Prefix families.
		"kube-system", "kube-public", "kube-node-lease", "kube-anything", "openshift-config", "openshift-monitoring",
		"tekton-pipelines", "tekton-pipelines-resolvers", "tekton-operator", "tekton-results", "konflux-ui", "konflux-ci",
	} {
		t.Run(namespace, func(t *testing.T) {
			m := withDelivery()
			m.Delivery.Namespace = namespace
			if err := parsesDelivery(t, m); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	// Names that only resemble a reserved one stay valid.
	for _, namespace := range []string{"ai-sdlc-production", "kubeprod", "openshiftprod", "tekton", "konfluxprod", "production"} {
		m := withDelivery()
		m.Delivery.Namespace = namespace
		if err := parsesDelivery(t, m); err != nil {
			t.Error(namespace, "refused")
		}
	}
}

// externalRegistries are refused zot registries that are valid external
// registries (host[:port][/path], any routable address).
var externalRegistries = map[string]bool{
	"registry.ns.svc": true, "registry.ns.svc:5000/ns": true, "registry:5000": true, "registry.example:5000": true,
	"registry.svc:5000": true, "a.b.c.svc:5000": true, "registry.ns.svc.cluster:5000": true,
	"registry.ns.svc.cluster.local.evil.example:5000": true, "registry.ns.svc.example:5000": true,
	"svc.cluster.local:5000": true, "8.8.8.8:5000": true, "100.64.0.1:5000": true, "172.32.0.1:5000": true,
	"192.169.0.1:5000": true, "11.0.0.1:5000": true,
}

func TestInvalidDeliveryRegistriesAreRefused(t *testing.T) {
	long := strings.Repeat("a", 64)
	for _, registry := range []string{
		"", "registry.ns.svc", "http://registry.ns.svc:5000", "user:pass@registry.ns.svc:5000",
		"registry.ns.svc:5000/ns", "registry.ns.svc:5000?x=1", "registry.ns.svc:0", "registry.ns.svc:65536",
		"registry.ns.svc:05000", "Registry.ns.svc:5000", "[::1]:5000", "10.96.0.300:5000", "10.96.5:5000",
		"10.096.0.5:5000", "registry..ns.svc:5000", "-registry.ns.svc:5000", long + ".ns.svc:5000",
		"registry.ns.svc :5000", "example.123:5000", "registry.ns.svc:99999", "registry.ns.svc:5000:1",
		// Not cluster-local: short names, localhost, other DNS names.
		"registry:5000", "localhost:5000", "registry.example:5000", "registry.svc:5000", "a.b.c.svc:5000",
		"registry.ns.svc.cluster:5000", "registry.ns.svc.cluster.local.evil.example:5000", "registry.ns.svc.example:5000",
		"svc.cluster.local:5000",
		// Loopback, unspecified, link-local and metadata, and public addresses.
		"127.0.0.1:5000", "127.1.2.3:5000", "0.0.0.0:5000", "169.254.169.254:80", "169.254.0.1:5000",
		"8.8.8.8:5000", "100.64.0.1:5000", "172.32.0.1:5000", "192.169.0.1:5000", "11.0.0.1:5000", "224.0.0.1:5000",
		"255.255.255.255:5000",
	} {
		t.Run(registry, func(t *testing.T) {
			if ValidRegistry(registry) {
				t.Fatal("valid")
			}
			if externalRegistries[registry] {
				// Not a zot registry, but a valid external one, which the
				// manifest admits (the controller pins its own mode).
				if !ValidRegistryFor(RegistryExternal, registry) {
					t.Fatal("external refused")
				}
				return
			}
			m := withDelivery()
			m.Delivery.Registry = registry
			m.Delivery.BaseImage = registry + "/base@sha256:" + strings.Repeat("b", 64)
			if err := parsesDelivery(t, m); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestDeliveryBoundsAreInclusive(t *testing.T) {
	for name, change := range map[string]func(*Manifest){
		"rollout min": func(m *Manifest) { m.Delivery.RolloutSeconds = MinDeliveryRolloutSeconds },
		"rollout max": func(m *Manifest) { m.Delivery.RolloutSeconds = MaxDeliveryRolloutSeconds },
		"smoke min":   func(m *Manifest) { m.Delivery.SmokeSeconds = MinDeliverySmokeSeconds },
		"smoke max":   func(m *Manifest) { m.Delivery.SmokeSeconds = MaxDeliverySmokeSeconds },
		"soak min":    func(m *Manifest) { m.Delivery.SoakSeconds = 1 },
		"soak max":    func(m *Manifest) { m.Delivery.SoakSeconds = MaxDeliverySoakSeconds },
		"port min":    func(m *Manifest) { m.Delivery.Modules[0].Port = 1 },
		"port max":    func(m *Manifest) { m.Delivery.Modules[0].Port = 65535 },
		"smoke count": func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/a", "/b", "/c", "/d"} },
		"smoke root":  func(m *Manifest) { m.Delivery.Modules[0].Smoke = []string{"/"} },
		"smoke long": func(m *Manifest) {
			m.Delivery.Modules[0].Smoke = []string{"/" + strings.Repeat("a", MaxDeliverySmokeBytes-1)}
		},
		"max modules": func(m *Manifest) {
			m.Delivery.Modules = m.Delivery.Modules[:1]
			for i := 1; i < MaxDeliveryModules; i++ {
				name := "module-" + string(rune('a'+i))
				m.Tekton.Modules[name] = TektonModule{Services: []string{"none"}}
				m.Delivery.Modules = append(m.Delivery.Modules, DeliveryModule{Name: name, Paths: []string{"**/*.go"},
					Deployment: name, Container: "app", Port: 8080, Smoke: []string{"/"}})
			}
		},
		"max paths": func(m *Manifest) {
			m.Delivery.Modules[0].Paths = nil
			for i := 0; i < MaxDeliveryPaths; i++ {
				m.Delivery.Modules[0].Paths = append(m.Delivery.Modules[0].Paths, "rest-villains/src/main/java/p"+string(rune('a'+i))+"/**")
			}
		},
		"ip registry": func(m *Manifest) {
			m.Delivery.Registry = "10.96.0.50:5000"
			m.Delivery.BaseImage = "10.96.0.50:5000/base@sha256:" + strings.Repeat("c", 64)
		},
		"short service": func(m *Manifest) {
			m.Delivery.Registry = "registry.ai-sdlc-delivery.svc:5000"
			m.Delivery.BaseImage = "registry.ai-sdlc-delivery.svc:5000/library/base@sha256:" + strings.Repeat("c", 64)
		},
		"nested base": func(m *Manifest) {
			m.Delivery.BaseImage = deliveryRegistry + "/team/super-heroes__jvm.base@sha256:" + strings.Repeat("c", 64)
		},
		"same allow glob":  func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"**/*.go"} },
		"narrower literal": func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"rest-villains/src/main/java/A.java"} },
		"narrower star":    func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"rest-villains/src/main/java/*/x.java"} },
		"partly denied": func(m *Manifest) {
			m.Publication.Deny = []string{"cmd/x/**"}
			m.Delivery.Modules[0].Paths = []string{"cmd/**/*.go"}
		},
		"go within glob":   func(m *Manifest) { m.Delivery.Modules[0].Paths = []string{"cmd/**/*.go"} },
		"shared container": func(m *Manifest) { m.Delivery.Modules[1].Container = "rest-villains" },
	} {
		t.Run(name, func(t *testing.T) {
			m := withDelivery()
			change(&m)
			if err := parsesDelivery(t, m); err != nil {
				t.Fatal("refused:", err)
			}
		})
	}
}

func TestValidRegistry(t *testing.T) {
	for _, registry := range []string{
		deliveryRegistry, "registry.ai-sdlc-delivery.svc:5000", "r.n.svc:1", "r.n.svc:65535",
		"10.96.0.5:5000", "10.0.0.0:5000", "10.255.255.255:5000", "172.16.0.1:5000", "172.31.255.255:5000",
		"192.168.0.1:5000", "192.168.255.255:5000",
	} {
		if !ValidRegistry(registry) {
			t.Error(registry, "refused")
		}
	}
}

func TestGlobWithinIsConservativeContainment(t *testing.T) {
	for _, c := range []struct {
		inner, outer string
		want         bool
	}{
		{"a/**", "a/**", true},
		{"a/b/**", "a/**", true},
		{"a/b/c.java", "a/**", true},
		{"a/*/c", "a/**", true},
		{"a/**/c", "a/**", true},
		{"a/b", "a/*", true},
		{"a/b.java", "a/*.java", true},
		{"a/*.java", "a/*", true},
		{"a/b?.java", "a/*", true},
		{"a/**", "**", true},
		{"x/y/z.go", "**/*.go", true},
		{"x/**/z.go", "**/*.go", true},
		{"a", "a/**", true},
		{"a/**", "a/b/**", false},
		{"a/*", "a/b", false},
		{"a/**", "a/*", false},
		{"a/b/**", "a/*", false},
		{"**/c", "*/**", false}, // holds, but refused conservatively
		{"a/Foo*.java", "a/*.java", false},
		{"b/**", "a/**", false},
		{"a/b/c", "a/b", false},
		{"a/b", "a/b/c", false},
		{"x/**/z.java", "**/*.go", false},
	} {
		if got := globWithin(c.inner, c.outer); got != c.want {
			t.Errorf("globWithin(%q, %q) = %v, want %v", c.inner, c.outer, got, c.want)
		}
	}
}

func TestDeliveryAccessorsCopyAndSelect(t *testing.T) {
	m := withDelivery()
	if _, ok := generic().DeliverySection(); ok {
		t.Fatal("a manifest without delivery reports one")
	}
	d, ok := m.DeliverySection()
	if !ok || d.Namespace != "ai-sdlc-production" || len(d.Modules) != 2 || d.Registry != deliveryRegistry {
		t.Fatalf("unexpected delivery %+v", d)
	}
	d.Modules[0].Paths[0], d.Modules[0].Smoke[0], d.Modules[1].Name = "x", "/x", "x"
	if m.Delivery.Modules[0].Paths[0] == "x" || m.Delivery.Modules[0].Smoke[0] == "/x" || m.Delivery.Modules[1].Name == "x" {
		t.Fatal("the accessor shares the manifest's slices")
	}
	d, _ = m.DeliverySection()
	if d.RequireEnvironment("ai-sdlc-production") != nil || d.RequireEnvironment("ai-sdlc-staging") == nil ||
		d.RequireEnvironment("") == nil || (Delivery{}).RequireEnvironment("") == nil {
		t.Fatal("environment binding")
	}
	if module, ok := d.Module("rest-heroes"); !ok || module.Port != 8083 {
		t.Fatal("module lookup")
	}
	if _, ok := d.Module("rest-fights"); ok {
		t.Fatal("unknown module found")
	}
	names := func(modules []DeliveryModule) []string {
		var out []string
		for _, module := range modules {
			out = append(out, module.Name)
		}
		return out
	}
	for _, c := range []struct {
		changed []string
		want    []string
	}{
		{[]string{"rest-heroes/src/main/java/A.java"}, []string{"rest-heroes"}},
		{[]string{"rest-villains/src/test/java/T.java"}, []string{"rest-villains"}},
		{[]string{"rest-heroes/src/main/java/A.java", "rest-villains/src/main/java/B.java"}, []string{"rest-villains", "rest-heroes"}},
		// No match (a shared file) or no change information: every module.
		{[]string{"pom.xml"}, []string{"rest-villains", "rest-heroes"}},
		{nil, []string{"rest-villains", "rest-heroes"}},
		// An unclean path matches nothing.
		{[]string{"rest-heroes/src/main/java/../../../rest-villains/x"}, []string{"rest-villains", "rest-heroes"}},
		{[]string{"/rest-heroes/src/main/java/A.java"}, []string{"rest-villains", "rest-heroes"}},
	} {
		if got := names(d.SelectModules(c.changed)); !slices.Equal(got, c.want) {
			t.Errorf("SelectModules(%v) = %v, want %v", c.changed, got, c.want)
		}
	}
	all := d.SelectModules(nil)
	all[0].Name = "x"
	if d.Modules[0].Name == "x" {
		t.Fatal("the fallback shares the section's modules")
	}
}

// The quarkus example is the reference for the delivery section.
func TestQuarkusExampleDeclaresDelivery(t *testing.T) {
	raw, err := os.ReadFile("../../../../examples/quarkus-super-heroes-rest-villains.project.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := m.DeliverySection()
	if !ok || d.RequireEnvironment("ai-sdlc-production") != nil || len(d.Modules) != 1 {
		t.Fatalf("unexpected delivery example: %+v", d)
	}
	module, ok := d.Module("rest-villains")
	// The production role exposes rest-villains on NodePort 30084.
	if !ok || module.Port != 8084 || module.NodePort != 30084 || !slices.Contains(module.Smoke, "/q/health/ready") ||
		len(d.SelectModules([]string{"rest-villains/src/main/java/A.java"})) != 1 {
		t.Fatalf("unexpected delivery module: %+v", module)
	}
}

// A module whose directory cannot name an image (a root module, ".") builds
// from delivery.modules[].path, another tekton.modules key; the name stays
// the image repository. An empty path is not encoded, so existing sections
// keep their canonical bytes and digest; a declared path is bound into it.
func TestDeliveryModulePathMapsANameToAModuleDirectory(t *testing.T) {
	m := withDelivery()
	if strings.Contains(string(m.Canonical()), `"path"`) {
		t.Fatal("an empty module path is encoded")
	}
	explicit := strings.Replace(string(m.Canonical()), `"port":8084`, `"path":"","port":8084`, 1)
	if parsed, err := ParseManifest([]byte(explicit)); err != nil || parsed.Digest() != m.Digest() {
		t.Fatal("an explicit empty module path changed the digest", err)
	}
	if source := m.Delivery.Modules[0].Source(); source != "rest-villains" {
		t.Fatal("a module without a path builds from", source)
	}
	root := func() Manifest {
		m := withDelivery()
		m.Publication.Allow = append(m.Publication.Allow, "src/main/java/**")
		m.Tekton.Modules["."] = TektonModule{Services: []string{"none"}}
		m.Delivery.Modules = append(m.Delivery.Modules, DeliveryModule{Name: "otel-example-quarkus", Path: ".",
			Paths: []string{"src/main/java/**"}, Deployment: "otel-example-quarkus", Container: "otel-example-quarkus",
			Port: 8080, Smoke: []string{"/q/health/ready", "/api/users"}})
		return m
	}
	good := root()
	raw := good.Canonical()
	parsed, err := ParseManifest(raw)
	if err != nil || !strings.Contains(string(raw), `"path":"."`) || good.Digest() == withDelivery().Digest() {
		t.Fatal("a root module path is refused or not bound", err)
	}
	section, _ := parsed.DeliverySection()
	if module, ok := section.Module("otel-example-quarkus"); !ok || module.Path != "." || module.Source() != "." {
		t.Fatalf("the delivery section copy lost the module path: %+v", module)
	}
	for name, mutate := range map[string]func(*Manifest){
		"undeclared directory": func(m *Manifest) { m.Delivery.Modules[2].Path = "otel" },
		"path equal to name": func(m *Manifest) {
			m.Tekton.Modules["otel-example-quarkus"] = TektonModule{Services: []string{"none"}}
			m.Delivery.Modules[2].Path = "otel-example-quarkus"
		},
		"parent directory": func(m *Manifest) { m.Delivery.Modules[2].Path = ".." },
		"traversal": func(m *Manifest) {
			m.Delivery.Modules[2].Path = "a/../b"
		},
		"absolute":          func(m *Manifest) { m.Delivery.Modules[2].Path = "/srv" },
		"dot segment":       func(m *Manifest) { m.Delivery.Modules[2].Path = "./src" },
		"shared directory":  func(m *Manifest) { m.Delivery.Modules[2].Path = "rest-villains" },
		"name not an image": func(m *Manifest) { m.Delivery.Modules[2].Name = "." },
	} {
		bad := root()
		mutate(&bad)
		if err := parsesDelivery(t, bad); err == nil {
			t.Fatal("an invalid module path is accepted:", name)
		}
	}
	// A traversal key cannot be declared in tekton.modules either.
	traversal := root()
	traversal.Tekton.Modules["a/../b"] = TektonModule{Services: []string{"none"}}
	traversal.Delivery.Modules[2].Path = "a/../b"
	if err := parsesDelivery(t, traversal); err == nil {
		t.Fatal("a traversal module directory is accepted")
	}
}

func TestOtelExampleDeclaresARootModuleDelivery(t *testing.T) {
	raw, err := os.ReadFile("../../../../examples/otel-example-quarkus.project.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := m.DeliverySection()
	if !ok || d.RequireEnvironment("ai-sdlc-production") != nil || len(d.Modules) != 1 {
		t.Fatalf("unexpected delivery example: %+v", d)
	}
	module, ok := d.Module("otel-example-quarkus")
	if !ok || module.Source() != "." || module.Port != 8080 || module.NodePort != 30080 ||
		!slices.Equal(module.Smoke, []string{"/q/health/ready", "/api/users"}) ||
		len(d.SelectModules([]string{"src/main/java/br/com/arquivolivre/otelquarkus/resource/UserResource.java"})) != 1 {
		t.Fatalf("unexpected delivery module: %+v", module)
	}
	if _, ok := m.Tekton.Modules["."]; !ok {
		t.Fatal("the root module is not a tekton.modules entry")
	}
}
