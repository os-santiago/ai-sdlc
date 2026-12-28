package project

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// ManifestVersion identifies the reviewed per-repository delivery declaration.
// A manifest is installation configuration: it is never read from the target
// repository, an issue or model output, and it grants no authority by itself.
const ManifestVersion = "ai-sdlc.project/v1"

// MaxManifestBytes bounds an installed manifest.
const MaxManifestBytes = 16 * 1024

// Manifest declares how the runtime delivers changes for one repository: how
// candidates are verified, which paths a publication may change, and the merge
// policy. Reference repositories have built-in manifests that express exactly
// their existing recipes, allowlists and merge policies.
type Manifest struct {
	Version      string        `json:"version"`
	Repository   string        `json:"repository"`
	BaseBranch   string        `json:"baseBranch"`
	Verification *Verification `json:"verification,omitempty"`
	Publication  Publication   `json:"publication"`
	Merge        Merge         `json:"merge"`
	Recipes      []Recipe      `json:"recipes,omitempty"`
	// Generation is optional and omitted when absent, so manifests without
	// it keep their canonical form and digest. It is a separate section, not
	// part of Verification, because the verifier's settings digest encodes
	// Verification.
	Generation *Generation `json:"generation,omitempty"`
	// Tekton is optional and omitted when absent (canonical form and digest
	// unchanged); see tekton.go.
	Tekton *Tekton `json:"tekton,omitempty"`
	// Delivery is optional and omitted when absent (canonical form and
	// digest unchanged); see delivery.go.
	Delivery *Delivery `json:"delivery,omitempty"`
}

// Verification runs the repository's own tests in the sandboxed verifier.
type Verification struct {
	Image            string   `json:"image"`
	Command          []string `json:"command"`
	WorkingDir       string   `json:"workingDir,omitempty"`
	TimeoutSeconds   int      `json:"timeoutSeconds"`
	CPU              string   `json:"cpu"`
	Memory           string   `json:"memory"`
	EphemeralStorage string   `json:"ephemeralStorage"`
	Network          string   `json:"network"`
	Result           Result   `json:"result"`
	Repeat           int      `json:"repeat"`
	TestGlobs        []string `json:"testGlobs"`
	// HarnessGlobs are files that change how tests run or report (build and
	// dependency files, test configuration, shared helpers, test data); a
	// candidate that changes one is refused.
	HarnessGlobs []string `json:"harnessGlobs,omitempty"`
	// Env adds reviewed variables for the toolchain (for example PATH or a
	// tool home inside the image). HOME, TMPDIR and the runner's fixed
	// variables cannot be overridden.
	Env map[string]string `json:"env,omitempty"`
	// Analysis is optional static analysis, omitted when absent so manifests
	// without it keep their canonical form, digest and verifier settings.
	Analysis *Analysis `json:"analysis,omitempty"`
	// Dependencies is an optional read-only dependency cache, omitted when
	// absent so manifests without it keep their canonical form, digest and
	// verifier settings. See dependencies.go.
	Dependencies *Dependencies `json:"dependencies,omitempty"`
	// Services are optional backing services the tests reach over the pod's
	// loopback (see Service). Omitted when absent, so manifests without
	// them keep their canonical form, digest and verifier settings.
	Services []Service `json:"services,omitempty"`
	// Format is an optional deterministic formatter the runtime runs on a
	// candidate before verification (see format.go). Omitted when absent,
	// so manifests without it keep their canonical form, digest and
	// verifier settings.
	Format *Format `json:"format,omitempty"`
}

// Analysis declares static analysis commands (for example go vet ./...) that
// the verifier runs, offline, in the same pinned image, working directory and
// environment as the tests, on the baseline and on the candidate. A command
// that passes on the baseline and fails on the candidate refuses it; a command
// that already fails on the baseline gives no signal for that candidate.
type Analysis struct {
	Commands       [][]string `json:"commands"`
	TimeoutSeconds int        `json:"timeoutSeconds"`
}

// Bounds of Analysis.
const (
	MaxAnalysisCommands       = 4
	MinAnalysisTimeoutSeconds = 10
	MaxAnalysisTimeoutSeconds = 300
	// MaxAnalysisTotalSeconds bounds all commands together: analysis runs
	// inside the same bounded verification command window as the tests.
	MaxAnalysisTotalSeconds = 600
)

func (a Analysis) validate(workingDir string) error {
	if len(a.Commands) == 0 || len(a.Commands) > MaxAnalysisCommands {
		return sizeErr("verification.analysis.commands", len(a.Commands), 1, MaxAnalysisCommands)
	}
	if a.TimeoutSeconds < MinAnalysisTimeoutSeconds || a.TimeoutSeconds > MaxAnalysisTimeoutSeconds {
		return outside("verification.analysis.timeoutSeconds", a.TimeoutSeconds, MinAnalysisTimeoutSeconds, MaxAnalysisTimeoutSeconds)
	}
	if len(a.Commands)*a.TimeoutSeconds > MaxAnalysisTotalSeconds {
		return invalid("verification.analysis", "runs %d commands x %d s = %d s, above the %d s total",
			len(a.Commands), a.TimeoutSeconds, len(a.Commands)*a.TimeoutSeconds, MaxAnalysisTotalSeconds)
	}
	if workingDir != "" && cleanPath(workingDir) != nil {
		return asField("verification.workingDir", cleanPath(workingDir))
	}
	for i, command := range a.Commands {
		if err := commandProblem(fmt.Sprintf("verification.analysis.commands[%d]", i), command); err != nil {
			return err
		}
	}
	return nil
}

// AnalysisCommands is the number of analysis commands, or 0 without analysis.
func (v Verification) AnalysisCommands() int {
	if v.Analysis == nil {
		return 0
	}
	return len(v.Analysis.Commands)
}

// Bounds of Verification.Env.
const (
	MaxEnv           = 16
	MaxEnvValueBytes = 1024
)

var (
	envName     = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	reservedEnv = map[string]bool{"HOME": true, "TMPDIR": true, "CI": true, "LC_ALL": true, "TZ": true}
)

// SearchPath returns the directories of a reviewed PATH entry, or nil.
func (v Verification) SearchPath() []string {
	if v.Env["PATH"] == "" {
		return nil
	}
	return strings.Split(v.Env["PATH"], ":")
}

func validEnv(env map[string]string) bool { return envProblem(env) == nil }

// envProblem names the verification.env entry that is refused. A variable is
// named only when its name is in the reviewed character set; its value never
// is.
func envProblem(env map[string]string) error {
	if len(env) > MaxEnv {
		return sizeErr("verification.env", len(env), 0, MaxEnv)
	}
	for _, name := range sortedKeys(env) {
		value := env[name]
		if !envName.MatchString(name) {
			return invalid("verification.env", "has a variable name outside [A-Z][A-Z0-9_]{0,63}")
		}
		field := keyField("verification.env", name)
		switch {
		case reservedEnv[name] || strings.HasPrefix(name, "LD_"):
			return invalid(field, "is reserved (HOME, TMPDIR, CI, LC_ALL, TZ and LD_* cannot be set)")
		case value == "":
			return invalid(field, "is empty")
		case len(value) > MaxEnvValueBytes:
			return invalid(field, "is %d bytes, above %d", len(value), MaxEnvValueBytes)
		case strings.IndexFunc(value, hiddenRune) >= 0:
			return invalid(field, "holds a control or format character")
		}
	}
	if path, ok := env["PATH"]; ok {
		for i, dir := range strings.Split(path, ":") {
			if !strings.HasPrefix(dir, "/") || (dir != "/" && cleanPath(dir[1:]) != nil) {
				return invalid("verification.env.PATH", "entry %d is not an absolute, clean directory", i+1)
			}
			// Tools come from the toolchain image, never from directories the
			// repository or the run can write.
			for _, writable := range []string{"/workspaces", "/tmp", "/runner"} {
				if dir == writable || strings.HasPrefix(dir, writable+"/") {
					return invalid("verification.env.PATH", "entry %d is under %s, which the run can write", i+1, writable)
				}
			}
		}
	}
	return nil
}

// Generation declares reviewed inputs for the generation sandbox. It requires
// Verification: the toolchain is copied from the verifier's pinned image.
type Generation struct {
	Toolchain *Toolchain `json:"toolchain"`
}

// Toolchain names a self-contained toolchain inside the verification image.
// Root is copied, bounded, into a volume the generation worker mounts
// read-only; Path lists directories under Root to put on the worker's PATH.
type Toolchain struct {
	Root string   `json:"root"`
	Path []string `json:"path"`
}

// Bounds of Toolchain.
const (
	MaxToolchainPath      = 8
	MaxToolchainRootBytes = 256
)

// toolchainExcluded are directories a toolchain root may not be or be under:
// the run's writable directories and kernel or device filesystems.
// Runtime, credential and writable locations: a service account token or host
// state must never be copied into a volume the generator can read.
var toolchainExcluded = []string{"/workspaces", "/tmp", "/runner", "/proc", "/sys", "/dev", "/run", "/var/run", "/var/tmp", "/etc"}

// ValidateToolchainRoot reports whether root is an absolute, clean directory
// path in the conservative character set, other than / and outside the run's
// writable and kernel directories.
func ValidateToolchainRoot(root string) error {
	if len(root) < 2 || len(root) > MaxToolchainRootBytes || root[0] != '/' || cleanPath(root[1:]) != nil {
		return invalid("path", "is not an absolute, clean directory of 2..%d bytes other than /", MaxToolchainRootBytes)
	}
	for _, excluded := range toolchainExcluded {
		if root == excluded || strings.HasPrefix(root, excluded+"/") {
			return invalid("path", "is or is under %s", excluded)
		}
	}
	return nil
}

func (g Generation) validate() error {
	if g.Toolchain == nil {
		return invalid("generation.toolchain", "is required")
	}
	return g.Toolchain.validate()
}

// generationEnvNames is the strict allowlist of verification.env names the
// generation toolchain receives: Go's, cgo's and Rust's. They reach SCC's own
// Node.js process as well as run_shell children, so nothing that configures
// Node.js, OpenSSL, the C library, a shell, Python, Git, npm, SCC or the
// launcher qualifies. Other variables stay verification-only.
var generationEnvNames = regexp.MustCompile(`^(GO[A-Z0-9]+|CGO_[A-Z0-9_]+|CARGO_[A-Z0-9_]+|RUST[A-Z0-9_]*)$`)

// writableValue matches a value that names the generation worker's writable
// workspace or scratch volume, for example GOCACHE=/workspaces/cache or
// GOFLAGS=-modfile=/scratch/go.mod.
var writableValue = regexp.MustCompile(`(^|[:=, ])/(workspaces|scratch)(/|$|[:, ])`)

// GenerationEnvName reports whether a verification variable reaches the
// generation toolchain.
func GenerationEnvName(name string) bool { return generationEnvNames.MatchString(name) }

// GenerationEnvValue reports whether a value may reach the generation
// toolchain: it must not name /workspaces or /scratch.
func GenerationEnvValue(value string) bool {
	if writableValue.MatchString(value) {
		return false
	}
	// A path that is not in canonical form (for example /opt/go/../../scratch)
	// could resolve to a writable volume the lexical check above misses.
	for _, token := range pathTokens.Split(value, -1) {
		if i := strings.IndexByte(token, '/'); i >= 0 && path.Clean(token[i:]) != token[i:] {
			return false
		}
	}
	return true
}

// pathTokens splits a value into the pieces that can hold a path: list
// entries, flag values, words and quoted or semicolon-separated parts.
var pathTokens = regexp.MustCompile(`[:=, \t;"']`)

// namesRoot reports whether s mentions root as a whole path component: root
// followed by the end of s or by a character that cannot continue a path
// component name ('/', a quote, ';' and so on). "/opt/go-old" does not name
// "/opt/go".
func namesRoot(root, s string) bool {
	for i := strings.Index(s, root); i >= 0; {
		end := i + len(root)
		if end == len(s) || !componentByte(s[end]) {
			return true
		}
		next := strings.Index(s[i+1:], root)
		if next < 0 {
			return false
		}
		i += 1 + next
	}
	return false
}

// ErrGenerationEnv refuses a manifest with generation.toolchain whose
// verification.env gives a toolchain variable a value under /workspaces or
// /scratch, the generator's writable volumes.
var ErrGenerationEnv = fmt.Errorf("%w: a verification.env variable passed to generation.toolchain (GO*, CGO_*, CARGO_*, RUST*) names /workspaces or /scratch, uses a non-canonical path, or names the toolchain root other than as a whole ':'-separated path entry", ErrManifest)

// ToolchainDirectory is where the generation worker mounts its copy of
// Toolchain.Root (executor.ToolchainDirectory). An absolute command and every
// toolchain variable entry under Root are relocated there.
const ToolchainDirectory = "/toolchain/root"

// MaxCommandArgBytes bounds one Verification.Command argument.
const MaxCommandArgBytes = 1024

// ErrGenerationLength refuses a manifest whose verification command or
// toolchain variable outgrows its bound once relocated to the worker's copy:
// a short root such as /go grows to /toolchain/root in every entry, and the
// executor rechecks the relocated values, so it would refuse every
// assignment while the manifest itself installed.
var ErrGenerationLength = fmt.Errorf("%w: the verification command or a verification.env variable passed to generation.toolchain exceeds its bound (%d bytes) once the toolchain root is relocated to %s", ErrManifest, MaxEnvValueBytes, ToolchainDirectory)

// underRoot reports whether p is root or a path below it.
func underRoot(root, p string) bool {
	return p == root || strings.HasPrefix(p, root+"/")
}

// componentByte reports whether b can continue a path component name.
func componentByte(b byte) bool {
	return b == '.' || b == '_' || b == '-' || b == '+' || b == '@' || b == '~' ||
		(b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// RelocateToolchainPath maps a path at or below root to the same path below
// dest, where the generation worker mounts the copy; any other path is
// returned unchanged.
func RelocateToolchainPath(root, dest, p string) string {
	if !underRoot(root, p) {
		return p
	}
	return dest + strings.TrimPrefix(p, root)
}

// RelocateToolchainValue maps every ':'-separated entry of value that is root
// or lies below it to dest (GOROOT=/usr/local/go becomes the copy). ok is
// false when value names root anywhere else (for example inside a flag such
// as -toolexec=/usr/local/go/x), which cannot be translated safely.
func RelocateToolchainValue(root, dest, value string) (string, bool) {
	entries := strings.Split(value, ":")
	for i, entry := range entries {
		if underRoot(root, entry) {
			if path.Clean(entry) != entry {
				return "", false
			}
			entries[i] = RelocateToolchainPath(root, dest, entry)
			continue
		}
		// Any other mention of root, including one attached to a flag such as
		// -I/opt/go/include or inside a file:// URL, cannot be translated.
		if namesRoot(root, entry) {
			return "", false
		}
	}
	return strings.Join(entries, ":"), true
}

// Validate reports whether t is a valid toolchain declaration. The executor
// rechecks the copy of it that an assignment carries.
func (t Toolchain) Validate() error { return t.validate() }

// ValidEnv reports whether env is a valid Verification.Env.
func ValidEnv(env map[string]string) bool { return validEnv(env) }

// ValidCommand reports whether command and workingDir are a valid
// Verification.Command and Verification.WorkingDir.
func ValidCommand(command []string, workingDir string) bool {
	if workingDir != "" && cleanPath(workingDir) != nil {
		return false
	}
	return commandProblem("command", command) == nil
}

// MaxCommandArgs bounds the words of one command.
const MaxCommandArgs = 32

// commandProblem names the refused word of a command by its position, never
// by its value.
func commandProblem(field string, command []string) error {
	if len(command) == 0 || len(command) > MaxCommandArgs {
		return sizeErr(field, len(command), 1, MaxCommandArgs)
	}
	for i, arg := range command {
		switch {
		case arg == "":
			return invalid(field, "argument %d is empty", i)
		case len(arg) > MaxCommandArgBytes:
			return invalid(field, "argument %d is %d bytes, above %d", i, len(arg), MaxCommandArgBytes)
		case strings.IndexFunc(arg, hiddenRune) >= 0:
			return invalid(field, "argument %d holds a control or format character", i)
		}
	}
	return nil
}

// ValidImage reports whether image is a pinned verification image reference.
func ValidImage(image string) bool { return pinnedImage.MatchString(image) }

func (t Toolchain) validate() error {
	if err := ValidateToolchainRoot(t.Root); err != nil {
		return asField("generation.toolchain.root", err)
	}
	if len(t.Path) == 0 || len(t.Path) > MaxToolchainPath {
		return sizeErr("generation.toolchain.path", len(t.Path), 1, MaxToolchainPath)
	}
	seen := map[string]bool{}
	for i, dir := range t.Path {
		field := fmt.Sprintf("generation.toolchain.path[%d]", i)
		if len(dir) > MaxToolchainRootBytes {
			return invalid(field, "is %d bytes, above %d", len(dir), MaxToolchainRootBytes)
		}
		if err := cleanPath(dir); err != nil {
			return asField(field, err)
		}
		if seen[dir] {
			return invalid(field, "repeats an earlier entry")
		}
		seen[dir] = true
	}
	return nil
}

type Result struct {
	ExitCode  bool   `json:"exitCode"`
	JUnitPath string `json:"junitPath,omitempty"`
}

// Publication bounds the files a candidate may change. Deny wins; a path no
// allow pattern matches is denied; repository automation is always denied.
type Publication struct {
	Allow           []string `json:"allow"`
	Deny            []string `json:"deny,omitempty"`
	MaxChangedFiles int      `json:"maxChangedFiles"`
	MaxChangedBytes int      `json:"maxChangedBytes"`
	MaxFileBytes    int      `json:"maxFileBytes"`
	// CommitIdentity is optional and omitted when absent, so manifests
	// without it keep their canonical form and digest. Absent means
	// DefaultCommitIdentity.
	CommitIdentity *CommitIdentity `json:"commitIdentity,omitempty"`
	// OutOfScopeModules optionally lists the repository's other top-level
	// modules: directories publication never takes (issue #1353). Admission
	// scope fit refuses an issue whose declarations name only these modules
	// (scope-out-of-bounds) instead of treating them as unknown names. It
	// grants and denies no path: publication still reads Allow and Deny
	// only. Omitted when absent, so manifests without it keep their
	// canonical form and digest.
	OutOfScopeModules []string `json:"outOfScopeModules,omitempty"`
}

// MaxOutOfScopeModules bounds publication.outOfScopeModules.
const MaxOutOfScopeModules = 64

// MaxOutOfScopeModuleBytes bounds each publication.outOfScopeModules entry.
const MaxOutOfScopeModuleBytes = 256

// CommitIdentity is the author and committer of every commit a publication
// creates, and the identity of its Signed-off-by trailer.
type CommitIdentity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// DefaultCommitIdentity is a neutral identity. The reserved .invalid domain
// (RFC 2606) never resolves, so the address cannot be delivered to, or
// attributed to, any real person or forge account.
var DefaultCommitIdentity = CommitIdentity{Name: "ai-sdlc[bot]", Email: "noreply@ai-sdlc.invalid"}

// Identity returns the configured commit identity, or the default.
func (p Publication) Identity() CommitIdentity {
	if p.CommitIdentity == nil {
		return DefaultCommitIdentity
	}
	return *p.CommitIdentity
}

var commitEmail = regexp.MustCompile(`^[A-Za-z0-9._%+-]{1,64}@[A-Za-z0-9-]{1,63}(\.[A-Za-z0-9-]{1,63})+$`)

// Validate refuses an identity that Git would rewrite or that could change
// the meaning of a commit header. Git trims whitespace and the characters
// . , : ; < > " \ ' from both ends of a name, and a name cannot hold an angle
// bracket or a line break. A rewritten identity would make the commit the
// forge stores differ from the commit the runtime planned. Unicode white
// space is also refused at either end (a forge may trim it), and line and
// paragraph separators anywhere.
func (c CommitIdentity) Validate() error {
	if len(c.Name) == 0 || len(c.Name) > 100 || !utf8.ValidString(c.Name) || strings.ContainsAny(c.Name, "<>") ||
		strings.IndexFunc(c.Name, hiddenRune) >= 0 || strings.IndexFunc(c.Name, separatorRune) >= 0 ||
		gitCrud(c.Name[0]) || gitCrud(c.Name[len(c.Name)-1]) || spaceEnd(c.Name) {
		return invalid("publication.commitIdentity.name", "must be 1..100 bytes of UTF-8 without <, >, control or separator characters, "+
			"and must not start or end with white space or . , : ; < > \" \\ '")
	}
	if len(c.Email) > 254 || !commitEmail.MatchString(c.Email) {
		return invalid("publication.commitIdentity.email", "is not a plain address of at most 254 bytes (local@domain.tld)")
	}
	return nil
}

func separatorRune(r rune) bool { return unicode.In(r, unicode.Zl, unicode.Zp) }

func spaceEnd(s string) bool {
	first, _ := utf8.DecodeRuneInString(s)
	last, _ := utf8.DecodeLastRuneInString(s)
	return unicode.IsSpace(first) || unicode.IsSpace(last)
}

func gitCrud(b byte) bool { return b <= ' ' || strings.IndexByte(".,:;<>\"\\'", b) >= 0 }

type Merge struct {
	RulesetID      int64   `json:"rulesetID"`
	Required       []Check `json:"required"`
	StrictChecks   bool    `json:"strictChecks"`
	ResolveThreads bool    `json:"resolveThreads"`
	HumanApprovals int     `json:"humanApprovals"`
}

type Check struct {
	Context string `json:"context"`
	AppID   int64  `json:"appID"`
}

// Recipe names a reviewed verification plug-in, such as a per-issue oracle.
type Recipe struct {
	Name   string `json:"name"`
	Marker string `json:"marker"`
}

var (
	ErrManifest = errors.New("invalid project manifest")
	// GitHub names are case-insensitive: manifests use the lowercase form.
	// The same pattern as the publication schema (migration 0038), so a valid
	// manifest can always be published.
	repositoryName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}/[a-z0-9][a-z0-9._-]{0,99}$`)
	branchName     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}(/[A-Za-z0-9_][A-Za-z0-9._-]{0,99}){0,4}$`)
	// Paths and globs use a conservative character set: no Unicode format
	// characters, lookalikes or shell metacharacters.
	pathChars    = regexp.MustCompile(`^[A-Za-z0-9._@+/-]+$`)
	globChars    = regexp.MustCompile(`^[A-Za-z0-9._@+/*?-]+$`)
	pinnedImage  = regexp.MustCompile(`^[a-z0-9.-]+(:[0-9]{1,5})?(/[a-z0-9._-]+)+@sha256:[a-f0-9]{64}$`)
	cpuQuantity  = regexp.MustCompile(`^([1-9][0-9]{0,3}m|[1-8])$`)
	byteQuantity = regexp.MustCompile(`^([1-9][0-9]{0,4}Mi|([1-9]|[1-5][0-9]|6[0-4])Gi)$`)
	recipeName   = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*/v[1-9][0-9]{0,2}$`)
	// Repository automation and Git metadata are never publishable.
	alwaysDenied      = []string{".github/**", "**/.gitmodules", "**/.gitattributes", "**/CODEOWNERS"}
	maxPublishedBytes = 4 * 1024 * 1024
)

// ParseManifest decodes an installed manifest strictly (unknown fields and
// duplicate keys are refused) and validates it.
func ParseManifest(raw []byte) (Manifest, error) {
	var m Manifest
	// Object keys must be ASCII (escaped or literal): encoding/json folds
	// Unicode keys (for example U+017F to "s"), which would let a duplicate
	// key escape the strict decoder. Values may use JSON escapes.
	if len(raw) == 0 || len(raw) > MaxManifestBytes {
		return Manifest{}, invalid("manifest", "is %d bytes; it needs 1..%d", len(raw), MaxManifestBytes)
	}
	if err := asciiKeys(raw); err != nil {
		return Manifest{}, err
	}
	// The decoder's own message may quote input; the refusal names the rule.
	if authority.DecodeStrict(raw, &m) != nil {
		return Manifest{}, invalid("manifest", "is not strict ai-sdlc.project/v1 JSON (an unknown field, a duplicate key, a wrong type or trailing data)")
	}
	if err := explicitMerge(raw); err != nil {
		return Manifest{}, err
	}
	if err := m.Validate(); err != nil {
		// Every validator returns an ErrManifest that names the field and
		// the rule (FieldError) or a reviewed sentinel (ErrGenerationEnv,
		// ErrGenerationLength, ErrServiceBudget, ErrReactorSelection, which
		// names the option, a reviewed manifest value). Anything else is
		// collapsed, so no unreviewed message leaves the parser.
		if errors.Is(err, ErrManifest) {
			return Manifest{}, err
		}
		return Manifest{}, ErrManifest
	}
	return m, nil
}

func asciiKeys(raw []byte) error {
	var doc any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&doc) != nil {
		return invalid("manifest", "is not JSON")
	}
	nonASCII := invalid("manifest", "has an object key with a non-ASCII character")
	var walk func(any) error
	walk = func(v any) error {
		switch value := v.(type) {
		case map[string]any:
			for key, child := range value {
				if strings.IndexFunc(key, func(r rune) bool { return r > 0x7f }) >= 0 || walk(child) != nil {
					return nonASCII
				}
			}
		case []any:
			for _, child := range value {
				if walk(child) != nil {
					return nonASCII
				}
			}
		}
		return nil
	}
	return walk(doc)
}

// explicitMerge requires the merge booleans and approval count to be stated,
// so an omitted field cannot silently weaken the merge policy.
func explicitMerge(raw []byte) error {
	var doc struct {
		Merge map[string]json.RawMessage `json:"merge"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return invalid("merge", "is not a JSON object")
	}
	for _, field := range []string{"strictChecks", "resolveThreads", "humanApprovals"} {
		if _, ok := doc.Merge[field]; !ok {
			return invalid("merge."+field, "must be stated explicitly")
		}
	}
	return nil
}

// Digest is the canonical sha256 of the manifest (its re-marshalled struct,
// not the installed file bytes), suitable for binding into signed policy.
func (m Manifest) Digest() string {
	return authority.Digest(m.Canonical())
}

// Canonical is the manifest's canonical JSON: struct field order, no HTML
// escaping (which would emit \\u escapes the parser refuses) and no trailing
// newline. ParseManifest accepts it and Digest hashes it.
func (m Manifest) Canonical() []byte {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(m)
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

func (m Manifest) Validate() error {
	if m.Version != ManifestVersion {
		return invalid("version", "must be %s", ManifestVersion)
	}
	if !validRepository(m.Repository) {
		return invalid("repository", "must be a lowercase owner/name")
	}
	if !branchName.MatchString(m.BaseBranch) || strings.Contains(m.BaseBranch, "..") || m.BaseBranch == "HEAD" ||
		strings.HasSuffix(m.BaseBranch, ".lock") {
		return invalid("baseBranch", "is not a valid branch name")
	}
	if m.Verification == nil && len(m.Recipes) == 0 {
		return invalid("verification", "is required when no recipes are declared")
	}
	if m.Verification != nil {
		if err := m.Verification.validate(); err != nil {
			return err
		}
	}
	if m.Generation != nil && m.Verification == nil {
		return invalid("generation", "requires verification (the toolchain is copied from verification.image)")
	}
	if m.Generation != nil {
		if err := m.Generation.validate(); err != nil {
			return err
		}
	}
	if m.Generation != nil {
		root := m.Generation.Toolchain.Root
		for name, value := range m.Verification.Env {
			if !GenerationEnvName(name) {
				continue
			}
			relocated, ok := RelocateToolchainValue(root, ToolchainDirectory, value)
			if !GenerationEnvValue(value) || !ok || !GenerationEnvValue(relocated) {
				return ErrGenerationEnv
			}
			// The executor rechecks the relocated value against the same bound.
			if len(relocated) > MaxEnvValueBytes {
				return ErrGenerationLength
			}
		}
		if len(RelocateToolchainPath(root, ToolchainDirectory, m.Verification.Command[0])) > MaxCommandArgBytes {
			return ErrGenerationLength
		}
	}
	if m.Tekton != nil {
		if err := m.Tekton.validate(m); err != nil {
			return err
		}
	}
	if m.Delivery != nil {
		if err := m.Delivery.validate(m); err != nil {
			return err
		}
	}
	if m.Verification != nil && m.Verification.Format != nil {
		if err := m.Verification.Format.formatScopeProblem(m.Publication); err != nil {
			return err
		}
	}
	if err := m.Publication.validate(); err != nil {
		return err
	}
	if err := m.Merge.validate(); err != nil {
		return err
	}
	if len(m.Recipes) > 8 {
		return sizeErr("recipes", len(m.Recipes), 0, 8)
	}
	seen := map[string]bool{}
	for i, r := range m.Recipes {
		field := fmt.Sprintf("recipes[%d]", i)
		switch {
		case !recipeName.MatchString(r.Name):
			return invalid(field+".name", "is not a recipe name such as name/v1")
		case r.Marker != "required" && r.Marker != "none":
			return invalid(field+".marker", "must be required or none")
		case seen[r.Name]:
			return invalid(field+".name", "repeats an earlier recipe")
		}
		seen[r.Name] = true
	}
	return nil
}

func validRepository(repository string) bool {
	if !repositoryName.MatchString(repository) {
		return false
	}
	for _, part := range strings.Split(repository, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// Validate reports whether the settings satisfy the reviewed manifest rules
// on their own, as the offline runner and the workload compiler receive them.
func (v Verification) Validate() error { return v.validate() }

// hiddenRune reports control and format characters (bidirectional overrides,
// zero-width characters), which would make a reviewed value read differently
// from what runs.
func hiddenRune(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }

// Bounds of Verification.
const (
	MinVerificationTimeoutSeconds = 30
	MaxVerificationTimeoutSeconds = 600
	MaxVerificationRepeat         = 3
	MaxTestGlobs                  = 32
	MaxHarnessGlobs               = 64
)

// The reviewed quantity forms, named in refusals.
const (
	cpuForm  = "must be a CPU quantity 1..8 or 1m..9999m"
	byteForm = "must be a quantity 1Mi..99999Mi or 1Gi..64Gi"
)

func (v Verification) validate() error {
	switch {
	case !pinnedImage.MatchString(v.Image):
		return invalid("verification.image", "must be a lowercase registry/repository reference pinned by @sha256 digest")
	case len(v.Command) == 0 || len(v.Command) > MaxCommandArgs:
		return sizeErr("verification.command", len(v.Command), 1, MaxCommandArgs)
	case v.TimeoutSeconds < MinVerificationTimeoutSeconds || v.TimeoutSeconds > MaxVerificationTimeoutSeconds:
		return outside("verification.timeoutSeconds", v.TimeoutSeconds, MinVerificationTimeoutSeconds, MaxVerificationTimeoutSeconds)
	case !cpuQuantity.MatchString(v.CPU):
		return invalid("verification.cpu", cpuForm)
	case !byteQuantity.MatchString(v.Memory):
		return invalid("verification.memory", byteForm)
	case !byteQuantity.MatchString(v.EphemeralStorage):
		return invalid("verification.ephemeralStorage", byteForm)
	case v.Network != "none":
		return invalid("verification.network", "must be none")
	case !v.Result.ExitCode:
		return invalid("verification.result.exitCode", "must be true")
	case v.Repeat < 1 || v.Repeat > MaxVerificationRepeat:
		return outside("verification.repeat", v.Repeat, 1, MaxVerificationRepeat)
	case len(v.TestGlobs) == 0 || len(v.TestGlobs) > MaxTestGlobs:
		return sizeErr("verification.testGlobs", len(v.TestGlobs), 1, MaxTestGlobs)
	case len(v.HarnessGlobs) > MaxHarnessGlobs:
		return sizeErr("verification.harnessGlobs", len(v.HarnessGlobs), 0, MaxHarnessGlobs)
	}
	if err := envProblem(v.Env); err != nil {
		return err
	}
	if err := servicesProblem(v.Services); err != nil {
		return err
	}
	for i, g := range v.HarnessGlobs {
		if err := validGlob(g); err != nil {
			return asField(fmt.Sprintf("verification.harnessGlobs[%d]", i), err)
		}
	}
	if v.WorkingDir != "" {
		if err := cleanPath(v.WorkingDir); err != nil {
			return asField("verification.workingDir", err)
		}
	}
	if err := commandProblem("verification.command", v.Command); err != nil {
		return err
	}
	if v.Analysis != nil {
		if err := v.Analysis.validate(v.WorkingDir); err != nil {
			return err
		}
	}
	if v.Dependencies != nil {
		if err := v.Dependencies.validate(); err != nil {
			return err
		}
	}
	if v.Format != nil {
		if err := v.Format.validate(v.WorkingDir); err != nil {
			return err
		}
	}
	if v.Dependencies != nil {
		option, unreadable := selectsReactorProjects(v)
		if unreadable != "" {
			return unreadableCommandError(unreadable)
		}
		if option != "" {
			return reactorSelectionError(option)
		}
	}
	if v.Result.JUnitPath != "" {
		if err := cleanPath(v.Result.JUnitPath); err != nil {
			return asField("verification.result.junitPath", err)
		}
	}
	// Only manifests with services are bounded here, so every manifest
	// accepted before services existed stays valid.
	if len(v.Services) > 0 && v.LongestRunSeconds() > MaxVerificationSeconds {
		return ErrServiceBudget
	}
	for i, g := range v.TestGlobs {
		if err := validGlob(g); err != nil {
			return asField(fmt.Sprintf("verification.testGlobs[%d]", i), err)
		}
	}
	return nil
}

// Validate applies the manifest's publication rules to p alone.
func (p Publication) Validate() error { return p.validate() }

func (p Publication) validate() error {
	switch {
	case len(p.Allow) == 0 || len(p.Allow) > 64:
		return sizeErr("publication.allow", len(p.Allow), 1, 64)
	case len(p.Deny) > 64:
		return sizeErr("publication.deny", len(p.Deny), 0, 64)
	case p.MaxChangedFiles < 1 || p.MaxChangedFiles > 200:
		return outside("publication.maxChangedFiles", p.MaxChangedFiles, 1, 200)
	case p.MaxChangedBytes < 1 || p.MaxChangedBytes > maxPublishedBytes:
		return outside("publication.maxChangedBytes", p.MaxChangedBytes, 1, maxPublishedBytes)
	case p.MaxFileBytes < 1 || p.MaxFileBytes > p.MaxChangedBytes:
		return invalid("publication.maxFileBytes", "%d is outside 1..maxChangedBytes (%d)", p.MaxFileBytes, p.MaxChangedBytes)
	}
	if p.CommitIdentity != nil {
		if err := p.CommitIdentity.Validate(); err != nil {
			return err
		}
	}
	if err := validOutOfScopeModules(p.OutOfScopeModules); err != nil {
		return err
	}
	for i, g := range p.Allow {
		if err := validGlob(g); err != nil {
			return asField(fmt.Sprintf("publication.allow[%d]", i), err)
		}
	}
	for i, g := range p.Deny {
		if err := validGlob(g); err != nil {
			return asField(fmt.Sprintf("publication.deny[%d]", i), err)
		}
	}
	return nil
}

// validOutOfScopeModules accepts at most MaxOutOfScopeModules distinct
// module directories, each a clean relative path of at most
// MaxOutOfScopeModuleBytes in the
// manifest's path character set, without wildcards and not the repository
// root.
func validOutOfScopeModules(modules []string) error {
	if len(modules) > MaxOutOfScopeModules {
		return sizeErr("publication.outOfScopeModules", len(modules), 0, MaxOutOfScopeModules)
	}
	seen := map[string]bool{}
	for i, m := range modules {
		field := fmt.Sprintf("publication.outOfScopeModules[%d]", i)
		if len(m) > MaxOutOfScopeModuleBytes {
			return invalid(field, "is %d bytes, above %d", len(m), MaxOutOfScopeModuleBytes)
		}
		if err := cleanPath(m); err != nil {
			return asField(field, err)
		}
		if strings.ContainsAny(m, "*?") {
			return invalid(field, "must not hold a wildcard")
		}
		if seen[m] {
			return invalid(field, "repeats an earlier entry")
		}
		seen[m] = true
	}
	return nil
}

func (m Merge) validate() error {
	switch {
	case m.RulesetID < 1:
		return invalid("merge.rulesetID", "must be at least 1")
	case len(m.Required) == 0 || len(m.Required) > 16:
		return sizeErr("merge.required", len(m.Required), 1, 16)
	case m.HumanApprovals < 0 || m.HumanApprovals > 6:
		return outside("merge.humanApprovals", m.HumanApprovals, 0, 6)
	}
	seen := map[string]bool{}
	for i, c := range m.Required {
		field := fmt.Sprintf("merge.required[%d]", i)
		switch {
		case c.Context == "" || len(c.Context) > 128 || strings.IndexFunc(c.Context, hiddenRune) >= 0:
			return invalid(field+".context", "must be 1..128 bytes without control or format characters")
		case c.AppID < 1:
			return invalid(field+".appID", "must be at least 1")
		case seen[c.Context]:
			return invalid(field+".context", "repeats an earlier required check")
		}
		seen[c.Context] = true
	}
	return nil
}

// AlwaysDenied returns the repository automation and Git metadata patterns
// every publication refuses, whatever the manifest allows (a copy).
func AlwaysDenied() []string { return append([]string(nil), alwaysDenied...) }

// MaxPublishedFileBytes is the writer's own per-file bound, below any
// manifest's maxFileBytes that is larger.
const MaxPublishedFileBytes = 512 * 1024

// The enumerated reasons a candidate is outside a manifest's publication
// policy (publication.CheckScope). Verification refuses such a candidate with
// one of them before any pod runs, and publication stops on one at once:
// both are deterministic. They name the reason class only, never a path.
const (
	// OutOfPublicationScope: a changed path no allow pattern matches, or one
	// a deny pattern or the always-denied automation matches; a deleted file
	// or a mode change; or content publication cannot write (empty, not
	// UTF-8 text, or holding a NUL byte).
	OutOfPublicationScope = "out-of-publication-scope"
	// DeltaTooLarge: more changed files than maxChangedFiles, a file larger
	// than maxFileBytes, or more bytes in total than maxChangedBytes.
	DeltaTooLarge = "delta-too-large"
)

// AlreadySatisfied is the repository-tests decision of a candidate that
// changes only test files whose new tests already pass on the base code
// (repositorytests.Decide, decide/v7, issue #1100): the requested behaviour
// appears to exist already. It is named here, beside the other decisions the
// store and the flow console must know, because they cannot import the rules.
const AlreadySatisfied = "already-satisfied"

// ModuleMismatch is the verification decision of a candidate that changes
// only modules other than the one its issue explicitly declares (issue
// #1353, scopefit.ModuleMismatch), decided before any verification pod
// runs. Like the publication scope refusals it is repairable once with
// fixed feedback, which names the declared module. It names the class only,
// never a path.
const ModuleMismatch = "module-mismatch"

// CandidateDependenciesUnavailable is the repository-tests infrastructure
// decision of a candidate whose runs failed only because the offline cache
// lacks an artifact its dependency version update needs
// (repositorytests.Decide, decide/v6, issue #1082). The verifier stops it as
// uncertain, never as a refusal; since schema 69 its stop record names it
// (issue #1092), so the store and the flow console know it too.
const CandidateDependenciesUnavailable = "candidate-dependencies-unavailable"

// VerificationTimeout and VerificationOutOfMemory are the repository-tests
// infrastructure decisions of a verification whose baseline, cross or
// candidate run the runner observed being killed: by the verification
// timeout (timeoutSeconds), or by the kernel's out-of-memory killer
// (repositorytests.Decide, decide/v9, issue #1303). Like
// CandidateDependenciesUnavailable, the verifier stops them as uncertain,
// never as a refusal; since schema 74 their stop record names them, so the
// store and the flow console know them too.
const (
	VerificationTimeout     = "verification-timeout"
	VerificationOutOfMemory = "verification-out-of-memory"
)

// VerificationWindow is the infrastructure decision of a verification whose
// runs were still going when the signed verification command's window was
// about to end (issue #1852): the window, not the manifest's run budget
// (runs-deadline), bounded them. Like VerificationTimeout, the verifier stops
// it as uncertain, never as a refusal; since schema 108 its stop record
// names it, so the store and the flow console know it too.
const VerificationWindow = "verification-window"

// Allows reports whether a publication may change the repository path.
// Paths must be clean, relative and slash-separated; deny patterns (including
// the always-denied repository automation) win over allow patterns.
func (p Publication) Allows(file string) bool {
	if cleanPath(file) != nil {
		return false
	}
	for _, g := range append(append([]string{}, alwaysDenied...), p.Deny...) {
		if matchGlob(g, file) {
			return false
		}
	}
	for _, g := range p.Allow {
		if matchGlob(g, file) {
			return true
		}
	}
	return false
}

// MatchesHarness reports whether a path is part of the test harness.
func (v Verification) MatchesHarness(file string) bool {
	// The files that define the dependency set are always harness: the
	// cache was filled, with network access, from the base revision's. The
	// verifier accepts only a dependency version update of a pom.xml (see
	// VersionUpdatable and DependencyVersionChanges).
	return v.matchesHarnessGlobs(file) || v.MatchesDependencies(file)
}

// MatchesHarnessGlobs reports whether one of the manifest's own harness
// globs (not only the dependency key globs) matches a path.
func (v Verification) MatchesHarnessGlobs(file string) bool { return v.matchesHarnessGlobs(file) }

// matchesHarnessGlobs reports whether one of the manifest's own harness globs
// matches a path.
func (v Verification) matchesHarnessGlobs(file string) bool {
	if cleanPath(file) != nil {
		return false
	}
	for _, g := range v.HarnessGlobs {
		if matchGlob(g, file) {
			return true
		}
	}
	return false
}

// MatchesTest reports whether a path is one of the repository's test files.
func (v Verification) MatchesTest(file string) bool {
	if cleanPath(file) != nil {
		return false
	}
	for _, g := range v.TestGlobs {
		if matchGlob(g, file) {
			return true
		}
	}
	return false
}

// CleanPath reports whether p is a clean, relative, slash-separated
// repository path in the conservative character set.
func CleanPath(p string) error { return cleanPath(p) }

// errUncleanPath is cleanPath's refusal; asField names the field it was for.
var errUncleanPath = invalid("path", "is not a clean relative path of 1..1024 bytes in [A-Za-z0-9._@+/-] without ., .. or .git segments")

func cleanPath(p string) error {
	if p == "" || len(p) > 1024 || !pathChars.MatchString(p) || strings.HasPrefix(p, "/") ||
		strings.HasSuffix(p, "/") || path.Clean(p) != p {
		return errUncleanPath
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return errUncleanPath
		}
	}
	return nil
}

// validGlob accepts slash-separated segments made of literal characters, `*`
// and `?` within a segment, and `**` as a whole segment matching zero or more
// segments. Character classes and brace alternation are refused.
func validGlob(g string) error {
	if g == "" || len(g) > 256 || !globChars.MatchString(g) || strings.HasPrefix(g, "/") || strings.HasSuffix(g, "/") {
		return invalid("glob", "is not a relative glob of 1..256 bytes in [A-Za-z0-9._@+/*?-]")
	}
	previous, doubles := "", 0
	for _, part := range strings.Split(g, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return invalid("glob", "has an empty, ., .. or .git segment")
		}
		if (strings.Contains(part, "**") && part != "**") || (part == "**" && previous == "**") {
			return invalid("glob", "uses ** other than as a whole segment, or repeats it")
		}
		if part == "**" {
			doubles++
		}
		previous = part
	}
	if doubles > 4 {
		return invalid("glob", "has %d ** segments, above 4", doubles)
	}
	return nil
}

// matchGlob is a dynamic program over (pattern segment, path segment): it is
// O(len(pattern) * len(path)) for any mix of `**` segments.
func matchGlob(g, file string) bool {
	pattern, parts := strings.Split(g, "/"), strings.Split(file, "/")
	// reach[j] reports whether pattern[:i] matches parts[:j].
	reach := make([]bool, len(parts)+1)
	reach[0] = true
	for _, segment := range pattern {
		next := make([]bool, len(parts)+1)
		if segment == "**" {
			seen := false
			for j := range reach {
				seen = seen || reach[j]
				next[j] = seen
			}
		} else {
			for j := 1; j <= len(parts); j++ {
				if reach[j-1] {
					if ok, err := path.Match(segment, parts[j-1]); err == nil && ok {
						next[j] = true
					}
				}
			}
		}
		reach = next
	}
	return reach[len(parts)]
}

//go:embed builtin/*.json
var builtin embed.FS

// Builtin returns the reviewed manifest of a reference repository. It
// expresses exactly that repository's existing recipe, publication allowlist
// and merge policy.
func Builtin(repository string) (Manifest, bool) {
	name := map[string]string{Homedir: "builtin/homedir.json", Saferus: "builtin/saferus.json"}[repository]
	if name == "" {
		return Manifest{}, false
	}
	raw, err := builtin.ReadFile(name)
	if err != nil {
		return Manifest{}, false
	}
	m, err := ParseManifest(raw)
	if err != nil || m.Repository != repository {
		return Manifest{}, false
	}
	return m, true
}
