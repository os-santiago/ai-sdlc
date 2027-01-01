package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/contextpack"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// PreparationInputs are current installation-owned inputs, never issue fields.
// The loader must reread reviewed configuration on every call; revoking a
// profile means removing/changing it or changing authority, not caching it.
// Values must remain stable while this call copies them; later reloads may reuse
// and mutate their own buffers. I/O must honor the supplied context.
type PreparationInputs struct {
	Policy        authority.Policy
	Intake        intake.Config
	Profile, ADev []byte
	// Model is the installation's reviewed model policy. A first attempt
	// whose profile allows a repair carries its call allocation
	// (firstAttemptModelCalls); other preparations ignore it.
	Model ModelPolicy
}
type PreparationLoader func(context.Context) (PreparationInputs, error)

// Prepared contains verified immutable bytes, not permission to create a Pod.
// A controller must first persist lifecycle ownership and revalidate at each
// external-effect boundary. Accessors return copies, never internal buffers.
type Prepared struct {
	assignment, source, originalSource, profile, adev []byte
	claim                                             store.ExecutionClaim
	// projectSHA256 is the manifest binding of the authorizing policy; the
	// external review repair capture checks its delta against that manifest.
	projectSHA256 string
}

func (p Prepared) Assignment() []byte          { return append([]byte(nil), p.assignment...) }
func (p Prepared) Source() []byte              { return append([]byte(nil), p.source...) }
func (p Prepared) Profile() []byte             { return append([]byte(nil), p.profile...) }
func (p Prepared) ADev() []byte                { return append([]byte(nil), p.adev...) }
func (p Prepared) Claim() store.ExecutionClaim { return p.claim }

type sourceLoader func(context.Context, string, string) (workspacebundle.Bundle, error)

// Prepare fetches only the repository and SHA verified from the signed claim.
// The optional source credential is trusted installation configuration and is
// never placed in the preparation, assignment, model input or returned error.
func Prepare(ctx context.Context, db *store.DB, load PreparationLoader, claim store.ExecutionClaim, sourceCredential string) (Prepared, error) {
	return prepare(ctx, db, load, claim, func(ctx context.Context, repository, sha string) (workspacebundle.Bundle, error) {
		client, err := sourcefetch.New(repository, sourceCredential)
		if err != nil {
			return workspacebundle.Bundle{}, ErrAuthority
		}
		return client.Fetch(ctx, sha)
	})
}

func checkInputs(in PreparationInputs, c Command) error {
	p, err := executor.ParseProfile(in.Profile, c.ProfileSHA256)
	if err != nil || len(in.ADev) == 0 || len(in.ADev) > 64*1024 || !utf8.Valid(in.ADev) || workspacebundle.Digest(in.ADev) != p.ADevSHA256 {
		return ErrAuthority
	}
	return nil
}
func copyInputs(in PreparationInputs) PreparationInputs {
	in.Profile = append([]byte(nil), in.Profile...)
	in.ADev = append([]byte(nil), in.ADev...)
	keys := make(map[string]authority.PublicKey, len(in.Policy.Keys))
	for id, key := range in.Policy.Keys {
		keys[id] = key
	}
	in.Policy.Keys = keys
	in.Policy.Grants = append([]authority.Grant(nil), in.Policy.Grants...)
	in.Intake.AuthorizedActorIDs = append([]int64(nil), in.Intake.AuthorizedActorIDs...)
	return in
}
func verifyRecord(p authority.Policy, r store.ExecutionRequest) (Command, error) {
	var receipt authority.Receipt
	if authority.DecodeStrict(r.Receipt, &receipt) != nil || authority.Digest(r.Payload) != r.PayloadDigest {
		return Command{}, ErrAuthority
	}
	c, err := Verify(p, receipt, r.Payload, time.Now())
	if err != nil || c.ID() != r.ID || c.WorkItemID != r.WorkItem || c.Attempt != r.Attempt || c.Repository != r.Repository ||
		c.AuthorityRevision != r.AuthorityRevision || !time.UnixMilli(c.ExpiresAt).Equal(r.ExpiresAt) {
		return Command{}, ErrAuthority
	}
	return c, nil
}
func preparationProof(ctx context.Context, db *store.DB, load PreparationLoader, claim store.ExecutionClaim) (Command, intake.Snapshot, PreparationInputs, error) {
	return preparationProofStatus(ctx, db, load, claim, "ready")
}
func preparationProofStatus(ctx context.Context, db *store.DB, load PreparationLoader, claim store.ExecutionClaim, status string) (Command, intake.Snapshot, PreparationInputs, error) {
	fail := func(step string) (Command, intake.Snapshot, PreparationInputs, error) {
		return Command{}, intake.Snapshot{}, PreparationInputs{}, authorityStop(step)
	}
	// A loader that names its own refusal (for example the model policy)
	// keeps that step; any other load failure keeps the given one.
	failLoad := func(err error, step string) (Command, intake.Snapshot, PreparationInputs, error) {
		var named authorityStop
		if errors.As(err, &named) {
			return fail(string(named))
		}
		return fail(step)
	}
	if db == nil || load == nil || ctx.Err() != nil || !claim.Until.After(time.Now()) {
		return fail("claim")
	}
	r, err := db.ReadClaimedExecution(ctx, claim)
	if err != nil {
		return fail("claim-read")
	}
	in, err := load(ctx)
	if err != nil {
		return failLoad(err, "inputs")
	}
	if len(in.Profile) == 0 || len(in.Profile) > executor.MaxProfileBytes || len(in.ADev) == 0 || len(in.ADev) > 64*1024 {
		return fail("inputs")
	}
	in = copyInputs(in)
	c, err := verifyRecord(in.Policy, r)
	if err != nil || checkInputs(in, c) != nil {
		return fail("record")
	}
	if c.Repair != nil {
		if repairInputs(ctx, db, in, c) != nil {
			return fail("repair")
		}
		status = "running"
	}
	if c.ExternalReview != nil {
		if _, _, err := externalRepairPreparation(ctx, db, in.Policy, c); err != nil {
			return fail("external-review")
		}
		status = "running"
	}
	snapshot, err := verifiedSnapshotStatus(ctx, db, in.Policy, in.Intake, c, status)
	// Stale but otherwise unchanged evidence does not stop the remaining
	// checks: any of them that refuses names its own step at once, and stale
	// is returned only when every other check passed.
	var stale error
	if errors.Is(err, ErrSnapshotStale) {
		stale, snapshot, err = staleEvidence{wait: staleEvidenceWait(in.Intake.PollSeconds)}, intake.Snapshot{}, nil
	}
	if err != nil {
		return fail("snapshot")
	}
	// Reload after the bounded proof query, and check the durable token again.
	current, err := load(ctx)
	if err != nil {
		return failLoad(err, "reload")
	}
	if current.Policy.Revision() != in.Policy.Revision() || current.Intake.Digest() != in.Intake.Digest() ||
		!bytes.Equal(current.Profile, in.Profile) || !bytes.Equal(current.ADev, in.ADev) {
		return fail("reload")
	}
	if _, err = verifyRecord(current.Policy, r); err != nil {
		return fail("record")
	}
	if _, err = db.ReadClaimedExecution(ctx, claim); err != nil {
		return fail("claim-read")
	}
	latest, err := load(ctx)
	if err != nil {
		return failLoad(err, "reload")
	}
	if latest.Policy.Revision() != in.Policy.Revision() || latest.Intake.Digest() != in.Intake.Digest() ||
		!bytes.Equal(latest.Profile, in.Profile) || !bytes.Equal(latest.ADev, in.ADev) || ctx.Err() != nil || !claim.Until.After(time.Now()) {
		return fail("reload")
	}
	if _, err = verifyRecord(latest.Policy, r); err != nil {
		return fail("record")
	}
	if stale != nil {
		// The command and inputs let the lifecycle finish its own checks; a
		// stale result authorizes nothing, and no snapshot is returned.
		return c, intake.Snapshot{}, in, stale
	}
	return c, snapshot, in, nil
}
func prepare(ctx context.Context, db *store.DB, load PreparationLoader, claim store.ExecutionClaim, fetch sourceLoader) (result Prepared, err error) {
	if db == nil || load == nil || fetch == nil {
		return Prepared{}, ErrAuthority
	}
	deadline := time.Now().Add(45 * time.Second)
	if claim.Until.Before(deadline) {
		deadline = claim.Until
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	defer func() {
		if err != nil {
			cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			_ = db.StopExecutionClaim(cleanup, claim, "aborted")
		}
	}()
	c, snapshot, in, err := preparationProof(ctx, db, load, claim)
	if err != nil {
		return Prepared{}, ErrAuthority
	}
	assignment := executor.Assignment{Version: executor.AssignmentVersion, WorkItemID: c.WorkItemID, Attempt: c.Attempt,
		Repository: c.Repository, SourceSHA: c.SourceSHA, TreeSHA256: c.ProfileSHA256, ProfileSHA256: c.ProfileSHA256,
		AuthorityRevision: c.AuthorityRevision, IssueNumbers: []int{c.IssueNumber}, Title: snapshot.Issue.Title, Body: snapshot.Issue.Body,
		AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(snapshot.Issue.Body), ExpiresAt: c.ExpiresAt}
	if err = addRepositoryContext(&assignment, in.Policy.ProjectSHA256); err != nil {
		return Prepared{}, err
	}
	// The manifest's tools enter the assignment only when the installation's
	// profile enables them, so the assignment of a profile without tools is
	// unchanged.
	assignment.Tools = toolsForProfile(in.Profile, c.ProfileSHA256, assignment.Tools)
	if assignment.ModelCalls, err = firstAttemptModelCalls(c, in); err != nil {
		return Prepared{}, err
	}
	var parent store.VerificationCandidate
	if c.Repair != nil {
		a, p, e := repairPreparation(ctx, db, in.Policy, c)
		if e != nil {
			return Prepared{}, ErrAuthority
		}
		assignment.Repair = &a
		assignment.TreeSHA256 = a.Reference.ParentTreeSHA256
		parent = p
	}
	if c.ExternalReview != nil {
		a, p, e := externalRepairPreparation(ctx, db, in.Policy, c)
		if e != nil {
			return Prepared{}, ErrAuthority
		}
		assignment.ExternalReview = &a
		assignment.TreeSHA256 = c.ExternalReview.StartTreeSHA256
		parent = p
	}
	// Reject unsupported issue shape before any network acquisition. The temporary
	// tree placeholder is replaced by the verified source identity below.
	// The analysis commands are dropped here already when they alone would
	// refuse the assignment (encodeAssignment).
	if _, err = encodeAssignment(&assignment, time.Now()); err != nil {
		return Prepared{}, ErrAuthority
	}
	bundle, err := fetch(ctx, c.Repository, c.SourceSHA)
	if err != nil || bundle.SourceSHA != c.SourceSHA || bundle.Validate() != nil || ctx.Err() != nil {
		return Prepared{}, ErrAuthority
	}
	originalSource, err := workspacebundle.Encode(bundle)
	if err != nil {
		return Prepared{}, ErrAuthority
	}
	var focus contextpack.Focus
	if c.Repair != nil || c.ExternalReview != nil {
		want := ""
		if c.Repair != nil {
			want = c.Repair.OriginalTreeSHA256
		} else {
			want = c.ExternalReview.OriginalTreeSHA256
		}
		originalTree, e := bundle.TreeDigest()
		if e != nil || originalTree != want {
			return Prepared{}, ErrAuthority
		}
		delta, e := candidate.Decode(parent.Delta)
		if e != nil || workspacebundle.Digest(parent.Delta) != parent.Record.DeltaSHA256 {
			return Prepared{}, ErrAuthority
		}
		bundle, e = candidate.Apply(bundle, delta)
		if e != nil {
			return Prepared{}, ErrAuthority
		}
		focus = repairFocus(assignment, delta)
	}
	// Without a repair the workspace source is the original source: share the
	// immutable encoding instead of holding the same bytes twice.
	source := originalSource
	if c.Repair != nil || c.ExternalReview != nil {
		if source, err = workspacebundle.Encode(bundle); err != nil {
			return Prepared{}, ErrAuthority
		}
	}
	if err = bindWorkspace(ctx, &assignment, bundle, focus, in.Policy.ProjectSHA256); err != nil {
		return Prepared{}, err
	}
	if (c.Repair != nil && assignment.TreeSHA256 != c.Repair.ParentTreeSHA256) ||
		(c.ExternalReview != nil && assignment.TreeSHA256 != c.ExternalReview.StartTreeSHA256) {
		return Prepared{}, ErrAuthority
	}
	current, _, after, err := preparationProof(ctx, db, load, claim)
	if err != nil || current.ID() != c.ID() || !bytes.Equal(after.Profile, in.Profile) || !bytes.Equal(after.ADev, in.ADev) {
		return Prepared{}, ErrAuthority
	}
	raw, err := encodeAssignment(&assignment, time.Now())
	if err != nil || ctx.Err() != nil {
		return Prepared{}, ErrAuthority
	}
	return Prepared{assignment: raw, source: source, originalSource: originalSource, profile: in.Profile, adev: in.ADev, claim: claim, projectSHA256: in.Policy.ProjectSHA256}, nil
}

// addRepositoryContext adds the reviewed manifest's workspace context to a
// generation assignment: the workspace mark, the toolchain, only without a
// toolchain (which already carries it) the verification command, the
// publication scope, the test exclusions and the analysis commands. The context
// comes only from the manifest the authorizing policy binds (projectSHA256 is
// that policy's ProjectSHA256): a concurrent reload that clears or replaces
// the installed manifest refuses at "manifest" instead of preparing the
// assignment with another load's manifest or none.
func addRepositoryContext(a *executor.Assignment, projectSHA256 string) error {
	m, ok := project.BoundOrNone(a.Repository, projectSHA256)
	if !ok {
		return authorityStop("manifest")
	}
	a.Workspace = workspaceOf(m)
	a.Toolchain = toolchainOf(m)
	a.Tools = ToolSpecOf(m)
	if a.Toolchain == nil {
		a.Verification = verificationOf(m)
	}
	a.Publication = publicationOf(m)
	a.TestExclusions = TestExclusionsOf(m)
	a.Analysis = analysisOf(m)
	return nil
}

// encodeAssignment encodes a prepared assignment and checks it as the worker
// will (executor.ParseAssignment). The analysis commands are informative
// context with no room of their own beyond MaxAssignmentBytes: when an
// assignment that is valid without them is refused with them (only its size
// can make that happen, since the reviewed manifest already validated each
// command), they are dropped, so the context never stops a generation that
// fitted before issue #1872. A repair without them names each failed command
// by its index alone.
func encodeAssignment(a *executor.Assignment, now time.Time) ([]byte, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	if _, err = executor.ParseAssignment(raw, workspacebundle.Digest(raw), now); err == nil || a.Analysis == nil {
		return raw, err
	}
	a.Analysis = nil
	if raw, err = json.Marshal(a); err != nil {
		return nil, err
	}
	_, err = executor.ParseAssignment(raw, workspacebundle.Digest(raw), now)
	return raw, err
}

// analysisOf is the static analysis a generation states (issue #1872): the
// installed manifest's verification.analysis commands and working
// directory, or nil without them, so other assignments are unchanged.
func analysisOf(m project.Manifest) *executor.Analysis {
	if m.Verification == nil || m.Verification.Analysis == nil || len(m.Verification.Analysis.Commands) == 0 {
		return nil
	}
	commands := make([][]string, 0, len(m.Verification.Analysis.Commands))
	for _, command := range m.Verification.Analysis.Commands {
		commands = append(commands, append([]string(nil), command...))
	}
	return &executor.Analysis{Commands: commands, WorkingDir: m.Verification.WorkingDir}
}

// TestExclusionsOf returns the arguments of the manifest's verification
// command that keep tests out of verification's run (project.TestExclusions,
// issue #1001), or nil. They come only from the reviewed manifest, so a
// command that excludes no tests keeps every assignment unchanged.
func TestExclusionsOf(m project.Manifest) []string {
	if m.Verification == nil {
		return nil
	}
	var args []string
	for _, e := range project.VerificationTestExclusions(*m.Verification) {
		args = append(args, e.Argument)
	}
	return args
}

// publicationOf is the publication scope a generation states (#982): the
// installed manifest's allow and deny patterns and size limits. A repository
// without a manifest, and a reference repository (whose recipe fixes the
// exact file set), have none, so their assignments are unchanged.
func publicationOf(m project.Manifest) *executor.Publication {
	if len(m.Recipes) > 0 || len(m.Publication.Allow) == 0 {
		return nil
	}
	p := m.Publication
	return &executor.Publication{Allow: append([]string(nil), p.Allow...), Deny: append([]string(nil), p.Deny...),
		MaxChangedFiles: p.MaxChangedFiles, MaxChangedBytes: p.MaxChangedBytes, MaxFileBytes: p.MaxFileBytes}
}

// bindWorkspace sets the assignment's tree digest and its context pack from
// one bundle, the tree the generator receives: after a repair's or an external
// review round's delta, whose tree prepare then checks against the parent.
// Building both in one call keeps the pack from describing another tree.
// focus is a repair's (repairFocus); empty for any other generation.
func bindWorkspace(ctx context.Context, a *executor.Assignment, bundle workspacebundle.Bundle, focus contextpack.Focus, projectSHA256 string) error {
	tree, err := bundle.TreeDigest()
	if err != nil {
		return ErrAuthority
	}
	a.TreeSHA256 = tree
	return addContextPack(ctx, a, bundle, focus, projectSHA256)
}

// repairFocus is what a repair generation's context pack starts from, taken
// only from facts the controller already holds and has checked: the paths the
// external review round's items name and their text, the authenticated
// review feedback of a review repair, or the compiler error paths and failing
// test names of a verification repair's failure summary, and the paths the parent candidate's
// verified delta changed (its cumulative change against the original source,
// so the files the repair continues from). Deleted paths are not in the
// workspace and select nothing. The pack only compares these names with the
// workspace's paths under its own eligibility rules (contextpack.BuildFocused).
func repairFocus(a executor.Assignment, delta candidate.Delta) contextpack.Focus {
	var f contextpack.Focus
	if a.Repair != nil {
		f.Text = a.Repair.Feedback
		// A verification repair's failure summary: compiler error locations
		// name repository-relative paths or bare file names (matched by
		// suffix), failing tests ("class.name") name test classes.
		if s := a.Repair.VerificationFailure; s != nil {
			for _, l := range s.CompilerErrors {
				f.Located = append(f.Located, l.Path)
			}
			f.Text = strings.Join(s.FailingTests, "\n")
		}
	}
	if a.ExternalReview != nil {
		texts := make([]string, 0, len(a.ExternalReview.Items))
		for _, item := range a.ExternalReview.Items {
			f.Paths = append(f.Paths, item.Path)
			texts = append(texts, item.Text)
		}
		f.Text = strings.Join(texts, "\n")
	}
	for _, change := range delta.Changes {
		if change.After != nil {
			f.Changed = append(f.Changed, change.Path)
		}
	}
	return f
}

// addContextPack adds the bounded repository context (contextpack) to a
// generation that is offered the manifest's CI tools, and so a restricted
// tool surface (executor.ToolSurface): the pack takes
// the place of the exploration those generations spend most of their model
// calls on. It runs here, in the controller, because the verified workspace
// bundle (after any repair delta, so the tree the generator receives) is
// already in memory: it needs no network, Pod or new trust boundary, and
// it selects files only by matching names against bundle paths within the
// manifest's publication scope: the issue's names and, for a repair, its
// focus (repairFocus), never output of the generation that receives the pack
// (a repair's file contents can be model-written; they stay fenced untrusted
// data). The manifest is
// the one the authorizing policy binds; a concurrent reload refuses at
// "manifest". Generations without tools keep their original assignment.
func addContextPack(ctx context.Context, a *executor.Assignment, bundle workspacebundle.Bundle, focus contextpack.Focus, projectSHA256 string) error {
	if a.Tools == nil {
		return nil
	}
	m, ok := project.BoundOrNone(a.Repository, projectSHA256)
	if !ok {
		return authorityStop("manifest")
	}
	pack, err := contextpack.BuildFocused(ctx, contextpack.Issue{Title: a.Title, Body: a.Body, AcceptanceCriteria: a.AcceptanceCriteria}, focus, bundle, m)
	if err != nil {
		return contextPackStop(err)
	}
	a.ContextPack = pack
	return nil
}

// contextPackStop is the stop for a context pack that could not be built: a
// pack the selection could not make valid (contextpack.ErrInvalid) stops at
// the named step "context-pack", so the diagnostic says what refused; any
// other error (the preparation context ending) stays a plain authority stop.
func contextPackStop(err error) error {
	if errors.Is(err, contextpack.ErrInvalid) {
		return authorityStop("context-pack")
	}
	return ErrAuthority
}

// WorkspaceFor marks the assignment of a repository verified with its own
// tests, whose generator workspace cannot build or test: the prompt then says
// so as reviewed installation context. Without it, agents spend their step
// budget on failing test commands. Only the manifest the policy with
// projectSHA256 binds counts.
func WorkspaceFor(repository, projectSHA256 string) string {
	m, ok := project.BoundOrNone(repository, projectSHA256)
	if !ok {
		return ""
	}
	return workspaceOf(m)
}

// toolsForProfile keeps the manifest's tool spec only when the installation's
// generator profile has a tool budget.
// firstAttemptModelCalls is Assignment.ModelCalls for command c: the first
// attempt's call allocation when its profile allows a repair, so the work
// item budget keeps the repair reserve (store.FirstAttemptLimits), and 0 for
// a repair child, an external review round or a profile without repairs.
// ActivateModel derives the same value from the same reviewed inputs and
// refuses a mismatch.
func firstAttemptModelCalls(c Command, in PreparationInputs) (int, error) {
	if c.Repair != nil || c.ExternalReview != nil {
		return 0, nil
	}
	p, err := executor.ParseProfile(in.Profile, c.ProfileSHA256)
	if err != nil {
		return 0, ErrAuthority
	}
	if !p.RepairAllowed() {
		return 0, nil
	}
	if !in.Model.valid() {
		return 0, ErrAuthority
	}
	return store.FirstAttemptLimits(in.Model.Limits, in.Model.ResponseLimit, true).Calls, nil
}

func toolsForProfile(profile []byte, digest string, spec *generatortools.Spec) *generatortools.Spec {
	if p, err := executor.ParseProfile(profile, digest); err != nil || p.Tools == nil {
		return nil
	}
	return spec
}

// ToolsFor is the CI tool spec a generation of repository carries under the
// manifest the policy with projectSHA256 binds (ToolSpecOf; prepare adds it
// when the profile has a tool budget, toolsForProfile). Nil when that manifest
// declares no usable tools or the policy binds none; false when the installed
// manifest is not the one the policy binds (a concurrent reload), where
// prepare refuses at "manifest" too. The repair gates (executor.MinRepairCalls,
// executor.RepairRoom) read it so that a repository without CI tools on a
// tool-enabled installation is not held to the tool floor.
func ToolsFor(repository, projectSHA256 string) (*generatortools.Spec, bool) {
	m, ok := project.BoundOrNone(repository, projectSHA256)
	if !ok {
		return nil, false
	}
	return ToolSpecOf(m), true
}

// ToolSpecOf renders the manifest's tekton.tools as the generator tool spec:
// each tool with the targets its pipeline accepts (the declared Maven
// modules). Nil when the manifest declares no usable tools. npm tools are not
// offered: npm-lock-update takes no candidate until its egress is proxy-only
// and non-registry specs and hosts are refused (slice 3).
func ToolSpecOf(m project.Manifest) *generatortools.Spec {
	if m.Tekton == nil || len(m.Tekton.Tools) == 0 {
		return nil
	}
	spec := &generatortools.Spec{}
	for _, tool := range m.Tekton.Tools {
		if !generatortools.Offered(tool.Pipeline) {
			continue
		}
		var targets []string
		switch project.TektonTargetKind(tool.Pipeline) {
		case "module":
			for module := range m.Tekton.Modules {
				targets = append(targets, module)
			}
			slices.Sort(targets)
		case "npm":
			targets = append(targets, m.Tekton.NpmDirectories...)
		}
		spec.Tools = append(spec.Tools, generatortools.Tool{Name: tool.Name, Kind: tool.Pipeline, Targets: targets})
	}
	if len(spec.Tools) == 0 || spec.Validate() != nil {
		return nil
	}
	return spec
}

func workspaceOf(m project.Manifest) string {
	if m.Verification == nil {
		return ""
	}
	return executor.WorkspaceOfflineTests
}

// VerificationFor returns the verification command a repository's reviewed
// manifest declares, or nil, for the prompt of an offline workspace. It comes
// only from the manifest the policy with projectSHA256 binds, never from issue
// text; environment, image and limits stay verification-only.
func VerificationFor(repository, projectSHA256 string) *executor.Verification {
	m, ok := project.BoundOrNone(repository, projectSHA256)
	if !ok {
		return nil
	}
	return verificationOf(m)
}

func verificationOf(m project.Manifest) *executor.Verification {
	if m.Verification == nil {
		return nil
	}
	return &executor.Verification{Command: append([]string(nil), m.Verification.Command...), WorkingDir: m.Verification.WorkingDir}
}

// ToolchainFor returns the generation toolchain a repository's reviewed
// manifest declares, or nil. Only the manifest the policy with projectSHA256
// binds counts. The image is the verifier's pinned image, so the
// generator runs the same toolchain as verification. PATH is not passed: the
// worker's PATH is rebuilt from the declared directories. Only the toolchain
// variables the manifest allowlists (Go, cgo and Rust names) are passed;
// other variables stay verification-only.
//
// The worker mounts the copy at executor.ToolchainDirectory, not at Root, so
// an absolute command under Root (for example /usr/local/go/bin/go) and every
// variable entry under Root (for example GOROOT) are relocated to the copy.
// The verifier keeps the manifest's original command and environment.
// Manifest validation refuses any toolchain variable this cannot translate
// or that names the writable volumes, so nothing is dropped here.
func ToolchainFor(repository, projectSHA256 string) *executor.Toolchain {
	m, ok := project.BoundOrNone(repository, projectSHA256)
	if !ok {
		return nil
	}
	return toolchainOf(m)
}

func toolchainOf(m project.Manifest) *executor.Toolchain {
	if m.Verification == nil || m.Generation == nil || m.Generation.Toolchain == nil {
		return nil
	}
	v, t := m.Verification, m.Generation.Toolchain
	command := append([]string(nil), v.Command...)
	command[0] = project.RelocateToolchainPath(t.Root, executor.ToolchainDirectory, command[0])
	toolchain := &executor.Toolchain{Image: v.Image, Root: t.Root, Path: append([]string(nil), t.Path...),
		Command: command, WorkingDir: v.WorkingDir}
	for name, value := range v.Env {
		if !executor.ToolchainEnvAllowed(name) {
			continue
		}
		relocated, ok := project.RelocateToolchainValue(t.Root, executor.ToolchainDirectory, value)
		if !ok || !executor.ToolchainEnvValueAllowed(relocated) {
			continue
		}
		if toolchain.Env == nil {
			toolchain.Env = map[string]string{}
		}
		toolchain.Env[name] = relocated
	}
	return toolchain
}
