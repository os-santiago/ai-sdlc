// Package executor defines the hidden, bounded SCC workload boundary. Its input
// is prepared by a trusted controller; parsing it is not execution authority.
package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/contextpack"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repair"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

const (
	AssignmentVersion  = "ai-sdlc.executor-assignment/v1"
	ProfileVersion     = "ai-sdlc.executor-profile/v1"
	MaxAssignmentBytes = 64 * 1024
	// MaxBodyBytes bounds an assignment's issue body (with any controller
	// context a review appends to it).
	MaxBodyBytes = 32 * 1024
	// MaxReviewItemsBytes bounds the encoded ExternalReviewItems member of a
	// review assignment: at most 16 KiB of fenced items plus at most ten
	// declared IDs. A review assignment may exceed MaxAssignmentBytes by
	// exactly that member, so the items never push an otherwise valid review
	// over the bound; every other assignment keeps MaxAssignmentBytes.
	MaxReviewItemsBytes = 20 * 1024
	// MaxContextPackBytes bounds the encoded ContextPack member of a
	// generation assignment, which may exceed MaxAssignmentBytes by exactly
	// that member, like ExternalReviewItems for a review. The two members
	// exclude each other and the pack's room is within the review items'
	// room, so the wire bound below is unchanged.
	MaxContextPackBytes = contextpack.MaxBytes
	// MaxWireAssignmentBytes is the largest assignment any transport or
	// reader accepts; ParseAssignment applies the precise bound.
	MaxWireAssignmentBytes = MaxAssignmentBytes + MaxReviewItemsBytes
	MaxProfileBytes        = 16 * 1024
)

// The context pack's room lies within the review items' room (they exclude
// each other), which keeps MaxWireAssignmentBytes; this fails to compile
// otherwise.
var _ = [MaxReviewItemsBytes - MaxContextPackBytes - len(`,"contextPack":`)]struct{}{}

var ErrInvalid = errors.New("invalid executor assignment or profile")
var uuidPattern = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

type Assignment struct {
	Version            string             `json:"version"`
	WorkItemID         string             `json:"workItemId"`
	Attempt            int                `json:"attempt"`
	Repository         string             `json:"repository"`
	SourceSHA          string             `json:"sourceSHA"`
	TreeSHA256         string             `json:"treeSHA256"`
	ProfileSHA256      string             `json:"profileSHA256"`
	AuthorityRevision  string             `json:"authorityRevision"`
	IssueNumbers       []int              `json:"issueNumbers"`
	Title              string             `json:"title"`
	Body               string             `json:"body"`
	AcceptanceCriteria []string           `json:"acceptanceCriteria"`
	ExpiresAt          int64              `json:"expiresAt"`
	Repair             *repair.Assignment `json:"repair,omitempty"`
	// Workspace is installation-controlled context for the prompt, never
	// issue text: WorkspaceOfflineTests when the repository is verified with
	// its own tests offline and the generator's workspace cannot run them.
	Workspace string `json:"workspace,omitempty"`
	// Toolchain is the repository's self-contained toolchain from its
	// reviewed manifest; it requires WorkspaceOfflineTests. Omitted keeps
	// the original assignment bytes and workload.
	Toolchain *Toolchain `json:"toolchain,omitempty"`
	// Verification is the reviewed manifest's verification command, named in
	// the prompt of an offline workspace without a toolchain (a toolchain
	// already carries it). It requires WorkspaceOfflineTests and excludes
	// Toolchain. Omitted keeps the original assignment bytes.
	Verification *Verification `json:"verification,omitempty"`
	// Tools are the generator tools the reviewed manifest declares (its
	// tekton.tools with their targets). They are offered only when the
	// profile also enables tools. Omitted keeps the original assignment bytes.
	Tools *generatortools.Spec `json:"tools,omitempty"`
	// ExternalReview is one bounded repair round of third-party review
	// threads on the published pull request (externalreview). It excludes
	// Repair. Omitted keeps the original assignment bytes.
	ExternalReview *externalreview.Assignment `json:"externalReview,omitempty"`
	// ExternalReviewItems is independent review context only: the sanitized
	// items of the round an external review repair candidate addressed and
	// the IDs its generator declared. The reviewer judges each declared item.
	// It excludes Repair and ExternalReview. Omitted keeps the original
	// assignment bytes, prompt and review.
	ExternalReviewItems *externalreview.ReviewItems `json:"externalReviewItems,omitempty"`
	// ContextPack is the bounded repository context the controller selected
	// deterministically from the verified workspace for this issue (the
	// files and symbols it names, their modules and nearby tests), so the
	// generator starts from analysis and edits instead of exploration. It is
	// generation context only and excludes ExternalReviewItems. Omitted keeps
	// the original assignment bytes and prompt.
	ContextPack *contextpack.Pack `json:"contextPack,omitempty"`
	// ModelCalls is the first attempt's model call allocation when the
	// work item budget keeps a repair reserve (the profile allows a repair,
	// #955). The model mailbox serves at most ModelCalls calls (CallLimit,
	// #957) and then ends the generation on its step budget (exported and
	// captured for verification and review) before the call ledger refuses
	// a call; SCC keeps the profile's step budget. First attempts only;
	// omitted keeps the original assignment bytes and no call limit.
	ModelCalls int `json:"modelCalls,omitempty"`
	// Publication is the reviewed manifest's publication scope: the paths a
	// published change may touch and its size limits (#982). The prompt
	// states it, so the generator keeps its change publishable, and a
	// publication scope repair names it. Installation-controlled, never
	// issue or model text; omitted (no installed manifest, or a reference
	// recipe with its exact file set) keeps the original assignment bytes and
	// prompt.
	Publication *Publication `json:"publication,omitempty"`
	// TestExclusions are the arguments of the reviewed manifest's
	// verification command that keep tests out of verification's run
	// (project.TestExclusions, issue #1001), for example
	// -Dtest=!UIResourceTests,!*IT. The generation and review prompts state
	// them, so new acceptance tests go where verification runs them and the
	// review counts only executed tests as coverage. Installation-controlled,
	// never issue or model text; omitted (no manifest, or a command that
	// excludes no tests) keeps the original assignment bytes and prompt.
	TestExclusions []string `json:"testExclusions,omitempty"`
	// Analysis is the reviewed manifest's static analysis commands
	// (verification.analysis), which verification runs on the candidate
	// and whose new failure refuses it as "candidate-analysis" (issue
	// #1872). The generation prompt lists them, and a candidate-analysis
	// repair names the failed one. Installation-controlled, never issue or
	// model text; omitted (no manifest or no analysis) keeps the original
	// assignment bytes and prompt.
	Analysis *Analysis `json:"analysis,omitempty"`
}

// Analysis is installation-controlled assignment context, never issue or
// model text: verification.analysis.commands and verification.workingDir
// from the repository's reviewed project manifest. It only informs the
// prompt.
type Analysis struct {
	Commands   [][]string `json:"commands"`
	WorkingDir string     `json:"workingDir,omitempty"`
}

// valid applies the manifest's own command rules to every command, within
// the manifest's command count.
func (a Analysis) valid() bool {
	if len(a.Commands) < 1 || len(a.Commands) > project.MaxAnalysisCommands {
		return false
	}
	for _, command := range a.Commands {
		if !project.ValidCommand(command, a.WorkingDir) {
			return false
		}
	}
	return true
}

// testExclusions are the assignment's TestExclusions with their patterns, or
// nil when any argument is not one exclusion that project.ParseTestExclusion
// parses, or repeats one (ParseAssignment refuses such an assignment).
func testExclusions(args []string) []project.TestExclusion {
	if len(args) == 0 || len(args) > project.MaxTestExclusions {
		return nil
	}
	exclusions := make([]project.TestExclusion, 0, len(args))
	seen := map[string]bool{}
	for _, arg := range args {
		e, ok := project.ParseTestExclusion(arg)
		if !ok || seen[arg] {
			return nil
		}
		seen[arg] = true
		exclusions = append(exclusions, e)
	}
	return exclusions
}

// Publication is installation-controlled assignment context: the allow and
// deny patterns and size limits of the repository's reviewed manifest
// (project.Publication without its commit identity). It informs the prompt
// and the launcher's scope check before handoff (scope_check.go), which
// grants nothing; verification and publication enforce the manifest itself.
type Publication struct {
	Allow           []string `json:"allow"`
	Deny            []string `json:"deny,omitempty"`
	MaxChangedFiles int      `json:"maxChangedFiles"`
	MaxChangedBytes int      `json:"maxChangedBytes"`
	MaxFileBytes    int      `json:"maxFileBytes"`
}

// valid applies the manifest's own publication rules (bounded counts, safe
// glob characters), so every pattern the prompt states is reviewed data.
func (p Publication) valid() bool {
	return p.project().Validate() == nil
}

// Verification is installation-controlled assignment context, never issue or
// model text: verification.command and verification.workingDir from the
// repository's reviewed project manifest. It only informs the prompt.
type Verification struct {
	Command    []string `json:"command"`
	WorkingDir string   `json:"workingDir,omitempty"`
}

// Profile contains reviewed local bounds, never arbitrary shell commands,
// URLs, mounts, environment or credentials. Durable provider quotas are separate.
type Profile struct {
	Version    string `json:"version"`
	Model      string `json:"model"`
	MaxSteps   int    `json:"maxSteps"`
	MaxSeconds int    `json:"maxSeconds"`
	MaxTokens  int    `json:"maxTokens"`
	ADevSHA256 string `json:"aDevSHA256"`
	MaxRepairs int    `json:"maxRepairs,omitempty"`
	// CallSeconds is the per-model-call window (SCC wait, mailbox wait and the
	// call reservation). Omitted keeps the original 60 s window and identical
	// workloads; slower installed models select 60-600 s, within MaxSeconds.
	CallSeconds int `json:"callSeconds,omitempty"`
	// Tools enables generator tools backed by Tekton catalog runs (an MCP
	// server in SCC's trusted configuration and the mailbox tool route).
	// Omitted keeps the original configuration and workloads.
	Tools *ToolProfile `json:"tools,omitempty"`
	// VerdictReask permits the review broker one bounded re-ask per review
	// when the reviewer's answer breaks only the answer format (see
	// docs/operations/review-model-guard.md). Reviewer profiles only; omitted
	// keeps the original fail-closed policy and identical profile digests.
	VerdictReask bool `json:"verdictReask,omitempty"`
	// VerificationRepair lets a "candidate-failed", "candidate-analysis",
	// missing-tests ("no-test-change", "no-failing-test") or publication scope
	// ("out-of-publication-scope", "delta-too-large") verification refusal of a
	// generation derive a repair (docs/operations/verification-repair.md).
	// Generation profiles only, present only as true and only with
	// maxRepairs 1 (the shared budget) or 2 (MaxRepairsPerKind). Bound into the original signed generation through the
	// profile digest, so enabling it later never authorizes repair of an
	// earlier candidate; omitted keeps identical profile digests.
	VerificationRepair bool `json:"verificationRepair,omitempty"`
}

// MaxRepairsPerKind is the per-kind repair budget (issue #1876): maxRepairs
// 2 allows one verification repair and one review repair per issue, so at
// most three attempts, and a repair never follows a repair of the same kind.
// It is legal only in a generation profile with verificationRepair. A
// profile with maxRepairs 1 keeps the shared budget (one repair of either
// kind) and its exact bytes and digest.
const MaxRepairsPerKind = 2

// RepairAllowed reports whether the profile allows any repair (maxRepairs 1
// or 2): the opt-in every repair path requires.
func (p Profile) RepairAllowed() bool {
	return p.MaxRepairs == 1 || p.MaxRepairs == MaxRepairsPerKind
}

// PerKindRepairs reports whether the profile has the per-kind repair budget,
// so a repair of one kind may follow a repair of the other kind.
func (p Profile) PerKindRepairs() bool {
	return p.MaxRepairs == MaxRepairsPerKind && p.VerificationRepair && p.Version == ProfileVersion
}

// MaxRepairAttempt is the highest attempt a repair child can have under the
// profile: 2 with the shared budget, 3 with the per-kind budget, and 1 (no
// repair child) without repairs.
func (p Profile) MaxRepairAttempt() int {
	switch {
	case p.PerKindRepairs():
		return 3
	case p.RepairAllowed():
		return 2
	}
	return 1
}

// ToolProfile bounds the generator's tool calls: how many and how long each
// may take. It is installation configuration; which tools and targets exist
// comes from the repository's reviewed manifest (Assignment.Tools). Tool time
// is spent inside the generation's own MaxSeconds, because the generator waits
// for each result.
type ToolProfile struct {
	Calls   int `json:"calls"`
	Seconds int `json:"seconds"`
}

// Bounds of ToolProfile.
const (
	MaxToolCalls   = 8
	MinToolSeconds = 120
	MaxToolSeconds = 900
)

// validate keeps the runtime rule an installed profile always met: the tool
// window within maxSeconds. The room the model needs around a tool call is an
// installation rule (tools/candidate_install.py tool_room), so a profile that
// is already installed keeps loading in every component after an upgrade.
func (t ToolProfile) validate(maxSeconds int) error {
	if t.Calls < 1 || t.Calls > MaxToolCalls || t.Seconds < MinToolSeconds || t.Seconds > MaxToolSeconds || t.Seconds > maxSeconds {
		return ErrInvalid
	}
	return nil
}

const (
	DefaultCallSeconds = 60
	MaxCallSeconds     = 600
)

// CallWindow is the bounded wait for one model call.
func (p Profile) CallWindow() time.Duration {
	if p.CallSeconds == 0 {
		return DefaultCallSeconds * time.Second
	}
	return time.Duration(p.CallSeconds) * time.Second
}

// BaseSeconds is the default generation budget the fixed executor bounds
// were sized for. Every bound below equals its original value at or below it.
const BaseSeconds = 600

// MaxGenerationSeconds is the largest reviewed generation budget (a
// profile's maxSeconds). Every bound that grows with the budget (the Pod
// deadline, the launcher's process bound, SCC's margin, the lifecycle claim
// and the command lifetime) derives from it and stays below the one-hour
// bound every command verifier enforces. It was 900 s before issue #986;
// every bound at or below 900 s is unchanged.
const MaxGenerationSeconds = 1800

// The launcher's bounds before it starts the generation's clock: the start
// wait for the worker's start marker (which covers the source import) and the
// baseline. The lifecycle claim reserves both (store.ClaimLauncherSeconds).
const (
	StartWait     = 60 * time.Second
	BaselineBound = 20 * time.Second
)

// CaptureSeconds is the time kept after a generation for SCC's exit, export
// and candidate capture: the lifecycle claim's capture margin
// (store.ClaimCaptureSeconds).
const CaptureSeconds = 60

// RepairGenerationSeconds is a repair child's generation budget at now: its
// profile's maxSeconds, cut so that the generation ends CaptureSeconds before
// the command expires. A child's expiry can be cut (for example by an
// external review round's deadline), and its lifecycle claim ends no later
// than that expiry, so without the margin export and capture would have no
// time left. ok is false when no second of generation remains.
func RepairGenerationSeconds(maxSeconds int, expiresAt int64, now time.Time) (int, bool) {
	remaining := int(time.UnixMilli(expiresAt).Sub(now)/time.Second) - CaptureSeconds
	if remaining < 1 {
		return 0, false
	}
	return min(maxSeconds, remaining), true
}

// extraSeconds is the reviewed generation time above BaseSeconds (0-1,200).
func (p Profile) extraSeconds() int {
	return max(0, min(p.MaxSeconds, MaxGenerationSeconds)-BaseSeconds)
}

// SCCSeconds is the generation budget handed to SCC. SCC checks its time budget
// only before each model call and never interrupts one in flight, so a
// deadline one call window plus SCC's 15 s provider-wait slack before the
// launcher's kill at MaxSeconds lets the last call it starts answer (or time out
// at the mailbox); SCC then ends gracefully with exit 22 and its summary instead
// of being killed with exit 124. The margin comes only from seconds above the
// 600 s default and is capped at an eighth of the budget: the default profile
// gives SCC exactly the 600 s it had before, and a larger budget never gives
// SCC less than that. Reviewer profiles keep their original budget.
func SCCSeconds(p Profile) int {
	if p.Version != ProfileVersion {
		return p.MaxSeconds
	}
	margin := min(int((p.CallWindow()+15*time.Second)/time.Second), p.MaxSeconds/8, p.extraSeconds())
	return p.MaxSeconds - margin
}

// PodDeadlineSeconds is the executor Pod's activeDeadlineSeconds: the original
// 1,020 s plus the generation seconds above 600 (1,320 s at 900, at most
// 2,220 s at 1,800). The
// Pod therefore keeps the same 160 s beyond the lifecycle claim (MaxSeconds
// plus store.ClaimOverheadSeconds, 260 s) at every reviewed budget, and the
// default workload is unchanged. The Pod is created after the claim starts,
// so it always outlives the claim by at least that much.
func PodDeadlineSeconds(p Profile) int {
	return 1020 + p.extraSeconds()
}

// ProcessSeconds is the launcher's absolute bound from process start: the
// original 980 s plus the generation seconds above 600 (1,280 s at 900, at
// most 2,180 s at 1,800). It
// keeps 380 s beyond MaxSeconds for the bounded start wait (60 s), baseline
// (20 s), source verification and SCC exit, and always ends 40 s before the
// Pod deadline.
func ProcessSeconds(p Profile) int {
	return 980 + p.extraSeconds()
}

// DefaultProcessSeconds bounds the launcher before its reviewed profile has
// been read, and whenever that profile cannot be read (the run then fails).
const DefaultProcessSeconds = 980

func strictBound(raw []byte, expected string, maximum int, keys []string, value any) error {
	if len(raw) == 0 || len(raw) > maximum || !utf8.Valid(raw) || !workspacebundle.ValidDigest(expected) || workspacebundle.Digest(raw) != expected || authority.DecodeStrict(raw, value) != nil {
		return ErrInvalid
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || len(fields) != len(keys) {
		return ErrInvalid
	}
	for _, key := range keys {
		v, ok := fields[key]
		if !ok || bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			return ErrInvalid
		}
	}
	return nil
}
func parseProfile(raw []byte, expected, version string) (Profile, error) {
	var p Profile
	keys := []string{"version", "model", "maxSteps", "maxSeconds", "maxTokens", "aDevSHA256"}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) == nil && fields["maxRepairs"] != nil && version == ProfileVersion {
		keys = append(keys, "maxRepairs")
	}
	window := fields["callSeconds"] != nil
	if window {
		keys = append(keys, "callSeconds")
	}
	tools := fields["tools"] != nil
	if tools {
		keys = append(keys, "tools")
	}
	reask := fields["verdictReask"] != nil
	if reask {
		keys = append(keys, "verdictReask")
	}
	verificationRepair := fields["verificationRepair"] != nil
	if verificationRepair {
		keys = append(keys, "verificationRepair")
	}
	if strictBound(raw, expected, MaxProfileBytes, keys, &p) != nil || p.Version != version || !modelPattern.MatchString(p.Model) || p.MaxSteps < 1 || p.MaxSteps > modelmailbox.MaxRequests || p.MaxSeconds < 1 || p.MaxSeconds > MaxGenerationSeconds || p.MaxTokens < 1 || p.MaxTokens > 8192 || !workspacebundle.ValidDigest(p.ADevSHA256) {
		return Profile{}, ErrInvalid
	}
	// 1 is the shared repair budget; 2 is the per-kind budget (one
	// verification repair and one review repair), which needs both kinds and
	// so verificationRepair (checked below), in generation profiles only.
	if p.MaxRepairs < 0 || p.MaxRepairs > MaxRepairsPerKind || (p.MaxRepairs == MaxRepairsPerKind && (version != ProfileVersion || !p.VerificationRepair)) {
		return Profile{}, ErrInvalid
	}
	if window && (p.CallSeconds < DefaultCallSeconds || p.CallSeconds > MaxCallSeconds || p.CallSeconds > p.MaxSeconds) {
		return Profile{}, ErrInvalid
	}
	if tools && (version != ProfileVersion || p.Tools == nil || p.Tools.validate(p.MaxSeconds) != nil) {
		return Profile{}, ErrInvalid
	}
	// Present only as true, so one setting has one signed encoding.
	if reask && (version != ReviewProfileVersion || !p.VerdictReask) {
		return Profile{}, ErrInvalid
	}
	if verificationRepair && (version != ProfileVersion || !p.VerificationRepair || p.MaxRepairs < 1) {
		return Profile{}, ErrInvalid
	}
	return p, nil
}

// Generation parsing remains purpose-specific: a reviewer profile cannot be
// substituted into an installed generation controller.
func ParseProfile(raw []byte, expected string) (Profile, error) {
	return parseProfile(raw, expected, ProfileVersion)
}

const ReviewProfileVersion = "ai-sdlc.reviewer-profile/v1"

func ParseReviewProfile(raw []byte, expected string) (Profile, error) {
	p, err := parseProfile(raw, expected, ReviewProfileVersion)
	if err != nil || p.MaxSteps > 8 || p.MaxSeconds > 180 {
		return Profile{}, ErrInvalid
	}
	return p, nil
}
func parseWorkloadProfile(raw []byte, expected string) (Profile, error) {
	if p, err := ParseProfile(raw, expected); err == nil {
		return p, nil
	}
	return ParseReviewProfile(raw, expected)
}

// WorkspaceOfflineTests marks an assignment whose repository is verified
// with its own tests in independent offline verification.
const WorkspaceOfflineTests = "offline-repository-tests"

func ParseAssignment(raw []byte, expected string, now time.Time) (Assignment, error) {
	var a Assignment
	keys := []string{"version", "workItemId", "attempt", "repository", "sourceSHA", "treeSHA256", "profileSHA256", "authorityRevision", "issueNumbers", "title", "body", "acceptanceCriteria", "expiresAt"}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) == nil && fields["repair"] != nil {
		keys = append(keys, "repair")
	}
	if fields["workspace"] != nil {
		keys = append(keys, "workspace")
	}
	if fields["toolchain"] != nil {
		keys = append(keys, "toolchain")
	}
	if fields["verification"] != nil {
		keys = append(keys, "verification")
	}
	if fields["tools"] != nil {
		keys = append(keys, "tools")
	}
	if fields["externalReview"] != nil {
		keys = append(keys, "externalReview")
	}
	if fields["externalReviewItems"] != nil {
		keys = append(keys, "externalReviewItems")
	}
	if fields["contextPack"] != nil {
		keys = append(keys, "contextPack")
	}
	if fields["modelCalls"] != nil {
		keys = append(keys, "modelCalls")
	}
	if fields["publication"] != nil {
		keys = append(keys, "publication")
	}
	if fields["testExclusions"] != nil {
		keys = append(keys, "testExclusions")
	}
	if fields["analysis"] != nil {
		keys = append(keys, "analysis")
	}
	room := reviewItemsBytes(fields["externalReviewItems"]) + memberRoom(fields["contextPack"], "contextPack", MaxContextPackBytes)
	if strictBound(raw, expected, MaxWireAssignmentBytes, keys, &a) != nil || len(raw) > MaxAssignmentBytes+room || a.Version != AssignmentVersion || !uuidPattern.MatchString(a.WorkItemID) || a.Attempt < 1 || a.Attempt > 16 || len(a.Repository) > 256 || !repoPattern.MatchString(a.Repository) || !workspacebundle.ValidSourceSHA(a.SourceSHA) || !workspacebundle.ValidDigest(a.TreeSHA256) || !workspacebundle.ValidDigest(a.ProfileSHA256) || !workspacebundle.ValidDigest(a.AuthorityRevision) {
		return Assignment{}, ErrInvalid
	}
	if a.Repair != nil && (a.Attempt < 2 || a.Attempt > 3 || !a.Repair.Valid() || a.TreeSHA256 != a.Repair.Reference.ParentTreeSHA256) {
		return Assignment{}, ErrInvalid
	}
	// An external review round is admitted only before its own deadline, not
	// just before the assignment's expiry.
	if a.ExternalReview != nil && (a.Repair != nil || a.Attempt < 2 || !a.ExternalReview.Valid() || now.UnixMilli() >= a.ExternalReview.Lineage.DeadlineAt) {
		return Assignment{}, ErrInvalid
	}
	if a.ExternalReviewItems != nil && (a.Repair != nil || a.ExternalReview != nil || !a.ExternalReviewItems.Valid()) {
		return Assignment{}, ErrInvalid
	}
	if a.ContextPack != nil && (a.ExternalReviewItems != nil || a.ContextPack.Valid() != nil) {
		return Assignment{}, ErrInvalid
	}
	if fields["modelCalls"] != nil && (a.ModelCalls < 1 || a.ModelCalls > modelmailbox.MaxRequests || a.Attempt != 1 || a.Repair != nil || a.ExternalReview != nil || a.ExternalReviewItems != nil) {
		return Assignment{}, ErrInvalid
	}
	if a.Workspace != "" && a.Workspace != WorkspaceOfflineTests {
		return Assignment{}, ErrInvalid
	}
	if a.Toolchain != nil && (a.Workspace != WorkspaceOfflineTests || !a.Toolchain.valid()) {
		return Assignment{}, ErrInvalid
	}
	if a.Verification != nil && (a.Workspace != WorkspaceOfflineTests || a.Toolchain != nil || !project.ValidCommand(a.Verification.Command, a.Verification.WorkingDir)) {
		return Assignment{}, ErrInvalid
	}
	if a.Tools != nil && a.Tools.Validate() != nil {
		return Assignment{}, ErrInvalid
	}
	if a.Publication != nil && !a.Publication.valid() {
		return Assignment{}, ErrInvalid
	}
	if fields["testExclusions"] != nil && testExclusions(a.TestExclusions) == nil {
		return Assignment{}, ErrInvalid
	}
	if fields["analysis"] != nil && (a.Analysis == nil || !a.Analysis.valid()) {
		return Assignment{}, ErrInvalid
	}
	for _, part := range strings.Split(a.Repository, "/") {
		if part == "." || part == ".." {
			return Assignment{}, ErrInvalid
		}
	}
	if len(a.IssueNumbers) < 1 || len(a.IssueNumbers) > 16 || len(a.AcceptanceCriteria) < 1 || len(a.AcceptanceCriteria) > 8 || len(a.Title) > 256 || strings.TrimSpace(a.Title) == "" || len(a.Body) > MaxBodyBytes || strings.TrimSpace(a.Body) == "" {
		return Assignment{}, ErrInvalid
	}
	seen := map[int]bool{}
	for _, issue := range a.IssueNumbers {
		if issue < 1 || issue > 2147483647 || seen[issue] {
			return Assignment{}, ErrInvalid
		}
		seen[issue] = true
	}
	for _, criterion := range a.AcceptanceCriteria {
		if strings.TrimSpace(criterion) == "" || len(criterion) > 4096 {
			return Assignment{}, ErrInvalid
		}
	}
	expires := time.UnixMilli(a.ExpiresAt)
	if !expires.After(now) || expires.After(now.Add(time.Hour)) {
		return Assignment{}, ErrInvalid
	}
	return a, nil
}

// StepBudgetExitCode is the launcher's own exit code for an SCC generation
// that ended with SCC's exit 22 (BUDGET_EXCEEDED) on its tool-step budget. It
// is outside SCC's documented codes, and the launcher never passes an
// arbitrary SCC code through, so it cannot be produced any other way. The
// controller exports the candidate of such a run, when the workspace holds a
// change, for independent verification and review; it is not success.
const StepBudgetExitCode = candidate.StepBudgetExitCode

// TimeBudgetExitCode is the launcher's own exit code for an SCC generation
// that ended with SCC's exit 22 once SCC's time budget had elapsed on the
// launcher's clocks (budgetExitCode). Like StepBudgetExitCode it is outside
// SCC's documented codes; the controller exports such a run's candidate
// when the workspace holds a change and the claim still has room for it.
const TimeBudgetExitCode = candidate.TimeBudgetExitCode

// budgetExitCode classifies SCC's exit 22 from facts the launcher measures
// itself, never from SCC's output, summary or audit log, which the generated
// tools can write. The pinned SCC ends a generation run with exit 22 for its
// time budget or its step budget only (no token budget is configured: the
// launcher's environment and arguments set none), and it checks the time
// budget first, on the wall clock (Date.now), measured from a start later
// than the launcher's own clock starts. The launcher reads the same interval
// on its monotonic clock and on the wall clock. The monotonic clock stops
// while a host or VM is suspended, and the wall clock can be stepped, so only
// when both readings are strictly below SCC's time budget (the larger is
// compared) can the time budget not have ended the run: it is the step
// budget. At or after that point the run ended on its time budget, or on a
// step budget reached at the same moment (which looks the same): either way
// on a budget, so it is TimeBudgetExitCode. SCC ends a time-budget run only
// between steps (it checks before each model call), so the workspace holds
// what its completed tool steps wrote; the launcher kills SCC's process group
// before it exits, so nothing writes to the workspace after the exit.
// Reviewer runs always keep exit 22. A change of the worker image's
// SCC_ENGINE_PIN must recheck that SCC still orders its budget checks this way.
func budgetExitCode(p Profile, monotonic, wall time.Duration) int {
	if p.Version != ProfileVersion {
		return 22
	}
	elapsed := max(monotonic, wall)
	if elapsed >= 0 && elapsed < time.Duration(SCCSeconds(p))*time.Second {
		return StepBudgetExitCode
	}
	return TimeBudgetExitCode
}

// reviewItemsBytes is the room an ExternalReviewItems member may take beyond
// MaxAssignmentBytes: its encoded value and key, at most
// MaxReviewItemsBytes; none without the member.
func reviewItemsBytes(member json.RawMessage) int {
	return memberRoom(member, "externalReviewItems", MaxReviewItemsBytes)
}

// memberRoom is the room a bounded member may take beyond MaxAssignmentBytes:
// its encoded value and key when the value is at most maximum bytes; none
// without the member or beyond the bound.
func memberRoom(member json.RawMessage, key string, maximum int) int {
	if member == nil || len(member) > maximum {
		return 0
	}
	return len(member) + len(`,"":`) + len(key)
}
