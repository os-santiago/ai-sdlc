package repositorytests

import (
	"context"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/failuresummary"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// CandidateAnalysis is the decide reason of a candidate refused because an
// analysis command (verification.analysis) passed on the base and failed on
// the candidate. With verification repair enabled it is repairable once with
// an analysis summary (AnalysisSummary, issue #1872).
const CandidateAnalysis = "candidate-analysis"

// Analysis findings (issue #1872): which locations a failing analysis
// command's tool reported, for a candidate-analysis repair.
//
// Trust boundary: the output of an analysis command is written by a tool
// that reads repository code, the candidate's included, so the candidate can
// shape what it prints (a message quoting a name, a forged line). Only a
// known tool's own location lines are read, the tool is identified from the
// reviewed manifest's argv (never from the output), and only the tokens in
// the location and code positions are kept: a clean relative path inside the
// analysed workspace, bounded positions and a code of the tool's strict
// pattern. The message is never kept. A line cut at the capture bound, or
// with any part outside those shapes, is dropped and the findings are marked
// truncated. The verifier then keeps a path only when the candidate changed
// it (AnalysisSummary). A forged line can therefore add at most a
// strictly-shaped location in a file the candidate itself changed; the
// summary is never evidence (Decide ignores it).

// Known analysis tools, from the manifest's argv.
const (
	analysisRuffCheck    = "ruff-check"
	analysisRuffFormat   = "ruff-format"
	analysisGoVet        = "go-vet"
	analysisGolangciLint = "golangci-lint"
)

// analysisTool names the known tool a reviewed analysis argv runs, or "":
// ruff check (also the implicit "ruff ." and "python -m ruff check"),
// ruff format --check, go vet, golangci-lint run.
func analysisTool(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	program := path.Base(argv[0])
	args := argv[1:]
	if (program == "python" || program == "python3") && len(args) >= 2 && args[0] == "-m" && args[1] == "ruff" {
		program, args = "ruff", args[2:]
	}
	switch program {
	case "ruff":
		// The subcommand is the first word that is neither an option nor
		// the value of ruff's one value-taking global option, --config.
		sub := ""
		for i := 0; i < len(args); i++ {
			if args[i] == "--config" {
				i++
				continue
			}
			if !strings.HasPrefix(args[i], "-") {
				sub = args[i]
				break
			}
		}
		switch sub {
		case "format":
			for _, arg := range args {
				if arg == "--check" {
					return analysisRuffFormat
				}
			}
			return ""
		case "check":
			return analysisRuffCheck
		case "", "format-check":
			return ""
		}
		// "ruff PATH" is the implicit check of older ruff releases; any
		// other subcommand (rule, version, server, ...) is unknown.
		// An argv that also names a subcommand after the word read as
		// the path (an option value this reader does not know) is
		// ambiguous: unknown, so its repair names only the command.
		if strings.ContainsAny(sub, "./") && !slices.Contains(args, "check") && !slices.Contains(args, "format") {
			return analysisRuffCheck
		}
		return ""
	case "go":
		if len(args) > 0 && args[0] == "vet" {
			return analysisGoVet
		}
	case "golangci-lint":
		for _, arg := range args {
			if arg == "run" {
				return analysisGolangciLint
			}
		}
	}
	return ""
}

var (
	// ruff's concise form, and its full form before 0.12: "path:line:col:
	// CODE message". The code is the next token and must match ruffCode.
	ruffLocated = regexp.MustCompile(`^([^\s:]+):([0-9]{1,8}):([0-9]{1,6}): (\S+)(?: |$)`)
	// ruff's full form since 0.12: a header "CODE message" (optionally
	// "CODE [*] message"), then " --> path:line:col" on the next line.
	ruffHeader = regexp.MustCompile(`^(\S+) `)
	ruffArrow  = regexp.MustCompile(`^ *--> ([^\s:]+):([0-9]{1,8}):([0-9]{1,6})$`)
	ruffCode   = regexp.MustCompile(`^[A-Z]{1,5}[0-9]{1,4}$`)
	// ruff format --check: one "Would reformat: path" line per file, or,
	// in the full output form of recent releases, the fixed header
	// ruffUnformatted followed by a ruffArrow line (a whole-file finding:
	// its line and column are dropped with the header).
	ruffReformat    = regexp.MustCompile(`^Would reformat: (\S+)$`)
	ruffUnformatted = "unformatted: File would be reformatted"
	// go vet: "path.go:line[:col]: message", with "vet: " before a type
	// checking error. Text output names no analyzer, so there is no code.
	goVetLocated = regexp.MustCompile(`^(?:vet: )?([^\s:]+\.go):([0-9]{1,8})(?::([0-9]{1,6}))?: \S`)
	// golangci-lint's text form: "path:line[:col]: message (linter)"; the
	// code is the trailing linter name, after the last space.
	golangciLocated = regexp.MustCompile(`^([^\s:]+):([0-9]{1,8})(?::([0-9]{1,6}))?: \S.* \(([^()\s]+)\)$`)
	golangciCode    = regexp.MustCompile(`^[a-z][a-z0-9]{1,31}$`)
)

// AnalysisFindings is the analysis detail of a run's result line (Run.
// AnalysisFindings): for each failing analysis command of the run, its index,
// exit code and the locations its known tool reported (failuresummary.
// AnalysisFailure), in command order. Truncated reports that a location was
// dropped (cut, malformed, outside the workspace, credential-shaped or over
// MaxAnalysisFindings). Only a runner given SummarizeArgument emits it, only
// on a run with a failing analysis command. Never evidence.
type AnalysisFindings struct {
	Commands  []failuresummary.AnalysisFailure `json:"commands"`
	Truncated bool                             `json:"truncated"`
}

// validAnalysisFindings checks a result line's AnalysisFindings against its
// own analysis exit codes: at least one entry, each for a command the line
// reports as failed, with that exit code, within the summary's bounds.
func validAnalysisFindings(r Run) bool {
	f := r.AnalysisFindings
	if f == nil {
		return true
	}
	if len(f.Commands) == 0 || !failuresummary.ValidAnalysisFailures(f.Commands) {
		return false
	}
	for _, c := range f.Commands {
		if c.Command >= len(r.Analysis) || r.Analysis[c.Command] != c.ExitCode {
			return false
		}
	}
	return true
}

// analysisCollector reads one analysis command's output lines for its known
// tool's locations.
type analysisCollector struct {
	tool       string
	workspace  string
	workingDir string
	literals   []string
	// room is how many findings the run may still keep.
	room      int
	findings  []failuresummary.AnalysisFinding
	seen      map[failuresummary.AnalysisFinding]bool
	truncated bool
	// pending is a ruff full-form header's code awaiting its "-->" line;
	// pendingOK is set when such a header was just read.
	pending   string
	pendingOK bool
}

func newAnalysisCollector(tool, workspace, workingDir string, literals []string, room int) *analysisCollector {
	return &analysisCollector{tool: tool, workspace: workspace, workingDir: workingDir, literals: literals, room: room, seen: map[failuresummary.AnalysisFinding]bool{}}
}

// line inspects one output line (terminal escapes already removed). A line
// cut at the capture bound is never parsed: its tail is gone.
func (c *analysisCollector) line(text string, cut bool) {
	pending, pendingOK := c.pending, c.pendingOK
	c.pending, c.pendingOK = "", false
	if cut {
		// Its tail is gone: it may have been a location line.
		c.truncated = true
		return
	}
	switch c.tool {
	case analysisRuffCheck:
		if m := ruffLocated.FindStringSubmatch(text); m != nil {
			if pendingOK {
				// A header not followed directly by its arrow line.
				c.truncated = true
			}
			c.add(m[1], m[2], m[3], m[4], ruffCode)
			return
		}
		if m := ruffArrow.FindStringSubmatch(text); m != nil {
			if !pendingOK {
				// An arrow without its header: a location the
				// reader cannot attribute to a code.
				c.truncated = true
				return
			}
			c.add(m[1], m[2], m[3], pending, ruffCode)
			return
		}
		if pendingOK {
			// A header must be followed directly by its arrow line.
			c.truncated = true
		}
		if m := ruffHeader.FindStringSubmatch(text); m != nil && ruffCode.MatchString(m[1]) {
			c.pending, c.pendingOK = m[1], true
		}
	case analysisRuffFormat:
		if m := ruffReformat.FindStringSubmatch(text); m != nil {
			if pendingOK {
				// A header not followed directly by its arrow line.
				c.truncated = true
			}
			c.add(m[1], "", "", "", nil)
			return
		}
		if m := ruffArrow.FindStringSubmatch(text); m != nil {
			if !pendingOK {
				// An arrow without the fixed header.
				c.truncated = true
				return
			}
			c.add(m[1], "", "", "", nil)
			return
		}
		if pendingOK {
			// The header must be followed directly by its arrow line.
			c.truncated = true
		}
		if text == ruffUnformatted {
			c.pending, c.pendingOK = "", true
		}
	case analysisGoVet:
		if m := goVetLocated.FindStringSubmatch(text); m != nil {
			c.add(m[1], m[2], m[3], "", nil)
		}
	case analysisGolangciLint:
		if m := golangciLocated.FindStringSubmatch(text); m != nil {
			c.add(m[1], m[2], m[3], m[4], golangciCode)
		} else if goVetLocated.MatchString(text) {
			// A location line without a trailing linter name.
			c.truncated = true
		}
	}
}

// add keeps one finding: the path relative to the repository and inside the
// workspace, a valid, non-sensitive location, a code of the tool's pattern
// (or none when codePattern is nil), not seen before, within the room. A
// finding that fails any of these is dropped and the findings are marked
// truncated. line and column are "" for a whole-file finding.
func (c *analysisCollector) add(name, line, column, code string, codePattern *regexp.Regexp) {
	rel, inside := relativePath(c.workspace, c.workingDir, name)
	f := failuresummary.AnalysisFinding{Path: rel}
	if line != "" {
		f.Line, _ = strconv.Atoi(line)
		if column != "" {
			f.Column, _ = strconv.Atoi(column)
		}
		if codePattern != nil {
			if !codePattern.MatchString(code) {
				c.truncated = true
				return
			}
			f.Code = code
		}
	}
	switch {
	case !inside || !failuresummary.ValidAnalysisFinding(f) || SensitiveFailureEntry(f.Path, c.literals):
		c.truncated = true
	case c.seen[f]:
	case len(c.findings) >= c.room:
		c.truncated = true
	default:
		c.seen[f] = true
		c.findings = append(c.findings, f)
	}
}

// AnalyzeWithFindings is Analyze that, for a runner given Summarize, also
// reads each failing command's output for its known tool's locations
// (AnalysisFindings; nil when no command failed). Every other runner keeps
// discarding the output.
func (r Runner) AnalyzeWithFindings(ctx context.Context) ([]int, *AnalysisFindings, error) {
	a := r.Verification.Analysis
	if a == nil || len(a.Commands) == 0 {
		return nil, nil, refuse(RunnerFailureSetup)
	}
	codes := make([]int, 0, len(a.Commands))
	var found *AnalysisFindings
	room := failuresummary.MaxAnalysisFindings
	for i, command := range a.Commands {
		var output *outputTail
		var collector *analysisCollector
		if r.Summarize {
			if tool := analysisTool(command); tool != "" {
				collector = newAnalysisCollector(tool, r.Workspace, r.Verification.WorkingDir, SecretLiterals(r.Verification.Env), room)
				output = &outputTail{analysis: collector}
			}
		}
		code, _, _, err := r.execute(ctx, command, time.Duration(a.TimeoutSeconds)*time.Second, output)
		if err != nil {
			return nil, nil, err
		}
		codes = append(codes, code)
		if !r.Summarize || code == 0 || i >= failuresummary.MaxAnalysisFailures {
			continue
		}
		if found == nil {
			found = &AnalysisFindings{Commands: []failuresummary.AnalysisFailure{}}
		}
		entry := failuresummary.AnalysisFailure{Command: i, ExitCode: code, Findings: []failuresummary.AnalysisFinding{}}
		if collector != nil {
			output.flush()
			entry.Findings = append(entry.Findings, collector.findings...)
			room -= len(collector.findings)
			// A header still awaiting its arrow line at the end of the
			// output is a location the reader lost.
			found.Truncated = found.Truncated || collector.truncated || collector.pendingOK
		}
		found.Commands = append(found.Commands, entry)
	}
	return codes, found, nil
}

// AnalysisSummary is the failure summary of a candidate-analysis refusal
// (issue #1872), built by the verifier from the runs Decide used: every
// analysis command that exited 0 on the baseline and non-zero on the
// candidate's first run (what Decide counts as a new failure), with that
// exit code and the locations the candidate runner reported for it, each
// kept only when its path is a file the candidate changed (a change that is
// not a deletion) and holds no secret (literals, as FilterFailureSummary),
// at most failuresummary.MaxAnalysisFindings together. A dropped location
// marks the summary truncated, as does the runner's own Truncated. ok is
// false when no command is a new failure or the result is not a valid
// summary; the refusal then records none.
func AnalysisSummary(v project.Verification, baseline, candidate Run, changes []Change, literals []string) (FailureSummary, bool) {
	n := v.AnalysisCommands()
	if n == 0 || len(baseline.Analysis) != n || len(candidate.Analysis) != n || !validAnalysisFindings(candidate) {
		return FailureSummary{}, false
	}
	changed := map[string]bool{}
	for _, change := range changes {
		if !change.Deleted {
			changed[change.Path] = true
		}
	}
	reported := map[int][]failuresummary.AnalysisFinding{}
	s := failuresummary.Empty()
	if candidate.AnalysisFindings != nil {
		for _, c := range candidate.AnalysisFindings.Commands {
			reported[c.Command] = c.Findings
		}
		s.Truncated = candidate.AnalysisFindings.Truncated
	}
	kept := 0
	for i := 0; i < n; i++ {
		if baseline.Analysis[i] != 0 || candidate.Analysis[i] == 0 {
			continue
		}
		failure := failuresummary.AnalysisFailure{Command: i, ExitCode: candidate.Analysis[i], Findings: []failuresummary.AnalysisFinding{}}
		for _, f := range reported[i] {
			if !changed[f.Path] || SensitiveFailureEntry(f.Path, literals) || kept == failuresummary.MaxAnalysisFindings {
				s.Truncated = true
				continue
			}
			failure.Findings = append(failure.Findings, f)
			kept++
		}
		s.AnalysisFailures = append(s.AnalysisFailures, failure)
	}
	if len(s.AnalysisFailures) == 0 || !failuresummary.Valid(s) {
		return FailureSummary{}, false
	}
	return s, true
}

// AnalysisExit is one new analysis failure of a candidate-analysis refusal,
// for the operator log: the command's manifest index and its exit code.
type AnalysisExit struct {
	Command  int
	ExitCode int
}

// AnalysisExits lists the analysis commands that exited 0 on the baseline
// and non-zero on the candidate's first run, in manifest order, or nil when
// the runs do not carry every command's exit code. Both values come from the
// evidence Decide read, never from command output.
func AnalysisExits(v project.Verification, baseline, candidate Run) []AnalysisExit {
	n := v.AnalysisCommands()
	if n == 0 || len(baseline.Analysis) != n || len(candidate.Analysis) != n {
		return nil
	}
	var out []AnalysisExit
	for i := 0; i < n; i++ {
		if baseline.Analysis[i] == 0 && candidate.Analysis[i] != 0 {
			out = append(out, AnalysisExit{Command: i, ExitCode: candidate.Analysis[i]})
		}
	}
	return out
}
