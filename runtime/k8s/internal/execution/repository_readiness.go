package execution

import (
	"context"
	"encoding/json"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/platform/bootstrap"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	repositoryreadiness "github.com/os-santiago/ai-sdlc/runtime/k8s/internal/readiness"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/tektontasks"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// readinessPoll is how often a readiness run polls its PipelineRun.
const readinessPoll = 10 * time.Second

// PollReadiness runs at most one repository readiness attempt
// (internal/readiness, docs/operations/repository-readiness.md) for the
// policy's repository: it claims the newest due record, runs the reviewed
// catalog's maven-build-test on the base revision under the installation's
// sandbox RuntimeClass, the same one build_test calls use, and records the
// named result. It runs only under the authority that allows candidate work
// (not frozen), and re-checks that the policy and the sealed runtime
// configuration are unchanged before each run. It uses no model.
func (r Runtime) PollReadiness(ctx context.Context) (repositoryreadiness.Report, bool, error) {
	if r.Component == nil || r.Component.DB == nil || r.Component.Name != "worker" {
		return repositoryreadiness.Report{}, false, ErrAuthority
	}
	config, _, err := LoadRuntime(r.ConfigPath)
	if err != nil {
		return repositoryreadiness.Report{}, false, err
	}
	policy, _, err := r.Component.Authority()
	if err != nil || !bootstrap.CandidateAutonomy(policy) || policy.Freeze {
		return repositoryreadiness.Report{}, false, nil
	}
	m, ok := project.Bound(policy.Repository, policy.ProjectSHA256)
	if !ok || !repositoryreadiness.Applies(m) {
		return repositoryreadiness.Report{}, false, nil
	}
	runtimeClass := config.Placement.SandboxRuntimeClass()
	if !executor.ValidRuntimeClass(runtimeClass) {
		return repositoryreadiness.Report{}, false, ErrAuthority
	}
	original, _ := json.Marshal(config)
	revision := policy.Revision()
	authorized := func(ctx context.Context) error {
		current, _, e := r.Component.Authority()
		if e != nil || current.Revision() != revision || current.Freeze || !bootstrap.CandidateAutonomy(current) || ctx.Err() != nil {
			return ErrAuthority
		}
		sealed, _, e := LoadRuntime(r.ConfigPath)
		raw, _ := json.Marshal(sealed)
		if e != nil || workspacebundle.Digest(raw) != workspacebundle.Digest(original) {
			return ErrAuthority
		}
		return nil
	}
	cluster := func() (tektontasks.Cluster, error) {
		token, e := ReadBounded(r.TokenPath, 8192)
		if e != nil {
			return nil, e
		}
		ca, e := ReadBounded(r.CAPath, 65536)
		if e != nil {
			return nil, e
		}
		client, e := podtransport.NewClient(podtransport.Config{APIServer: r.APIServer, CA: ca, BearerToken: string(token)})
		if e != nil {
			return nil, ErrAuthority
		}
		return client.TektonCluster()
	}
	runner := repositoryreadiness.Runner{Journal: r.Component.DB, Repository: policy.Repository, Manifest: m, Cluster: cluster,
		RuntimeClass: runtimeClass, Poll: readinessPoll, Authorized: authorized}
	return runner.Step(ctx)
}
