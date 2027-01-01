// Package reviewflow is the independent review controller, separate from code
// generation. Only already verified, signed candidates may enter its queue.
package reviewflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelbroker"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/normalizedevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/podtransport"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/sourcefetch"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verificationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

var ErrReview = errors.New("independent review rejected")

type Configuration struct {
	Namespace, WorkerImage, MailboxImage string
	// RuntimeClass is empty for the default sandbox class, which keeps the
	// digest of default installations unchanged.
	RuntimeClass  string `json:",omitempty"`
	Profile, ADev []byte
	Model         modelbroker.ProviderConfig
	// RequireGatewayProfile refuses reviews unless the gateway's benchmarked
	// timeout fits the reviewer call window. Installation-only; not digested.
	RequireGatewayProfile bool `json:"-"`
}
type Loader func(context.Context) (Configuration, error)

func (c Configuration) Digest() string {
	c.Model.BearerToken = ""
	// Installation-only, like the token: the verifier and the publisher must
	// compute the same digest whatever broker timeout each process was given.
	c.Model.TimeoutSeconds = 0
	raw, _ := json.Marshal(c)
	return authority.Digest(raw)
}

// SandboxRuntimeClass is the RuntimeClass every reviewer pod runs in.
func (c Configuration) SandboxRuntimeClass() string {
	if c.RuntimeClass == "" {
		return executor.DefaultRuntimeClass
	}
	return c.RuntimeClass
}
func (c Configuration) Validate() error {
	p, e := executor.ParseReviewProfile(c.Profile, authority.Digest(c.Profile))
	if e != nil || p.MaxSteps < 2 || len(c.ADev) < 1 || len(c.ADev) > 65536 || !utf8.Valid(c.ADev) || authority.Digest(c.ADev) != p.ADevSHA256 || c.Namespace != "ai-sdlc-reviewers" || !executor.ValidRuntimeClass(c.SandboxRuntimeClass()) {
		return ErrReview
	}
	if _, e = modelbroker.NewProvider(c.Model); e != nil {
		return ErrReview
	}
	return nil
}
func loadConfiguration(ctx context.Context, load Loader) (Configuration, error) {
	if load == nil {
		return Configuration{}, ErrReview
	}
	c, e := load(ctx)
	if e != nil {
		return Configuration{}, store.ErrObservationUnavailable
	}
	c.Profile = append([]byte(nil), c.Profile...)
	c.ADev = append([]byte(nil), c.ADev...)
	if c.Validate() != nil {
		return Configuration{}, ErrReview
	}
	return c, nil
}

type prepared struct {
	run     store.ReviewRun
	command verification.Command
	binding podtransport.Binding
	source  []byte
	tree    string
	config  Configuration
	// items is the round an external review repair candidate addressed,
	// with its generator's declaration; nil for every other candidate.
	items *externalreview.ReviewItems
	// changes is the verified candidate's changed hunks, which the review
	// broker puts first in a compressed read of a changed file (#1026).
	changes reviewview.Changes
	// criteria is the number of acceptance criteria the review was given
	// (the bound for a finding's criterion index, issue #1504).
	criteria int
}

// reviewItems returns the review context of an external review repair
// candidate: the items its signed generation's round binds (journaled with
// the candidate) and the IDs its generator declared. Every other candidate
// has none, and must journal none. The caller has verified the generation's
// receipt (verificationflow.CurrentProof); this decodes the bound payload.
func reviewItems(c store.VerificationCandidate) (*externalreview.ReviewItems, error) {
	var generated execution.Command
	if authority.DecodeStrict(c.Payload, &generated) != nil || generated.ID() != c.Record.RequestID {
		return nil, ErrReview
	}
	ref := generated.ExternalReview
	if ref == nil {
		if c.ExternalReview != nil {
			return nil, ErrReview
		}
		return nil, nil
	}
	if !ref.Valid() || c.ExternalReview == nil {
		return nil, ErrReview
	}
	items, e := externalreview.DecodeItems(c.ExternalReview.Items)
	if e != nil {
		return nil, ErrReview
	}
	if digest, e := externalreview.FeedbackDigest(items); e != nil || digest != ref.FeedbackSHA256 {
		return nil, ErrReview
	}
	addressed, e := externalreview.DecodeAddressed(c.ExternalReview.Addressed, items)
	if e != nil {
		return nil, ErrReview
	}
	return &externalreview.ReviewItems{Items: items, Addressed: addressed}, nil
}

// errSourceRateLimited is a preparation stop caused by the forge's rate
// limit. It stops review exactly like any other preparation failure.
var errSourceRateLimited = fmt.Errorf("review source rate limited: %w", ErrReview)

// errSourceCredentialRejected and errSourceCredentialInvalid are preparation
// stops caused by the installation's read credential: refused by the forge,
// or missing, malformed or bound to another repository. They stop review like
// any other preparation failure and never fall back to an anonymous read.
var (
	errSourceCredentialRejected = fmt.Errorf("review source credential rejected: %w", ErrReview)
	errSourceCredentialInvalid  = fmt.Errorf("review source credential invalid: %w", ErrReview)
)

type sourceLoader func(context.Context, string, string) (workspacebundle.Bundle, error)

// prepareStop names which bounded preparation step failed, for the safe
// diagnostic only. Every cause still stops the review the same way.
type prepareStop struct{ step string }

func (e prepareStop) Error() string { return ErrReview.Error() }
func (e prepareStop) Unwrap() error { return ErrReview }

// fetchSource is the anonymous reader used by Run; Runtime.PollOnce passes
// the installation's reader instead.
func fetchSource(ctx context.Context, repository, sha string) (workspacebundle.Bundle, error) {
	return sourcefetch.Reader{}.Fetch(ctx, repository, sha)
}

// sourceError maps a source failure to its named preparation stop: the
// caller's or the fetch's bounded wait, the forge's rate limit, the
// installation's read credential, or plain unavailability.
func sourceError(ctx context.Context, err error) error {
	switch {
	case ctx.Err() != nil:
		return prepareStop{"source-deadline"}
	case sourcefetch.RateLimited(err):
		return errSourceRateLimited
	case sourcefetch.CredentialRejected(err):
		return errSourceCredentialRejected
	case sourcefetch.CredentialInvalid(err):
		return errSourceCredentialInvalid
	}
	return prepareStop{"source-unavailable"}
}

// preparationStage names a failed preparation for the stop log.
func preparationStage(err error) string {
	switch {
	case errors.Is(err, errSourceRateLimited):
		return "preparation-source-rate-limited"
	case errors.Is(err, errSourceCredentialRejected):
		return "preparation-source-credential-rejected"
	case errors.Is(err, errSourceCredentialInvalid):
		return "preparation-source-credential-invalid"
	}
	var stop prepareStop
	if errors.As(err, &stop) && stop.step != "" {
		return "preparation-" + stop.step
	}
	return "preparation"
}

// Prepare reconstructs the exact candidate before queueing review; it does not
// execute source code or reserve a model call. This bounded fetch is replayable.
func prepare(ctx context.Context, db *store.DB, policy verificationflow.PolicyLoader, load Loader, id string, fetch sourceLoader) (prepared, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	config, e := loadConfiguration(ctx, load)
	if e != nil {
		return prepared{}, e
	}
	command, record, snapshot, e := verificationflow.CurrentProof(ctx, db, policy, id)
	if e != nil {
		return prepared{}, prepareStop{"authority"}
	}
	raw, e := db.ReadBehaviorProof(ctx, id)
	if e != nil {
		return prepared{}, prepareStop{"proof"}
	}
	var behavior verificationflow.BehaviorProof
	if authority.DecodeStrict(raw, &behavior) != nil || !verificationflow.ValidBehaviorProof(behavior, command) {
		return prepared{}, prepareStop{"proof"}
	}
	source, e := fetch(ctx, command.Repository, command.SourceSHA)
	if e != nil {
		return prepared{}, sourceError(ctx, e)
	}
	if _, e = verification.Prepare(command.Repository, command.Recipe, snapshot.Issue.Body, source, record.Delta); e != nil {
		return prepared{}, ErrReview
	}
	delta, e := candidate.Decode(record.Delta)
	if e != nil {
		return prepared{}, ErrReview
	}
	tree, e := candidate.Apply(source, delta)
	if e != nil {
		return prepared{}, ErrReview
	}
	treeDigest, e := tree.TreeDigest()
	if e != nil || treeDigest != command.CandidateTreeSHA256 {
		return prepared{}, ErrReview
	}
	sourceRaw, e := workspacebundle.Encode(tree)
	if e != nil {
		return prepared{}, ErrReview
	}
	scope := []string{}
	for _, change := range delta.Changes {
		scope = append(scope, change.Path)
	}
	scopeRaw, _ := json.Marshal(scope)
	reviewBody := snapshot.Issue.Body + "\n\nVerified candidate file paths (read these changes and their tests):\n" + string(scopeRaw)
	if summary := verificationSummary(behavior); summary != "" {
		reviewBody += "\n\n" + summary
	}
	exclusions, excluded, e := testSelection(policy, command, scope)
	if e != nil {
		return prepared{}, e
	}
	note := dependencyVersionsNote(reviewBody, behavior)
	note += excludedFilesNote(reviewBody+note, excluded)
	note += executedTestsNote(reviewBody+note, behavior, excluded)
	changes := reviewview.New(source, delta)
	note += changesNote(reviewBody+note, changes)
	items, e := reviewItems(record)
	if e != nil {
		return prepared{}, e
	}
	a := executor.Assignment{ExternalReviewItems: items, Version: executor.AssignmentVersion, WorkItemID: command.WorkItemID, Attempt: 1, Repository: command.Repository, SourceSHA: command.SourceSHA, TreeSHA256: treeDigest, ProfileSHA256: authority.Digest(config.Profile), AuthorityRevision: command.AuthorityRevision, IssueNumbers: []int{command.IssueNumber}, Title: snapshot.Issue.Title, Body: reviewBody + note, AcceptanceCriteria: normalizedevent.ExtractAcceptanceCriteria(snapshot.Issue.Body), ExpiresAt: command.ExpiresAt, TestExclusions: exclusions}
	assignment, _ := json.Marshal(a)
	if _, e = executor.ParseAssignment(assignment, authority.Digest(assignment), time.Now()); e != nil && note != "" {
		// The notes are optional context: a review that fits without them
		// is prepared without them (the assignment's own bounds decide).
		a.Body = reviewBody
		assignment, _ = json.Marshal(a)
		_, e = executor.ParseAssignment(assignment, authority.Digest(assignment), time.Now())
	}
	if e != nil {
		return prepared{}, ErrReview
	}
	current, _, _, e := verificationflow.CurrentProof(ctx, db, policy, id)
	if e != nil || current != command {
		return prepared{}, prepareStop{"revalidate"}
	}
	latest, e := loadConfiguration(ctx, load)
	if e != nil || latest.Digest() != config.Digest() {
		return prepared{}, prepareStop{"revalidate"}
	}
	proof, e := db.ReadBehaviorProof(ctx, id)
	if e != nil || !bytes.Equal(raw, proof) {
		return prepared{}, prepareStop{"revalidate"}
	}
	run := store.ReviewRun{ID: store.ReviewID(id, authority.Digest(raw), a.ProfileSHA256, config.Digest(), authority.Digest(assignment)), VerificationID: id, CandidateID: command.CandidateID, WorkItem: command.WorkItemID, BehaviorDigest: authority.Digest(raw), ProfileDigest: a.ProfileSHA256, ConfigurationDigest: config.Digest(), AssignmentDigest: authority.Digest(assignment), ExpiresAt: time.UnixMilli(command.ExpiresAt)}
	return prepared{run: run, command: command, binding: podtransport.Binding{Namespace: config.Namespace, WorkerImage: config.WorkerImage, MailboxImage: config.MailboxImage, RuntimeClass: config.SandboxRuntimeClass(), Assignment: assignment, Profile: config.Profile, ADev: config.ADev}, source: sourceRaw, tree: treeDigest, config: config, items: items, changes: changes, criteria: len(a.AcceptanceCriteria)}, nil
}

type currentAuthority struct {
	db       *store.DB
	policy   verificationflow.PolicyLoader
	load     Loader
	expected prepared
}

func (a currentAuthority) AuthorizeReview(ctx context.Context, run store.ReviewRun, claim store.ReviewClaim) (time.Time, error) {
	if !sameRun(run, a.expected.run) || claim.ID != run.ID {
		return time.Time{}, ErrReview
	}
	c, _, _, e := verificationflow.CurrentProof(ctx, a.db, a.policy, run.VerificationID)
	if e != nil || c != a.expected.command {
		return time.Time{}, ErrReview
	}
	config, e := loadConfiguration(ctx, a.load)
	if e != nil || config.Digest() != run.ConfigurationDigest {
		return time.Time{}, ErrReview
	}
	proof, e := a.db.ReadBehaviorProof(ctx, run.VerificationID)
	if e != nil || authority.Digest(proof) != run.BehaviorDigest {
		return time.Time{}, ErrReview
	}
	if a.db.CheckReviewClaim(ctx, claim) != nil {
		return time.Time{}, ErrReview
	}
	return claim.Until, nil
}

// testSelection returns the review's test selection context (issue #1001):
// the arguments of the bound manifest's verification that keep tests out of
// verification's run (execution.TestExclusionsOf) and the changed
// files whose tests they exclude, in changed order. Both come from the
// manifest the command's policy binds and the verified delta's paths, never
// from the candidate's content; a repository without a manifest or with a
// command that excludes no tests has neither, so its review assignment is
// unchanged.
func testSelection(load verificationflow.PolicyLoader, c verification.Command, changed []string) ([]string, []string, error) {
	p, _, _, e := load()
	if e != nil || p.Revision() != c.AuthorityRevision {
		return nil, nil, ErrReview
	}
	m, ok := project.BoundOrNone(c.Repository, p.ProjectSHA256)
	if !ok {
		return nil, nil, ErrReview
	}
	if m.Verification == nil {
		return nil, nil, nil
	}
	return execution.TestExclusionsOf(m), project.ExcludedTestFiles(*m.Verification, changed), nil
}

// excludedFilesNote is the review data's list of changed files whose tests
// verification's test selection excludes, or "" when there are none or the
// list does not fit the body bound after body: the prompt's rule still
// applies, and the reviewer can read the changed paths themselves, so a long
// issue never refuses a review that would have been prepared before.
func excludedFilesNote(body string, excluded []string) string {
	if len(excluded) == 0 {
		return ""
	}
	raw, _ := json.Marshal(excluded)
	note := "\n\nChanged files that verification's test selection excludes, so verification never executed their tests: " + string(raw) + "."
	if len(body)+len(note) > executor.MaxBodyBytes {
		return ""
	}
	return note
}

// executedTestsNote is the review data's list of the changed test files
// that verification executed and passed (issue #1022): the level
// substitution rule (executor.ReviewLevelSubstitutionRule) lets a
// stronger-level test stand in for a named level only if its file is listed
// here; same-level coverage is judged as before
// (executor.ReviewExecutedCoverageRule). It reads only the bound behavior
// proof's decision, never the candidate's content: the ExecutedTestFiles of
// a passed v2 decision (decide/v11) with a per-test report whose candidate
// runs all exited 0, minus any file verification's test selection excludes.
// It never falls back to the changed test files matching the test globs,
// which may be tests the runner skips, helpers or fixtures. When the report
// has passing classed cases that map to no changed file (a Go import path,
// a pytest class), the note says only that the mapping failed
// (UnmatchedExecutionNote). It is "" otherwise: no changed test files, a
// report without classes, a weak decision, or a decision from an earlier
// rule version, or when the note does not fit the body bound after body,
// like excludedFilesNote.
func executedTestsNote(body string, b verificationflow.BehaviorProof, excluded []string) string {
	if b.Version != verificationflow.BehaviorProofV2 {
		return ""
	}
	var d repositorytests.Decision
	if authority.DecodeStrict(b.Decision, &d) != nil || !d.Passed || len(d.Summary.ChangedTestFiles) == 0 {
		return ""
	}
	executed, confirmable := []string{}, false
	if d.Summary.TestReport && !d.Summary.Weak && d.Summary.CandidateExitCode == 0 && d.Summary.CandidateRuns >= 1 {
		skip := map[string]bool{}
		for _, path := range excluded {
			skip[path] = true
		}
		confirmable = true
		for _, path := range d.Summary.ExecutedTestFiles {
			if !skip[path] {
				executed = append(executed, path)
			}
		}
	}
	note := ""
	switch {
	case len(executed) > 0:
		raw, _ := json.Marshal(executed)
		note = "\n\nChanged test files that verification executed and passed (its candidate report has a passing test in each, every candidate run passed, and its test selection does not exclude them): " + string(raw) + "."
	case confirmable && d.Summary.ExecutedTestFilesUnmatched:
		note = "\n\n" + UnmatchedExecutionNote
	}
	if note == "" || len(body)+len(note) > executor.MaxBodyBytes {
		return ""
	}
	return note
}

// UnmatchedExecutionNote is the review data's fixed statement when the
// candidate report has passing cases with classes but none of its classes
// maps to a changed test file (Summary.ExecutedTestFilesUnmatched, for
// example a Go package import path or a pytest class): no level
// substitution may rely on a changed test file, and same-level coverage is
// judged as without the note. It never says that no test passed. A report
// without per-test classes gets no note at all.
const UnmatchedExecutionNote = "Verification's candidate report has per-test classes, but they could not be matched to the changed test files, so no level substitution may rely on a changed test file. This says nothing about whether those tests ran; same-level coverage is judged as usual."

// changesNote is the review data's deterministic list of the candidate's
// changes (reviewview.Changes.Note: changed candidate lines per file and the
// test methods added or modified per test file, issue #1026), or "" when
// there are none or it does not fit the body bound after body. Like
// excludedFilesNote it never refuses a review that fits without it.
func changesNote(body string, changes reviewview.Changes) string {
	note := changes.Note()
	if note == "" || len(body)+len(note) > executor.MaxBodyBytes {
		return ""
	}
	return note
}

// verificationSummary tells the reviewer what the repository's own tests
// showed (v2 proofs only). A weak decision needs the reviewer's judgement.
func verificationSummary(b verificationflow.BehaviorProof) string {
	if b.Version != verificationflow.BehaviorProofV2 {
		return ""
	}
	var d repositorytests.Decision
	if authority.DecodeStrict(b.Decision, &d) != nil {
		return ""
	}
	s := d.Summary
	files, _ := json.Marshal(s.ChangedTestFiles)
	text := fmt.Sprintf("Verification with the repository's own tests: baseline exit %d, candidate tests on the base code exit %d, candidate exit %d over %d runs, %d failing-to-passing tests, %d regressions. Changed test files: %s.",
		s.BaselineExitCode, s.CrossExitCode, s.CandidateExitCode, s.CandidateRuns, s.FailToPass, s.Regressions, files)
	if s.CompileFailToPass > 0 {
		compiled, _ := json.Marshal(s.CompileErrorFiles)
		text += fmt.Sprintf(" %d of the failing-to-passing tests count only because the base code could not compile the candidate's test files %s: this shows they depend on the change, not that they check the requested behaviour. Judge whether they do.",
			s.CompileFailToPass, compiled)
	}
	if s.CollectionFailToPass > 0 {
		collected, _ := json.Marshal(s.CollectionErrorFiles)
		text += fmt.Sprintf(" %d of the failing-to-passing tests count only because their test modules %s could not be imported (collected) on the base code: this is file-level evidence that the modules depend on the change, not that any test checks the requested behaviour, and a module that fails to import for an unrelated reason or whose tests assert nothing would count the same way. Judge whether they do.",
			s.CollectionFailToPass, collected)
	}
	if s.BaselineNoise > 0 || s.CrossNoise > 0 {
		text += fmt.Sprintf(" Not counted as failing-to-passing: %d tests already failing in the baseline, and %d tests failing on the base code in test files the candidate did not change. They pass on the candidate, but their failure on the base code does not show that they check the change; the count above excludes them.",
			s.BaselineNoise, s.CrossNoise)
	}
	if d.Reason == repositorytests.DependencyMaintenance && s.DependencyMaintenance {
		text += " This verification passed in dependency maintenance mode (an installation policy), not by a failing test: no test fails on the base code. It passed only because the candidate changes no test file, every other change upgrades a dependency to a strictly newer release resolved into a sealed overlay, and the repository's existing, unchanged test suite passes on the base code and on the candidate. That shows only that the existing tests still pass, not that behaviour is unchanged where they do not reach, nor that the update is the one requested or safe: judge whether the version changes match the issue, and request changes for anything else."
	}
	if s.Weak {
		text += " This is a weak result (no per-test report): it shows only that the changed tests fail on the base code. Judge whether they test the requested behaviour, rather than failing for another reason."
	}
	return text
}

// dependencyVersionsNote tells the reviewer which dependency versions the
// candidate's pom.xml files change (issue #1036), or "" when there are none
// or the note does not fit the body bound after body. Like the other notes it
// is optional context: a review that fits without it is prepared without it,
// and the reviewer can still read the changed POMs, which are in scope.
func dependencyVersionsNote(body string, b verificationflow.BehaviorProof) string {
	if b.Version != verificationflow.BehaviorProofV2 {
		return ""
	}
	var d repositorytests.Decision
	if authority.DecodeStrict(b.Decision, &d) != nil || len(d.Summary.DependencyVersionChanges) == 0 {
		return ""
	}
	note := "\n\nThe candidate changes dependency versions in pom.xml (nothing else in those files): " + dependencyVersionList(d.Summary.DependencyVersionChanges) +
		". Judge whether this is the update the issue asks for; a release missing from the offline dependency cache would have failed the candidate run."
	for _, c := range d.Summary.DependencyVersionChanges {
		if c.Added {
			note += " The added BOM import is accepted only because the issue names exactly this advised dependency override (issue #1531); dependency maintenance mode never accepts it, so it passed on a test that fails on the base code and passes with the candidate, but the rules do not check what that test asserts. Check that the new test asserts the resolved version of the advised package, not only a code change, and judge whether the import is the one the issue names."
			break
		}
	}
	var other []project.DependencyVersionChange
	for _, c := range d.Summary.DependencyVersionChanges {
		// An advised override's added import is named as such above.
		if !repositorytests.Upgrade(c) && !c.Added {
			other = append(other, c)
		}
	}
	if len(other) > 0 {
		// The direction is flagged: a downgrade or a removal is rarely what
		// an upgrade issue asks for.
		note += " Not an upgrade to a strictly newer release (a downgrade, a removed version, or versions that cannot be ordered): " +
			dependencyVersionList(other) + ". Judge whether that is intended."
	}
	if len(body)+len(note) > executor.MaxBodyBytes {
		return ""
	}
	return note
}

// maxDependencyVersionText bounds the rendered dependency version changes.
const maxDependencyVersionText = 4096

// dependencyVersionList renders a summary's dependency version changes as
// "path group:artifact old -> new" (or "-> removed, managed version applies"),
// naming the property of a property version update,
// in summary order. The fields are bounded to a conservative character set
// by the verifier; the text is bounded by maxDependencyVersionText, so the
// review body keeps its room (the decision the proof binds keeps the whole
// list).
func dependencyVersionList(changes []project.DependencyVersionChange) string {
	parts := make([]string, 0, len(changes))
	size := 0
	for i, c := range changes {
		if size > maxDependencyVersionText {
			parts = append(parts, fmt.Sprintf("and %d more", len(changes)-i))
			break
		}
		section := ""
		switch {
		case c.Added:
			part := fmt.Sprintf("%s %s:%s (advised override: BOM import added to dependencyManagement ahead of every other BOM import, as the issue's advised override names; moves all versions it manages) added at %s", c.Path, c.GroupID, c.ArtifactID, c.To)
			parts, size = append(parts, part), size+len(part)
			continue
		case c.Plugin:
			section = " (build plugin, moved with the platform BOM)"
		case c.BOM:
			section = " (BOM import in dependencyManagement: moves all versions it manages)"
		case c.Managed:
			section = " (dependencyManagement)"
		}
		to := c.To
		if to == "" {
			to = "removed, managed version applies"
		}
		if c.Property != "" {
			section += " via property " + c.Property
		}
		part := fmt.Sprintf("%s %s:%s%s %s -> %s", c.Path, c.GroupID, c.ArtifactID, section, c.From, to)
		parts, size = append(parts, part), size+len(part)
	}
	return strings.Join(parts, "; ")
}
