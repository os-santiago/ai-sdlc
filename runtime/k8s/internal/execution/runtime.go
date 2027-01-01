package execution

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidateformat"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/steptrace"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// RuntimeConfig is installation-owned. It cannot contain shell commands,
// credentials, arbitrary mounts or a forge publication capability.
type RuntimeConfig struct {
	Version   string           `json:"version"`
	Profile   executor.Profile `json:"profile"`
	ADev      string           `json:"aDev"`
	Placement Placement        `json:"placement"`
	Model     ModelPolicy      `json:"model"`
}

func ReadBounded(path string, limit int64) ([]byte, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, ErrAuthority
	}
	defer f.Close()
	b, e := io.ReadAll(io.LimitReader(f, limit+1))
	if e != nil || len(b) == 0 || int64(len(b)) > limit {
		return nil, ErrAuthority
	}
	return b, nil
}
func LoadRuntime(path string) (RuntimeConfig, []byte, error) {
	var c RuntimeConfig
	b, e := ReadBounded(path, 128*1024)
	if e != nil || authority.DecodeStrict(b, &c) != nil || c.Version != "ai-sdlc.candidate-runtime/v1" || !c.Model.valid() || len(c.ADev) == 0 || len(c.ADev) > 65536 {
		return c, nil, ErrAuthority
	}
	profile, _ := json.Marshal(c.Profile)
	if _, e = executor.ParseProfile(profile, workspacebundle.Digest(profile)); e != nil || c.Profile.ADevSHA256 != workspacebundle.Digest([]byte(c.ADev)) {
		return c, nil, ErrAuthority
	}
	if c.Placement.Namespace != "ai-sdlc-executors" || c.Profile.Model != "codex-cli" || executor.ValidatePlacement(c.Placement.Namespace, c.Placement.WorkerImage, c.Placement.MailboxImage) != nil || (c.Placement.RuntimeClass != "" && !executor.ValidRuntimeClass(c.Placement.RuntimeClass)) {
		return c, nil, ErrAuthority
	}
	// Immutable placement identities are checked before any queue operation.
	return c, profile, nil
}

// Runtime polls only durable requests received by the signed worker inbox.
// It has no externally callable run/claim/advance endpoint and no retry/adoption.
type Runtime struct {
	SourceCache                                                 *sourcefetch.Cache
	Component                                                   *bootstrap.Component
	ConfigPath, IntakePath, TokenPath, CAPath, GatewayTokenPath string
	APIServer, ProviderEndpoint                                 string
	ProviderTimeoutSeconds                                      int
	// AdoptGatewayProfile admits the model only when the timeout the gateway
	// derived from its startup benchmark fits the call window and
	// ProviderTimeoutSeconds. No work is claimed until that profile exists.
	AdoptGatewayProfile bool
}

func (r Runtime) PollOnce(ctx context.Context) (string, error) {
	if r.Component == nil || r.Component.DB == nil || r.Component.Name != "worker" {
		return "", ErrAuthority
	}
	config, _, err := LoadRuntime(r.ConfigPath)
	if err != nil {
		return "", err
	}
	// The poll covers preparation and the whole executor lifecycle; it grows
	// with the reviewed generation budget and the repository's toolchain
	// start exactly like the signed command.
	start := 0
	if p, _, e := r.Component.Authority(); e == nil {
		start = StartSecondsFor(p.Repository, p.ProjectSHA256)
	}
	ctx, cancel := context.WithTimeout(ctx, CommandLifetime(config.Profile.MaxSeconds, start))
	defer cancel()
	original, _ := json.Marshal(config)
	load := func(ctx context.Context) (PreparationInputs, Placement, error) {
		p, _, e := r.Component.Authority()
		if e != nil || !bootstrap.CandidateAutonomy(p) || p.Freeze {
			return PreparationInputs{}, Placement{}, ErrAuthority
		}
		current, raw, e := LoadRuntime(r.ConfigPath)
		sealed, _ := json.Marshal(current)
		if e != nil || workspacebundle.Digest(sealed) != workspacebundle.Digest(original) || ctx.Err() != nil {
			return PreparationInputs{}, Placement{}, ErrAuthority
		}
		cfg, e := intake.LoadConfig(r.IntakePath, p.Repository)
		if e != nil {
			return PreparationInputs{}, Placement{}, ErrAuthority
		}
		return PreparationInputs{Policy: p, Intake: cfg, Profile: raw, ADev: []byte(current.ADev), Model: current.Model}, current.Placement, nil
	}
	// Credentials stay outside the executor Pod and are never placed in artifacts.
	token, e := ReadBounded(r.TokenPath, 8192)
	if e != nil {
		return "", e
	}
	ca, e := ReadBounded(r.CAPath, 65536)
	if e != nil {
		return "", e
	}
	client, e := podtransport.NewClient(podtransport.Config{APIServer: r.APIServer, CA: ca, BearerToken: string(token), TokenFile: r.TokenPath})
	if e != nil {
		return "", ErrAuthority
	}
	// Terminal cleanup runs even if new work is frozen or the model is unavailable.
	if e = r.Component.DB.ExpireQueuedExecutions(ctx); e != nil {
		return "", e
	}
	if e = r.Component.DB.ExpireExecutionClaims(ctx); e != nil {
		return "", e
	}
	cleanup, e := r.Component.DB.NextExecutionCleanup(ctx)
	if e != nil {
		return "", e
	}
	if cleanup.RequestID != "" {
		removed := client.CleanupAcknowledged(ctx, cleanup.Namespace, cleanup.PodName, cleanup.ConfigName, cleanup.PodUID, cleanup.ConfigUID) == nil
		if e = r.Component.DB.FinishExecutionCleanup(ctx, cleanup, removed); e != nil || !removed {
			return "cleanup-pending", ErrAuthority
		}
	}
	blocked, e := r.Component.DB.ExecutionCleanupBlocked(ctx)
	if e != nil || blocked {
		return "cleanup-uncertain", ErrAuthority
	}
	if _, _, e = load(ctx); e != nil {
		return "", e
	}
	if os.Getenv("AI_SDLC_RUNTIME_MODE") == "verification" {
		sent, e := HandoffCandidate(ctx, r.Component.DB, func() (authority.Policy, authority.Identity, intake.Config, string, error) {
			v, _, e := load(ctx)
			if e != nil {
				return authority.Policy{}, authority.Identity{}, intake.Config{}, "", e
			}
			p, i, e := r.Component.Authority()
			if e != nil || p.Revision() != v.Policy.Revision() {
				return authority.Policy{}, authority.Identity{}, intake.Config{}, "", ErrAuthority
			}
			return p, i, v.Intake, workspacebundle.Digest(v.Profile), nil
		})
		if e != nil {
			return "verification-handoff-stopped", e
		}
		if sent {
			return "verification-dispatched", nil
		}
	}
	// Cleanup and handoff above always run; only claiming new work and
	// creating pods require the sandbox class, checked with this poll's
	// sealed configuration and client so the verified class is the one used.
	// An unknown class (a transient API failure) refuses the claim too; it
	// is only named differently. The class is checked before the model
	// gateway and its benchmark, so a missing class costs no gateway probes.
	admission, e := client.CheckRuntimeClass(ctx, config.Placement.SandboxRuntimeClass())
	if e != nil {
		return sandboxState(e), podtransport.WithRuntimeClassReason(ControllerError{"sandbox-runtime-class"}, e)
	}
	provider, e := r.gateway()
	if e != nil || provider.CheckGateway(ctx) != nil {
		return "", ErrAuthority
	}
	if provider, e = r.benchmarked(ctx, provider, config.Profile.CallWindow()); e != nil {
		return "model-gateway-profile-unavailable-or-unfit", ErrAuthority
	}
	id, e := r.Component.DB.NextExecution(ctx)
	if e != nil || id == "" {
		return "", e
	}
	ready := func() (authority.Policy, intake.Config, error) { v, _, e := load(ctx); return v.Policy, v.Intake, e }
	cache := r.SourceCache
	if cache == nil {
		cache = sourcefetch.NewCache()
	}
	source, e := acquireQueuedSource(ctx, r.Component.DB, func(ctx context.Context) (PreparationInputs, error) { v, _, e := load(ctx); return v, e }, id, cache.Fetch)
	if e != nil {
		return "source-deferred", e
	}
	claim, e := Claim(ctx, r.Component.DB, ready, id)
	if e != nil {
		return claimRefusal(ctx, r.Component.DB, id, e)
	}
	prep, e := prepare(ctx, r.Component.DB, func(ctx context.Context) (PreparationInputs, error) { v, _, e := load(ctx); return v, e }, claim, func(ctx context.Context, repository, sha string) (workspacebundle.Bundle, error) {
		if ctx.Err() != nil || repository != source.repository || sha != source.bundle.SourceSHA {
			return workspacebundle.Bundle{}, ErrAuthority
		}
		return source.bundle, nil
	})
	if e != nil {
		return "stopped", e
	}
	record, e := RunController(ctx, r.Component.DB, load, prep, client, admission, provider, func(ctx context.Context) (ModelPolicy, error) { _, _, e := load(ctx); return config.Model, e })
	if e != nil {
		return "stopped", e
	}
	return capturedState(record), nil
}

// capturedState is the worker's log line for a captured candidate: the
// generation end marker (step-budget, time-budget, livelock, model-failure or
// unbuilt-final-edit) and the step trace summary (steptrace attribute form),
// both evaluation data only; the candidate goes through the same gates.
func capturedState(record store.CandidateRecord) string {
	state := "candidate-captured"
	switch record.GenerationEnded {
	case candidate.GenerationEndedStepBudget, candidate.GenerationEndedTimeBudget, candidate.GenerationEndedLivelock, candidate.GenerationEndedModelFailure,
		candidate.GenerationEndedUnbuiltFinalEdit:
		state += " generationEnded=" + record.GenerationEnded
	}
	if trace, err := steptrace.DecodeRecord(record.Trace); err == nil {
		state += " trace=" + trace.Counts().Attribute()
	}
	// The format step's evidence (issue #1512): enumerated outcome and
	// reason and a file count only, never a path or formatter output.
	if format, err := candidateformat.DecodeEvidence([]byte(record.Format)); err == nil {
		state += " format=" + format.Outcome
		if format.Reason != "" {
			state += "/" + format.Reason
		}
		state += " formatFiles=" + strconv.Itoa(format.Files)
	}
	return state
}

// sandboxState names a poll refused before its claim by the class check.
func sandboxState(e error) string {
	if podtransport.RuntimeClassUnknown(e) {
		return "sandbox-runtime-class-unknown"
	}
	return "sandbox-runtime-class-unavailable"
}

// Ready observes prerequisites only; it never claims work or invokes a model.
func (r Runtime) Ready(ctx context.Context) error {
	if _, _, e := LoadRuntime(r.ConfigPath); e != nil {
		return ErrAuthority
	}
	blocked, e := r.Component.DB.ExecutionCleanupBlocked(ctx)
	if e != nil || blocked {
		return ErrAuthority
	}
	provider, e := r.gateway()
	if e != nil {
		return ErrAuthority
	}
	return provider.CheckGateway(ctx)
}

// CheckSandbox observes, read-only, that the installed sandbox RuntimeClass
// exists. The worker is not ready and claims no work until it does. It
// returns the class name it read (the gate's identity), even when the read
// failed; "" when the configuration could not be loaded.
func (r Runtime) CheckSandbox(ctx context.Context) (string, error) {
	config, _, e := LoadRuntime(r.ConfigPath)
	if e != nil {
		return "", ErrAuthority
	}
	name := config.Placement.SandboxRuntimeClass()
	token, e := ReadBounded(r.TokenPath, 8192)
	if e != nil {
		return name, ErrAuthority
	}
	ca, e := ReadBounded(r.CAPath, 65536)
	if e != nil {
		return name, ErrAuthority
	}
	client, e := podtransport.NewClient(podtransport.Config{APIServer: r.APIServer, CA: ca, BearerToken: string(token), TokenFile: r.TokenPath})
	if e != nil {
		return name, ErrAuthority
	}
	_, e = client.CheckRuntimeClass(ctx, name)
	return name, e
}

// benchmarked admits the model when the gateway's measured timeout fits.
// The measured upstream timeout must also fit the profile's per-call window:
// the broker stops 15 s before the window ends, so a slower model would only
// produce uncertain calls. Such a worker claims no work (fail closed). The
// measurement admits the model; it does not shorten each call, which keeps
// the installation's upstream ceiling (the gateway applies the same ceiling).
func (r Runtime) benchmarked(ctx context.Context, provider *modelbroker.Provider, window time.Duration) (*modelbroker.Provider, error) {
	if !r.AdoptGatewayProfile {
		return provider, nil
	}
	seconds, e := provider.GatewayProfile(ctx)
	if e != nil || r.ProviderTimeoutSeconds == 0 || seconds+30 > r.ProviderTimeoutSeconds || time.Duration(seconds+20)*time.Second > window {
		return nil, ErrAuthority
	}
	return r.gateway()
}

func (r Runtime) gateway() (*modelbroker.Provider, error) {
	secret, e := ReadBounded(r.GatewayTokenPath, 512)
	if e != nil {
		return nil, e
	}
	endpoint := r.ProviderEndpoint
	if endpoint == "" {
		endpoint = "http://127.0.0.1:8787/v1/chat/completions"
	}
	return modelbroker.NewProvider(modelbroker.ProviderConfig{Endpoint: endpoint, BearerToken: string(secret), AllowLoopbackHTTP: true, TimeoutSeconds: r.ProviderTimeoutSeconds})
}

// claimRefusal maps a refused Claim to the poll state. Repository-wide stale
// or unobservable evidence is not a revocation: the request stays queued,
// within its own expiry (#1286). Anything else, including one issue's stale
// observation while intake scans are healthy, retires the request so it does
// not hold the global queue head.
func claimRefusal(ctx context.Context, db *store.DB, id string, e error) (string, error) {
	if RetainQueued(e) {
		if errors.Is(e, ErrSnapshotStale) {
			return "source-deferred", ControllerError{"source-preflight-snapshot-stale"}
		}
		return "source-deferred", ControllerError{"source-preflight-authority"}
	}
	_ = db.RejectQueuedExecution(ctx, id)
	return "rejected", ErrAuthority
}
