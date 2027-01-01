package project

import "fmt"

// Format declares an optional deterministic formatter (for example
// `mvn -B -o spotless:apply`) that the runtime runs on a candidate tree after
// generation and before verification, so a formatting-only deviation never
// spends a generation attempt or a repair (issue #1512).
//
// It runs offline in verification.image, with the same working directory,
// environment, dependency cache mounts and resource bounds as the tests,
// inside the installation's sandbox RuntimeClass. It is trusted only to
// propose bytes: the runtime keeps its output only when every file it changed
// is a file the candidate already changed, the publication allows, Paths (when
// set) match and no harness glob matches, when a second run on its output
// changes nothing (idempotence), and when the formatted candidate still fits
// the publication limits. Otherwise the candidate goes on unformatted and the
// candidate evidence records why: it is never a silent rewrite.
//
// The section is optional and omitted when absent, so manifests without it
// keep their canonical form, digest and verifier settings.
type Format struct {
	// Command is the formatter, run in verification.workingDir with the
	// verification environment. It never comes from a candidate or issue.
	Command []string `json:"command"`
	// Paths, optional, narrow the files the formatter may change; every
	// pattern must lie within a publication allow pattern. Without it, the
	// publication scope alone bounds them.
	Paths []string `json:"paths,omitempty"`
	// TimeoutSeconds bounds each of the formatter's two runs.
	TimeoutSeconds int `json:"timeoutSeconds"`
}

// Bounds of Format.
const (
	MaxFormatPaths          = 16
	MinFormatTimeoutSeconds = 10
	MaxFormatTimeoutSeconds = 300
)

func (f Format) validate(workingDir string) error {
	// verification.validate refuses an unclean workingDir first.
	if workingDir != "" && cleanPath(workingDir) != nil {
		return asField("verification.workingDir", cleanPath(workingDir))
	}
	if err := commandProblem("verification.format.command", f.Command); err != nil {
		return err
	}
	if f.TimeoutSeconds < MinFormatTimeoutSeconds || f.TimeoutSeconds > MaxFormatTimeoutSeconds {
		return outside("verification.format.timeoutSeconds", f.TimeoutSeconds, MinFormatTimeoutSeconds, MaxFormatTimeoutSeconds)
	}
	if len(f.Paths) > MaxFormatPaths {
		return sizeErr("verification.format.paths", len(f.Paths), 0, MaxFormatPaths)
	}
	seen := map[string]bool{}
	for i, g := range f.Paths {
		field := fmt.Sprintf("verification.format.paths[%d]", i)
		if err := validGlob(g); err != nil {
			return asField(field, err)
		}
		if seen[g] {
			return invalid(field, "repeats an earlier pattern")
		}
		seen[g] = true
	}
	return nil
}

// formatScopeProblem refuses a format path pattern that does not lie within a
// publication allow pattern or that a deny pattern overlaps, so the section
// can never name a file publication would refuse.
func (f Format) formatScopeProblem(p Publication) error {
	for i, g := range f.Paths {
		if !p.allowsGlob(g) || p.deniesGlob(g) {
			return invalid(fmt.Sprintf("verification.format.paths[%d]", i), "is not within one publication.allow pattern, or a deny pattern covers it")
		}
	}
	return nil
}

// MatchesFormatPath reports whether a formatter may change the path by the
// section's own patterns: every clean path without Paths, else a path one of
// them matches. Publication scope, harness globs and the candidate's own
// changes are checked separately (see candidateformat.Apply).
func (f Format) MatchesFormatPath(file string) bool {
	if cleanPath(file) != nil {
		return false
	}
	if len(f.Paths) == 0 {
		return true
	}
	for _, g := range f.Paths {
		if matchGlob(g, file) {
			return true
		}
	}
	return false
}

// FormatSeconds is the time the format step's pod may take: the run
// overhead (pull, ready wait and margin) and the formatter's two runs; 0
// without a format section. The format pod starts no backing service.
func (v Verification) FormatSeconds() int {
	if v.Format == nil {
		return 0
	}
	return RunOverheadSeconds + 2*v.Format.TimeoutSeconds
}
