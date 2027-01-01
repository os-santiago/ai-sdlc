package execution

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidateformat"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// The format step (issue #1512). A manifest may declare a deterministic
// formatter (verification.format). After the generation's workspace is
// exported, and before it is captured, the controller runs that formatter on
// the exported tree in one offline pod in the verifier namespace: the
// verification image, the same sealed dependency cache, the same resource
// bounds and the sandbox RuntimeClass (repositorytests.RunFormat). Capture
// then keeps the formatter's output only when candidateformat.Apply accepts
// it, and builds the candidate delta from that tree. So the candidate the
// verifier, the reviewer and the publication see is exactly one tree: a
// formatting-only deviation never spends an attempt or a repair, and nothing
// downstream can tell a formatted tree from a generated one except the
// evidence (store.CandidateRecord.Format and the worker's capture line).
//
// The step is fail-safe for the platform's own failures: a pod that cannot
// run, a formatter timeout or invalid result, a missing dependency cache, too
// little claim time or an output that breaks a rule leaves the candidate
// exactly as generated, with the reason in the evidence, and never spends a
// model call. A formatter that exits nonzero is the exception (issue #1831):
// it refused the candidate's tree, typically a file it cannot parse, so
// capture refuses the candidate as format-failed instead of handing it to
// verification unformatted and unnoticed. Manifests
// without a format section run exactly as before and record nothing.

// FormatInstallationEnv names the worker variable that enables format pods.
// The installation grants the execution controller its verifier-namespace
// Role only with it (chart value candidate.formatStep); without it a manifest
// with a format section records the step as skipped (installation).
const FormatInstallationEnv = "AI_SDLC_CANDIDATE_FORMAT"

// formatInstalled reports whether the installation enables format pods.
func formatInstalled() bool { return os.Getenv(FormatInstallationEnv) == "pods" }

// formatMinimum is the least claim time, before capture's own bound, a format
// run starts with: both formatter timeouts and two minutes for the pod's
// start and import. Every wait of the run is also cut at that bound, so a
// slow start ends the run as skipped (infrastructure) and never costs the
// capture its margin; FormatSeconds is the pod's own worst case.
func formatMinimum(v project.Verification) time.Duration {
	if v.Format == nil {
		return 0
	}
	return time.Duration(2*v.Format.TimeoutSeconds+120) * time.Second
}

// formatCleanupBound bounds the deletion of a format pod and its settings.
const formatCleanupBound = 25 * time.Second

// formatLeftover is a format run's acknowledged resources not yet deleted.
type formatLeftover struct {
	run               podtransport.RunCleanup
	podUID, configUID string
}

// maxFormatLeftovers bounds the failed deletions a controller keeps.
const maxFormatLeftovers = 64

// formatLeftovers keeps the resources whose deletion failed (the
// ConfigMap has no owner, and a failed pod outlives its deadline as an
// object), so the controller retries them after each later run's own.
var formatLeftovers leftoverSet

type leftoverSet struct {
	mu      sync.Mutex
	pending []formatLeftover
}

// clean deletes current, then the kept leftovers, within ctx; what fails
// is kept, at most maxFormatLeftovers of it.
func (s *leftoverSet) clean(ctx context.Context, current formatLeftover) {
	s.mu.Lock()
	queue := append([]formatLeftover{current}, s.pending...)
	s.pending = nil
	s.mu.Unlock()
	var failed []formatLeftover
	for _, l := range queue {
		if l.podUID != "" && l.run.DeletePod(ctx, l.podUID) == nil {
			l.podUID = ""
		}
		if l.configUID != "" && l.run.DeleteConfig(ctx, l.configUID) == nil {
			l.configUID = ""
		}
		if l.podUID != "" || l.configUID != "" {
			failed = append(failed, l)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = append(failed, s.pending...)
	if n := len(s.pending); n > maxFormatLeftovers {
		s.pending = s.pending[:maxFormatLeftovers]
	}
}

// errFormatDependencies is a manifest dependency cache that is not sealed for
// the base tree.
var errFormatDependencies = errors.New("format dependency cache unavailable")

// formatRequest is one format run: the exported tree, the original base it
// is compared with, and the manifest the authorizing policy binds.
type formatRequest struct {
	Manifest   project.Manifest
	Source     workspacebundle.Bundle
	Tree       workspacebundle.Bundle
	TreeSHA256 string
	WorkItemID string
	RequestID  string
	Deadline   time.Time
}

// formatter runs a manifest's formatter on an exported tree.
type formatter interface {
	format(ctx context.Context, r formatRequest) (candidateformat.Result, error)
}

// formatAttempt is the outcome of the format run, decided at capture: the
// tree it ran on, and either the runner's result or the reason it was
// skipped.
type formatAttempt struct {
	tree   string
	result candidateformat.Result
	skip   string
}

// apply decides the attempt for the capture's tree. A tree other than the
// one the formatter ran on is never formatted.
func (a *formatAttempt) apply(m project.Manifest, source, tree workspacebundle.Bundle) (workspacebundle.Bundle, candidateformat.Evidence) {
	// A skip is decided first: an external review repair's capture drops
	// its declaration, so its tree never matches the exported one.
	if a.skip != "" {
		return tree, candidateformat.Skip(tree, a.skip)
	}
	if digest, err := tree.TreeDigest(); err != nil || digest != a.tree {
		return tree, candidateformat.Skip(tree, candidateformat.SkipCandidateInvalid)
	}
	return candidateformat.Apply(m, source, tree, a.result)
}

// formatCandidate runs the manifest's formatter on the exported workspace
// before capture, within reserve (the instant capture's own bound starts).
// It returns nil when the bound manifest declares no formatter or the export
// carries no change capture would keep; otherwise an attempt that capture
// decides (formatAttempt.apply).
func (l *Lifecycle) formatCandidate(ctx context.Context, exported []byte, reserve time.Time) *formatAttempt {
	var a struct {
		Repository     string          `json:"repository"`
		WorkItemID     string          `json:"workItemId"`
		ExternalReview json.RawMessage `json:"externalReview"`
	}
	if l == nil || json.Unmarshal(l.prepared.assignment, &a) != nil {
		return nil
	}
	m, ok := project.Bound(a.Repository, l.prepared.projectSHA256)
	if !ok || m.Verification == nil || m.Verification.Format == nil || l.Unchanged(exported) {
		return nil
	}
	tree, err := workspacebundle.Decode(exported)
	if err != nil {
		return nil // capture refuses the bundle itself
	}
	digest, err := tree.TreeDigest()
	if err != nil {
		return nil
	}
	attempt := &formatAttempt{tree: digest}
	source, err := workspacebundle.Decode(l.prepared.originalSource)
	switch {
	case err != nil:
		attempt.skip = candidateformat.SkipCandidateInvalid
	case a.ExternalReview != nil:
		// An external review repair carries its declaration in the tree and
		// is scoped to the round's items; it is not reformatted.
		attempt.skip = candidateformat.SkipExternalReview
	case l.formatter == nil:
		attempt.skip = candidateformat.SkipInstallation
	case time.Until(reserve) < formatMinimum(*m.Verification)+formatCleanupBound:
		attempt.skip = candidateformat.SkipTime
	}
	if attempt.skip != "" {
		return attempt
	}
	// The run ends formatCleanupBound before reserve, so its deletions end
	// by reserve and never cost the capture its margin.
	end := reserve.Add(-formatCleanupBound)
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	result, err := l.formatter.format(ctx, formatRequest{Manifest: m, Source: source, Tree: tree, TreeSHA256: digest, WorkItemID: a.WorkItemID, RequestID: l.durable.Claim.ID, Deadline: end})
	switch {
	case errors.Is(err, errFormatDependencies):
		attempt.skip = candidateformat.SkipDependencies
	case err != nil:
		attempt.skip = candidateformat.SkipInfrastructure
	default:
		attempt.result = result
	}
	return attempt
}

// podFormatter runs the format pod in the verifier namespace.
type podFormatter struct {
	client    *podtransport.Client
	admission podtransport.RuntimeClassAdmission
	placement Placement
}

// FormatID names one format run: the execution request and the exported
// tree, so a run is never confused with another request's or tree's.
func FormatID(requestID, treeSHA256 string) string {
	return "format-" + workspacebundle.Digest([]byte(requestID+"\x00"+treeSHA256))
}

func (f podFormatter) format(ctx context.Context, r formatRequest) (result candidateformat.Result, err error) {
	v := *r.Manifest.Verification
	cache := ""
	if v.Dependencies != nil {
		// The base tree's sealed cache, the one every verification run of
		// this candidate mounts.
		files := make([]project.DependencyFile, 0, len(r.Source.Files))
		for _, file := range r.Source.Files {
			files = append(files, project.DependencyFile{Path: file.Path, Data: file.Data})
		}
		key, ok := v.DependencyKey(files)
		if !ok || f.client.CheckDependencyCache(ctx, key) != nil {
			return result, errFormatDependencies
		}
		cache = project.DependencyClaimName(key)
	}
	p := repositorytests.Pod{Namespace: podtransport.VerifierNamespace, MailboxImage: f.placement.MailboxImage, RuntimeClass: f.placement.SandboxRuntimeClass(),
		FormatID: FormatID(r.RequestID, r.TreeSHA256), WorkItemID: r.WorkItemID, Run: repositorytests.RunFormat, SourceSHA: r.Tree.SourceSHA,
		TreeSHA256: r.TreeSHA256, Verification: v, DependencyCache: cache}
	run, err := podtransport.PlanTestsRunTree(f.client, p, f.admission, r.Tree, r.Deadline)
	if err != nil {
		return result, err
	}
	configUID, podUID := "", ""
	defer func() {
		// Only acknowledged UIDs are deleted, within formatCleanupBound and
		// never past the claim's reserve (r.Deadline + formatCleanupBound).
		// A failed deletion is kept and retried after a later run's own.
		bounded, stop := context.WithDeadline(context.Background(), r.Deadline.Add(formatCleanupBound))
		defer stop()
		cleanup, stopCleanup := context.WithTimeout(bounded, formatCleanupBound)
		defer stopCleanup()
		formatLeftovers.clean(cleanup, formatLeftover{run: run.Cleanup(), podUID: podUID, configUID: configUID})
	}()
	if configUID, err = run.CreateConfig(ctx); err != nil {
		return result, err
	}
	if podUID, err = run.CreatePod(ctx, configUID); err != nil {
		return result, err
	}
	if err = run.Prepare(ctx, podUID); err != nil {
		return result, err
	}
	return run.ReadFormatResult(ctx, podUID)
}
