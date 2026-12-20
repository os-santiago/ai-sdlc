package verificationflow

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	delta "github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

const overlayBasePOM = `<project xmlns="http://maven.apache.org/POM/4.0.0">
  <modelVersion>4.0.0</modelVersion>
  <groupId>io.example</groupId>
  <artifactId>villains</artifactId>
  <version>1.0.0</version>
  <dependencies>
    <dependency>
      <groupId>org.apache.commons</groupId>
      <artifactId>commons-text</artifactId>
      <version>1.9</version>
    </dependency>
  </dependencies>
</project>
`

func overlayResolution() *OverlayResolution {
	return &OverlayResolution{Size: "2Gi", AccessMode: "ReadWriteOnce", Wait: 10 * time.Minute}
}

// overlayTrees builds the trees of a candidate that changes the base POM to
// candidatePOM, the way the controller does.
func overlayTrees(t *testing.T, v project.Verification, candidatePOM string) repositorytests.Trees {
	t.Helper()
	source := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("c", 40),
		Files: []workspacebundle.File{{Path: "pom.xml", Mode: 0o644, Data: []byte(overlayBasePOM)}}}
	candidate := source
	candidate.Files = []workspacebundle.File{{Path: "pom.xml", Mode: 0o644, Data: []byte(candidatePOM)}}
	d, err := delta.Build(source, candidate)
	if err != nil {
		t.Fatal(err)
	}
	trees, err := repositorytests.BuildTrees(source, d, v)
	if err != nil {
		t.Fatal(err)
	}
	return trees
}

func overlayVerification() project.Verification {
	v := dependencyVerification()
	v.Dependencies.OverlayPath = "/deps-overlay"
	return v
}

func TestOverlayRequestIsBuiltFromTheVersionChangesOnly(t *testing.T) {
	v := overlayVerification()
	trees := overlayTrees(t, v, strings.Replace(overlayBasePOM, "<version>1.9</version>", "<version>1.10.0</version>", 1))
	request, ok := overlayRequest(overlayResolution(), v, trees)
	if !ok {
		t.Fatal("no request")
	}
	baseKey, _ := treeDependencyKey(v, trees.Baseline)
	candidateKey, _ := treeDependencyKey(v, trees.Candidate)
	key, _ := project.DependencyOverlayKey(baseKey, candidateKey)
	if request != (podtransport.DependencyOverlayRequest{Key: key, Artifacts: "org.apache.commons:commons-text:1.10.0:jar", Size: "2Gi", AccessMode: "ReadWriteOnce"}) {
		t.Fatal(request)
	}
	// No request: resolution off, no overlayPath, a removed version only,
	// or a change that is not a version update (a harness change, refused
	// by the decision anyway).
	removed := strings.Replace(overlayBasePOM, "\n      <version>1.9</version>", "", 1)
	plugin := strings.Replace(overlayBasePOM, "<version>1.0.0</version>", "<version>1.0.1</version>", 1)
	for label, c := range map[string]struct {
		r   *OverlayResolution
		v   project.Verification
		pom string
	}{
		"off":            {nil, v, strings.Replace(overlayBasePOM, "1.9", "1.10.0", 1)},
		"no overlayPath": {overlayResolution(), dependencyVerification(), strings.Replace(overlayBasePOM, "1.9", "1.10.0", 1)},
		"removed":        {overlayResolution(), v, removed},
		"not a version":  {overlayResolution(), v, plugin},
	} {
		if _, ok := overlayRequest(c.r, c.v, overlayTrees(t, c.v, c.pom)); ok {
			t.Error("requested", label)
		}
	}
}

func TestOverlayBudgetLeavesTheRunsTheirDeadline(t *testing.T) {
	v := overlayVerification()
	now := time.Now()
	runs := time.Duration(0)
	for _, run := range repositorytests.RunNames() {
		runs = max(runs, time.Duration(repositorytests.DeadlineSeconds(run, v))*time.Second)
	}
	r := overlayResolution()
	if got := overlayBudget(r, v, now.Add(time.Hour), now); got != r.Wait {
		t.Fatal("configured wait", got)
	}
	expires := now.Add(runs + overlayReserve + 90*time.Second)
	if got := overlayBudget(r, v, expires, now); got != 90*time.Second {
		t.Fatal("expiry", got)
	}
	if got := overlayBudget(r, v, now.Add(runs), now); got > 0 {
		t.Fatal("no room", got)
	}
	if overlayBudget(nil, v, now.Add(time.Hour), now) != 0 {
		t.Fatal("off")
	}
}

type fakeOverlayAPI struct {
	sealedAfter int // checks before the claim reads sealed; -1 never
	checks      int
	requests    []podtransport.DependencyOverlayRequest
	requestErr  error
	states      []podtransport.DependencyOverlayRunState
	polls       int
}

func (f *fakeOverlayAPI) CheckDependencyOverlay(context.Context, string) error {
	f.checks++
	if f.sealedAfter >= 0 && f.checks > f.sealedAfter {
		return nil
	}
	return podtransport.ErrTransport
}

func (f *fakeOverlayAPI) RequestDependencyOverlay(_ context.Context, r podtransport.DependencyOverlayRequest) (string, error) {
	f.requests = append(f.requests, r)
	return "deps-overlay-" + r.Key[:32] + "-000000", f.requestErr
}

func (f *fakeOverlayAPI) DependencyOverlayRunState(context.Context, string) podtransport.DependencyOverlayRunState {
	f.polls++
	if len(f.states) == 0 {
		return podtransport.OverlayRunPending
	}
	state := f.states[0]
	if len(f.states) > 1 {
		f.states = f.states[1:]
	}
	return state
}

func TestResolveDependencyOverlayWaitsBoundedAndFailsSafe(t *testing.T) {
	defer func(poll time.Duration) { overlayPoll = poll }(overlayPoll)
	overlayPoll = time.Millisecond
	request := podtransport.DependencyOverlayRequest{Key: strings.Repeat("ab", 32), Artifacts: "a:b:2:jar", Size: "2Gi", AccessMode: "ReadWriteOnce"}
	claim := "deps-overlay-" + request.Key
	ok := func() error { return nil }
	stopped := func() error { return errors.New("stopped") }
	pending := podtransport.OverlayRunPending
	for label, c := range map[string]struct {
		api           *fakeOverlayAPI
		budget        time.Duration
		fence, renew  func() error
		want          string
		wantRequested bool
	}{
		// Already sealed by an earlier verification: no new run.
		"sealed":       {&fakeOverlayAPI{sealedAfter: 0}, time.Minute, ok, ok, claim, false},
		"sealed later": {&fakeOverlayAPI{sealedAfter: 3}, time.Minute, ok, ok, claim, true},
		"run failed":   {&fakeOverlayAPI{sealedAfter: -1, states: []podtransport.DependencyOverlayRunState{pending, podtransport.OverlayRunFailed}}, time.Minute, ok, ok, "", true},
		// A successful run whose claim does not read sealed gives none.
		// A successful run whose claim never reads sealed gives none, at the
		// end of the budget; a run that yielded to another run of the key
		// (busy) succeeds too, and the claim that run seals later is used.
		"run succeeded unsealed": {&fakeOverlayAPI{sealedAfter: -1, states: []podtransport.DependencyOverlayRunState{podtransport.OverlayRunSucceeded}}, 50 * time.Millisecond, ok, ok, "", true},
		"busy then sealed":       {&fakeOverlayAPI{sealedAfter: 6, states: []podtransport.DependencyOverlayRunState{podtransport.OverlayRunSucceeded}}, time.Minute, ok, ok, claim, true},
		"run succeeded sealed":   {&fakeOverlayAPI{sealedAfter: 2, states: []podtransport.DependencyOverlayRunState{podtransport.OverlayRunSucceeded}}, time.Minute, ok, ok, claim, true},
		"timeout":                {&fakeOverlayAPI{sealedAfter: -1}, 50 * time.Millisecond, ok, ok, "", true},
		"no budget":              {&fakeOverlayAPI{sealedAfter: -1}, 0, ok, ok, "", false},
		"refused":                {&fakeOverlayAPI{sealedAfter: -1, requestErr: podtransport.ErrPermission}, time.Minute, ok, ok, "", true},
		// No request without current authority, and the wait ends when the
		// claim cannot be renewed.
		"fence":   {&fakeOverlayAPI{sealedAfter: -1}, time.Minute, stopped, ok, "", false},
		"renewal": {&fakeOverlayAPI{sealedAfter: 5}, time.Minute, ok, stopped, "", true},
	} {
		started := time.Now()
		got := resolveDependencyOverlay(context.Background(), c.api, request, c.budget, c.fence, c.renew)
		if got != c.want || (len(c.api.requests) == 1) != c.wantRequested || len(c.api.requests) > 1 {
			t.Errorf("%s: claim %q, requests %d", label, got, len(c.api.requests))
		}
		if c.wantRequested && c.api.requestErr == nil && c.api.requests[0] != request {
			t.Error(label, "request changed", c.api.requests[0])
		}
		if label == "busy then sealed" && c.api.polls != 1 {
			t.Error(label, "the run was read again after it finished", c.api.polls)
		}
		if time.Since(started) > 10*time.Second {
			t.Error(label, "unbounded")
		}
	}
	// An invalid request is never sent.
	api := &fakeOverlayAPI{sealedAfter: -1}
	bad := request
	bad.Artifacts = "a:b:2-SNAPSHOT:jar"
	if resolveDependencyOverlay(context.Background(), api, bad, time.Minute, ok, ok) != "" || api.checks+len(api.requests) != 0 {
		t.Fatal("invalid request used")
	}
	// The caller's context bounds the wait too.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	api = &fakeOverlayAPI{sealedAfter: -1}
	if resolveDependencyOverlay(ctx, api, request, time.Minute, ok, ok) != "" {
		t.Fatal("cancelled wait returned an overlay")
	}
}

func TestParseOverlayResolution(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(k string) string { return values[k] }
	}
	enabled := map[string]string{"AI_SDLC_DEPENDENCY_OVERLAY": "resolve", "AI_SDLC_DEPENDENCY_OVERLAY_SIZE": "2Gi",
		"AI_SDLC_DEPENDENCY_OVERLAY_ACCESS_MODE": "ReadWriteOnce", "AI_SDLC_DEPENDENCY_OVERLAY_WAIT_SECONDS": "600"}
	r, err := ParseOverlayResolution(env(enabled))
	if err != nil || *r != (OverlayResolution{Size: "2Gi", AccessMode: "ReadWriteOnce", Wait: 10 * time.Minute}) {
		t.Fatal(r, err)
	}
	for _, off := range []string{"", "false"} {
		if r, err := ParseOverlayResolution(env(map[string]string{"AI_SDLC_DEPENDENCY_OVERLAY": off})); r != nil || err != nil {
			t.Fatal("off", off, r, err)
		}
	}
	for key, bad := range map[string]string{"AI_SDLC_DEPENDENCY_OVERLAY": "true", "AI_SDLC_DEPENDENCY_OVERLAY_SIZE": "1024Mi",
		"AI_SDLC_DEPENDENCY_OVERLAY_ACCESS_MODE": "ReadWriteOncePod", "AI_SDLC_DEPENDENCY_OVERLAY_STORAGE_CLASS": "Bad",
		"AI_SDLC_DEPENDENCY_OVERLAY_WAIT_SECONDS": "1801"} {
		values := map[string]string{}
		for k, v := range enabled {
			values[k] = v
		}
		values[key] = bad
		if r, err := ParseOverlayResolution(env(values)); r != nil || err == nil {
			t.Error("accepted", key, bad)
		}
	}
	for _, seconds := range []string{"", "59", "x", "18446744074", "-600"} {
		values := map[string]string{}
		for k, v := range enabled {
			values[k] = v
		}
		values["AI_SDLC_DEPENDENCY_OVERLAY_WAIT_SECONDS"] = seconds
		if _, err := ParseOverlayResolution(env(values)); err == nil {
			t.Error("accepted wait", seconds)
		}
	}
}

// A property version update (issue #1073) requests the overlay of every
// dependency that reads the property, like a literal one.
func TestOverlayRequestCoversPropertyVersionUpdates(t *testing.T) {
	v := overlayVerification()
	base := strings.Replace(overlayBasePOM, "<version>1.9</version>", "<version>${commons-text.version}</version>", 1)
	base = strings.Replace(base, "<dependencies>", "<properties>\n    <commons-text.version>1.9</commons-text.version>\n  </properties>\n  <dependencies>", 1)
	source := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("c", 40),
		Files: []workspacebundle.File{{Path: "pom.xml", Mode: 0o644, Data: []byte(base)}}}
	candidate := source
	candidate.Files = []workspacebundle.File{{Path: "pom.xml", Mode: 0o644, Data: []byte(strings.Replace(base, ">1.9<", ">1.10.0<", 1))}}
	d, err := delta.Build(source, candidate)
	if err != nil {
		t.Fatal(err)
	}
	trees, err := repositorytests.BuildTrees(source, d, v)
	if err != nil {
		t.Fatal(err)
	}
	request, ok := overlayRequest(overlayResolution(), v, trees)
	if !ok || request.Artifacts != "org.apache.commons:commons-text:1.10.0:jar" {
		t.Fatal(request, ok)
	}
}

// A platform version move (issue #1499) requests the BOM and the plugin and
// carries the candidate POM's dependency list (never the POM), so the
// overlay resolves what the new platform manages; two such POMs carry none
// (the safe side).
func TestOverlayRequestCarriesThePlatformDependencies(t *testing.T) {
	v := overlayVerification()
	pom, err := os.ReadFile("../project/testdata/otel-example-quarkus-pom.xml")
	if err != nil {
		t.Fatal(err)
	}
	moved := []byte(strings.Replace(string(pom), "<quarkus.version>3.32.1<", "<quarkus.version>3.33.5<", 1))
	build := func(paths ...string) repositorytests.Trees {
		source := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("c", 40)}
		candidate := source
		for _, p := range paths {
			source.Files = append(source.Files, workspacebundle.File{Path: p, Mode: 0o644, Data: pom})
			candidate.Files = append(candidate.Files, workspacebundle.File{Path: p, Mode: 0o644, Data: moved})
		}
		d, err := delta.Build(source, candidate)
		if err != nil {
			t.Fatal(err)
		}
		trees, err := repositorytests.BuildTrees(source, d, v)
		if err != nil {
			t.Fatal(err)
		}
		return trees
	}
	request, ok := overlayRequest(overlayResolution(), v, build("pom.xml"))
	if want, _ := project.PlatformDependencies(moved); !ok || want == "" ||
		request.Artifacts != "io.quarkus.platform:quarkus-bom:3.33.5:pom\nio.quarkus.platform:quarkus-maven-plugin:3.33.5:jar" ||
		request.PlatformDependencies != want || !strings.HasPrefix(want, "bom:io.quarkus.platform:quarkus-bom:3.33.5\n") {
		t.Fatal(request.Artifacts, request.PlatformDependencies, ok)
	}
	request, ok = overlayRequest(overlayResolution(), v, build("a/pom.xml", "b/pom.xml"))
	if !ok || request.PlatformDependencies != "" {
		t.Fatal("two platform POMs carried one", ok)
	}
	// A literal dependency bump carries no POM.
	request, ok = overlayRequest(overlayResolution(), v, overlayTrees(t, v, strings.Replace(overlayBasePOM, "<version>1.9</version>", "<version>1.10.0</version>", 1)))
	if !ok || request.PlatformDependencies != "" {
		t.Fatal("literal bump carried a dependency list", ok)
	}
}

// An advised dependency override (issue #1531) resolves the added BOM's POM
// and the candidate's BOM imports in order, the override first.
func TestOverlayRequestCoversAnAdvisedOverride(t *testing.T) {
	v := overlayVerification()
	pom, err := os.ReadFile("../project/testdata/otel-example-quarkus-pom.xml")
	if err != nil {
		t.Fatal(err)
	}
	platform := "<dependency>\n                <groupId>io.quarkus.platform</groupId>"
	entry := "<dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-bom</artifactId><version>1.67.0</version><type>pom</type><scope>import</scope></dependency>\n            "
	moved := []byte(strings.Replace(string(pom), platform, entry+platform, 1))
	source := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("c", 40), Files: []workspacebundle.File{{Path: "pom.xml", Mode: 0o644, Data: pom}}}
	candidate := source
	candidate.Files = []workspacebundle.File{{Path: "pom.xml", Mode: 0o644, Data: moved}}
	d, err := delta.Build(source, candidate)
	if err != nil {
		t.Fatal(err)
	}
	override, ok := project.ParseAdvisedOverride("<!-- ai-sdlc-advised-override: pom.xml io.opentelemetry:opentelemetry-bom:1.67.0 -->")
	if !ok {
		t.Fatal("marker")
	}
	trees, err := repositorytests.BuildTreesWith(source, d, v, &override)
	if err != nil {
		t.Fatal(err)
	}
	request, ok := overlayRequest(overlayResolution(), v, trees)
	if !ok || request.Artifacts != "io.opentelemetry:opentelemetry-bom:1.67.0:pom" ||
		!strings.HasPrefix(request.PlatformDependencies, "bom:io.opentelemetry:opentelemetry-bom:1.67.0\nbom:io.quarkus.platform:quarkus-bom:3.32.1\n") {
		t.Fatal(request, ok)
	}
	// Without the marker the change is no version update: no request.
	if trees, err = repositorytests.BuildTrees(source, d, v); err != nil {
		t.Fatal(err)
	}
	if _, ok := overlayRequest(overlayResolution(), v, trees); ok {
		t.Fatal("requested without the override")
	}
}

func TestIssueOverrideReadsOnlyOneExactMarker(t *testing.T) {
	line := "<!-- ai-sdlc-advised-override: pom.xml io.opentelemetry:opentelemetry-bom:1.67.0 -->"
	if o := issueOverride("Fix it.\n\n" + line + "\n"); o == nil || *o != (project.AdvisedOverride{Manifest: "pom.xml", GroupID: "io.opentelemetry", ArtifactID: "opentelemetry-bom", Version: "1.67.0"}) {
		t.Fatal(o)
	}
	for _, body := range []string{"", "Fix it.", line + "\n" + line, "`" + line + "`"} {
		if o := issueOverride(body); o != nil {
			t.Fatal(body, o)
		}
	}
}
