// Command delivery-controller builds, releases, deploys and verifies in
// production each merged change of the installed project manifest's delivery
// section (docs/operations/delivery-controller.md). It is deterministic: no
// model, no issue content, no inbox. It reads verified merged records from
// the journal, creates only ai-sdlc-maven-image PipelineRuns in ai-sdlc-ci
// (and, with a repository manager, the maven-dependencies refresh of a merge
// that changed dependency key files),
// reads only the pinned delivery registry, and patches only the manifest's
// Deployments in the authority policy's environment. A module with a
// quarantined run is held until an operator clears it with the
// clear-quarantine subcommand (quarantine.go). With the optional approval
// gate, a released run waits before its patch until an operator approves it
// with the approve-delivery subcommand (approval.go). An operator proves the
// rollback path with a one-shot failure drill (arm-drill, drill.go).
package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/deliveryflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/metrics"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/service"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
)

const policyPath = "/etc/ai-sdlc/authority/policy.json"

func bounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, deliveryflow.ErrDeliveryFlow
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, deliveryflow.ErrDeliveryFlow
	}
	return raw, nil
}

// load reads the reviewed scope on every poll: the authority policy and the
// project manifest it binds, which must declare a delivery section.
func load() (deliveryflow.Installed, error) {
	return loadScope(policyPath, bootstrap.ProjectManifestPath())
}

// loadScope also installs the bound manifest as this process's project
// scope (project.SetInstalled), as bootstrap.Authority does for the other
// components: verifying a merged record checks project.Supported for its
// repository, which without it admits only the built-in references, so
// every merge of a manifest-installed repository read as unverified. Any
// refusal clears the scope, so no stale manifest survives a failed reload.
func loadScope(policyFile, manifestFile string) (deliveryflow.Installed, error) {
	var installed *project.Manifest
	defer func() { project.SetInstalled(installed) }()
	raw, err := bounded(policyFile, 128*1024)
	if err != nil {
		return deliveryflow.Installed{}, err
	}
	policy, err := authority.ParsePolicy(raw)
	if err != nil || policy.ProjectSHA256 == "" {
		return deliveryflow.Installed{}, deliveryflow.ErrDeliveryFlow
	}
	manifest, err := project.Load(manifestFile, policy)
	if err != nil {
		return deliveryflow.Installed{}, deliveryflow.ErrDeliveryFlow
	}
	section, ok := manifest.DeliverySection()
	if !ok {
		return deliveryflow.Installed{}, deliveryflow.ErrDeliveryFlow
	}
	installed = &manifest
	modules := map[string]project.TektonModule{}
	if manifest.Tekton != nil {
		for name, module := range manifest.Tekton.Modules {
			module.Services = slices.Clone(module.Services)
			module.MavenArgs = slices.Clone(module.MavenArgs)
			modules[name] = module
		}
	}
	return deliveryflow.Installed{Repository: policy.Repository, Environment: policy.Environment, Delivery: section,
		Tekton: modules, DependencyGlobs: manifest.DependencyKeyGlobs(), ProtectsPOMs: manifest.ProtectsPOMs(),
		Frozen: policy.Freeze}, nil
}

func duration(name string, fallback, low, high time.Duration) (time.Duration, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < low || d > high {
		return 0, errors.New("invalid " + name)
	}
	return d, nil
}

func settings() (deliveryflow.Settings, error) {
	s := deliveryflow.Settings{Registry: os.Getenv("AI_SDLC_DELIVERY_REGISTRY"), RegistryAddress: os.Getenv("AI_SDLC_DELIVERY_REGISTRY_ADDRESS"),
		RuntimeClass: os.Getenv("AI_SDLC_DELIVERY_RUNTIME_CLASS")}
	// The chart sets the mode only for internal and external
	// (docs/operations/openshift.md#delivery-registry).
	mode, ok := project.ParseRegistryMode(os.Getenv("AI_SDLC_DELIVERY_REGISTRY_MODE"))
	if !ok {
		return s, errors.New("invalid AI_SDLC_DELIVERY_REGISTRY_MODE")
	}
	if mode != project.RegistryZot {
		s.RegistryMode = mode
	}
	switch os.Getenv("AI_SDLC_DELIVERY_REGISTRY_INSECURE") {
	case "", "false":
	case "true":
		// Explicit, external only, and never on the implied TLS port.
		if mode != project.RegistryExternal || !strings.Contains(project.RegistryHost(s.Registry), ":") {
			return s, errors.New("AI_SDLC_DELIVERY_REGISTRY_INSECURE requires an external registry with an explicit port")
		}
		s.RegistryInsecure = true
	default:
		return s, errors.New("invalid AI_SDLC_DELIVERY_REGISTRY_INSECURE")
	}
	if !project.ValidRegistryFor(mode, s.Registry) {
		return s, errors.New("the pinned delivery registry (AI_SDLC_DELIVERY_REGISTRY) is required")
	}
	if s.RegistryAddress != "" {
		// Only zot is dialed by address; internal and external are named.
		if address, err := netip.ParseAddrPort(s.RegistryAddress); mode != project.RegistryZot || err != nil || !address.Addr().Is4() || address.Port() == 0 {
			return s, errors.New("invalid AI_SDLC_DELIVERY_REGISTRY_ADDRESS")
		}
	}
	if s.RuntimeClass == "" {
		s.RuntimeClass = "ai-sdlc-offline"
	}
	var err error
	if s.Window, err = duration("AI_SDLC_DELIVERY_WINDOW", 6*time.Hour, time.Minute, 7*24*time.Hour); err != nil {
		return s, err
	}
	if s.Poll, err = duration("AI_SDLC_DELIVERY_POLL", 5*time.Second, time.Second, time.Minute); err != nil {
		return s, err
	}
	// The chart sets it only with a repository manager (delivery.dependencyRefresh).
	switch os.Getenv("AI_SDLC_DELIVERY_DEPENDENCY_REFRESH") {
	case "", "false":
	case "true":
		s.DependencyRefresh = true
	default:
		return s, errors.New("invalid AI_SDLC_DELIVERY_DEPENDENCY_REFRESH")
	}
	// The chart sets it only with delivery.approval.required.
	switch os.Getenv("AI_SDLC_DELIVERY_APPROVAL") {
	case "", "false":
	case "true":
		s.ApprovalRequired = true
	default:
		return s, errors.New("invalid AI_SDLC_DELIVERY_APPROVAL")
	}
	if s.ApprovalTimeout, err = approvalTimeout(); err != nil {
		return s, err
	}
	return s, nil
}

// The internal registry's TLS trust and credential: the namespace's service
// CA bundle (ConfigMap openshift-service-ca.crt, chart volume registry-ca)
// and the controller's own projected ServiceAccount token.
const (
	registryCAFile    = "/etc/ai-sdlc/registry-ca/ca.crt"
	registryTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
)

// imageRegistry is the image facts reader of the pinned registry; zot is
// exactly the anonymous plain HTTP reader it always was.
func imageRegistry(s deliveryflow.Settings) deliveryflow.HTTPRegistry {
	r := deliveryflow.HTTPRegistry{Registry: s.Registry}
	switch s.RegistryMode {
	case project.RegistryInternal:
		r.Mode, r.CAFile, r.TokenFile = s.RegistryMode, registryCAFile, registryTokenFile
	case project.RegistryExternal:
		r.Mode, r.Insecure = s.RegistryMode, s.RegistryInsecure
	}
	return r
}

// tasks is the Tekton Task resource; the controller may only get the
// maven-dependencies Task in ai-sdlc-ci (chart Role, resourceNames).
var tasks = schema.GroupVersionResource{Group: "tekton.dev", Version: "v1", Resource: "tasks"}

// taskEgress reads the egress label of the installed maven-dependencies Task.
func taskEgress(ctx context.Context, client dynamic.Interface) (string, error) {
	task, err := client.Resource(tasks).Namespace(tektontasks.Namespace).Get(ctx, "maven-dependencies", metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	return task.GetLabels()["ai-sdlc.io/ci-egress"], nil
}

var configMaps = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// refreshSettings reports whether the repository manager's consumer settings
// are published (a get limited by the chart Role to this ConfigMap).
func refreshSettings(ctx context.Context, client dynamic.Interface) error {
	settings, err := client.Resource(configMaps).Namespace(tektontasks.Namespace).Get(ctx, "ai-sdlc-maven-settings", metav1.GetOptions{})
	if err != nil {
		return err
	}
	if value, _, _ := unstructured.NestedString(settings.Object, "data", "settings.xml"); value == "" {
		return errors.New("repository manager settings are empty")
	}
	return nil
}

func run() error {
	if bootstrap.ValidateMode() != nil || !bootstrap.MergeEnabled() {
		return errors.New("delivery requires verified merge capability")
	}
	s, err := settings()
	if err != nil {
		return err
	}
	if os.Getenv("DATABASE_URL") == "" {
		return errors.New("dedicated delivery database credential required")
	}
	db, err := store.Open(context.Background(), os.Getenv("DATABASE_URL"))
	if err != nil {
		return errors.New("delivery database unavailable")
	}
	defer db.Close()
	dependencies := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if store.AssertDeliveryController(ctx, db.Pool) != nil {
			return deliveryflow.ErrDeliveryFlow
		}
		return db.CheckMigrations(ctx)
	}
	if err := dependencies(context.Background()); err != nil {
		return err
	}
	config, err := rest.InClusterConfig()
	if err != nil {
		return errors.New("kubernetes service account unavailable")
	}
	// Every API request is bounded, so an accepted but unanswered request
	// never holds the sequential poll loop.
	config.Timeout = 30 * time.Second
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		return errors.New("kubernetes client unavailable")
	}
	patcher, err := deliveryflow.NewPatcher(config)
	if err != nil {
		return errors.New("kubernetes client unavailable")
	}
	controller := &deliveryflow.Controller{
		Journal: db, Load: load, Pipelines: tektontasks.DynamicCluster{Client: client},
		Registry: imageRegistry(s), Cluster: deliveryflow.KubeCluster{Client: client, Patcher: patcher},
		Prober: deliveryflow.HTTPProber{}, Lookup: net.DefaultResolver.LookupHost, Settings: s,
		TaskEgress:      func(ctx context.Context) (string, error) { return taskEgress(ctx, client) },
		RefreshSettings: func(ctx context.Context) error { return refreshSettings(ctx, client) },
		Log:             func(line string) { log.Print(line) },
	}
	stop := bootstrap.Periodic(s.Poll, func(ctx context.Context) {
		state, err := controller.PollOnce(ctx)
		if err != nil {
			metrics.Stop("delivery-controller", "delivery", metrics.Unclassified)
			log.Print("delivery reconciliation stopped safely")
		} else if state != "delivery-idle" {
			log.Print(state)
		}
	})
	defer stop()
	ready := func(ctx context.Context) error {
		if err := dependencies(ctx); err != nil {
			return err
		}
		_, err := load()
		return err
	}
	return service.RunWithReadiness(service.Metadata{Name: "delivery-controller", Responsibility: "build, release, deploy and verify merged changes in the bound production environment",
		Consumes: []string{"merged-records"}, Produces: []string{"ai-sdlc.delivery-release/v1"}}, ready)
}

// runOperator runs an operator subcommand (quarantine.go, approval.go, drill.go) with
// the pod's own database credential and installed scope.
func runOperator(args []string) error {
	if os.Getenv("DATABASE_URL") == "" {
		return errors.New("dedicated delivery database credential required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := store.Open(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return errors.New("delivery database unavailable")
	}
	defer db.Close()
	repository := func() (string, error) {
		inst, err := load()
		return inst.Repository, err
	}
	if approvalCommand(args) {
		timeout, err := approvalTimeout()
		if err != nil {
			return err
		}
		return operateApproval(ctx, args, db, repository, timeout, os.Stdout)
	}
	if drillCommand(args) {
		scope := func() (string, []string, error) {
			inst, err := load()
			if err != nil {
				return "", nil, err
			}
			var modules []string
			for _, module := range inst.Delivery.Modules {
				modules = append(modules, module.Name)
			}
			return inst.Repository, modules, nil
		}
		return operateDrill(ctx, args, db, scope, os.Stdout)
	}
	return operate(ctx, args, db, repository, os.Stdout)
}

func main() {
	if operatorCommand(os.Args[1:]) || approvalCommand(os.Args[1:]) || drillCommand(os.Args[1:]) {
		if err := runOperator(os.Args[1:]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
