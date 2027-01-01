package generatortools

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// The build record (issue #1097). The tools server appends one line for each
// tool call it relayed: the target, the answer's status, whether the
// controller reported the run as passed, and a digest of each file section of
// the candidate diff the call ran on. After a clean generator exit the
// launcher compares the final candidate diff with these lines
// (UnbuiltModules): a module whose files changed after its last passing run,
// or that has no passing run at all, holds an unbuilt final edit.
//
// Trust: the record lives in the generation's state directory, outside the
// repository the generator's file tools reach, but SCC, its tools and every
// process they start share one uid, so a generation with a shell could
// rewrite it. It decides only whether the launcher asks the generator to
// build again and how the candidate is labeled (evaluation data). It never
// changes a bound, a verification, a review or anything a gate reads:
// verification still decides every candidate.

// BuildRecord is one relayed tool call.
type BuildRecord struct {
	Target string `json:"target"`
	Status int    `json:"status"`
	// Passed is the controller's own verdict on the run (the tool
	// response's trusted passed member), never read from the run's output.
	Passed bool `json:"passed"`
	// Sections maps each file section header of the call's diff ("diff
	// --git a/P b/P") to the SHA-256 of the whole section.
	Sections map[string]string `json:"sections"`
}

// BuildRecordFile is the build record below a generation's state directory.
func BuildRecordFile(stateDirectory string) string { return stateDirectory + "/run/tool-builds.jsonl" }

// MaxBuildRecordBytes bounds the build record the launcher reads; lines past
// it are ignored. One line per call, at most MaxToolCalls (8) calls.
const MaxBuildRecordBytes = 4 << 20

// MaxBuildRecordLine bounds one line written or read.
const MaxBuildRecordLine = 512 << 10

// AppendBuildRecord appends one line to the build record at file, creating it
// owner-only. It never follows a symbolic link. A line over its bound is not
// written.
func AppendBuildRecord(file string, record BuildRecord) error {
	raw, err := json.Marshal(record)
	if err != nil || len(raw)+1 > MaxBuildRecordLine {
		return errors.New("build record line too large")
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(raw, '\n'))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// ReadBuildRecords reads the build record at file, at most
// MaxBuildRecordBytes, without following a symbolic link. A missing record is
// empty; malformed or oversized lines are skipped.
func ReadBuildRecords(file string) ([]BuildRecord, error) {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("build record is not a regular file")
	}
	var records []BuildRecord
	scanner := bufio.NewScanner(io.LimitReader(f, MaxBuildRecordBytes))
	scanner.Buffer(make([]byte, 0, 64<<10), MaxBuildRecordLine)
	for scanner.Scan() {
		var r BuildRecord
		if json.Unmarshal(scanner.Bytes(), &r) == nil {
			records = append(records, r)
		}
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, bufio.ErrTooLong) {
		return records, err
	}
	return records, nil
}

// SectionDigests splits a candidate diff into its file sections, which start
// at "diff --git " lines (GitCandidate writes one per path; a hunk line never
// starts with it), and returns the SHA-256 of each section keyed by its
// header line. Text before the first header is ignored.
func SectionDigests(diff string) map[string]string {
	out := map[string]string{}
	header := ""
	var section strings.Builder
	flush := func() {
		if header != "" {
			sum := sha256.Sum256([]byte(section.String()))
			out[header] = hex.EncodeToString(sum[:])
		}
	}
	for _, line := range strings.SplitAfter(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			flush()
			header = strings.TrimRight(line, "\n")
			section.Reset()
		}
		if header != "" {
			section.WriteString(line)
		}
	}
	flush()
	return out
}

// SectionPath returns the repository path a section header names: the
// candidate is diffed without renames, so both sides name the same path,
// quoted (C-style) when it holds special characters.
func SectionPath(header string) (string, bool) {
	rest, ok := strings.CutPrefix(header, "diff --git ")
	if !ok {
		return "", false
	}
	if strings.HasPrefix(rest, `"`) {
		end := quotedEnd(rest)
		if end < 0 {
			return "", false
		}
		p, err := strconv.Unquote(rest[:end+1])
		if err != nil || !strings.HasPrefix(p, "a/") || p == "a/" {
			return "", false
		}
		return p[2:], true
	}
	// "a/" + P + " b/" + P: 2n+5 bytes for a path of n bytes.
	if len(rest) < 7 || (len(rest)-5)%2 != 0 {
		return "", false
	}
	n := (len(rest) - 5) / 2
	p := rest[2 : 2+n]
	if rest[:2] != "a/" || rest[2+n:5+n] != " b/" || rest[5+n:] != p {
		return "", false
	}
	return p, true
}

// quotedEnd returns the index of the closing quote of the C-style quoted
// string at the start of s, or -1.
func quotedEnd(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

// docExtensions are documentation file kinds: a change limited to them,
// outside any src directory, needs no build. Plain text is not one of them
// (it is often a test resource), and neither is a document under src, which
// a build can package or read.
var docExtensions = []string{".md", ".adoc", ".rst"}

// buildRelevant reports whether a changed path can affect a build.
func buildRelevant(p string) bool {
	if p == "src" || strings.HasPrefix(p, "src/") || strings.Contains(p, "/src/") {
		return true
	}
	return !slices.Contains(docExtensions, strings.ToLower(path.Ext(p)))
}

// covers reports whether a run on target builds the files of module. Only a
// run on the module itself does: a parent target's run need not build the
// modules below it (its reviewed Maven arguments can be non-recursive, -N),
// and the record holds no proof of what a run compiled.
func covers(target, module string) bool {
	return target == module
}

// moduleOf returns the most specific declared target containing p, or "".
func moduleOf(targets []string, p string) string {
	best := ""
	for _, t := range targets {
		if (t == "." || p == t || strings.HasPrefix(p, t+"/")) && (best == "" || best == "." || len(t) > len(best)) {
			best = t
		}
	}
	return best
}

// BuildTargets are the targets of the spec's tools, sorted and unique.
func BuildTargets(spec Spec) []string {
	var targets []string
	for _, tool := range spec.Tools {
		if Offered(tool.Kind) {
			targets = append(targets, tool.Targets...)
		}
	}
	slices.Sort(targets)
	return slices.Compact(targets)
}

// moduleSections groups sections by the module that owns their path. A
// header whose path cannot be read belongs to no module.
func moduleSections(targets []string, sections map[string]string) map[string]map[string]string {
	out := map[string]map[string]string{}
	for header, digest := range sections {
		p, ok := SectionPath(header)
		if !ok {
			continue
		}
		module := moduleOf(targets, p)
		if module == "" {
			continue
		}
		if out[module] == nil {
			out[module] = map[string]string{}
		}
		out[module][header] = digest
	}
	return out
}

// UnbuiltModules returns, sorted, the declared modules whose build-relevant
// files in the final candidate diff differ from what the last passing run
// covering the module built, or that no passing run covered: the modules with
// an unbuilt final edit. Each changed path belongs to the most specific
// declared target containing it; a path outside every target is ignored, as
// is a module whose changes are documentation only (docExtensions). Only a
// run on the module's own target covers it (covers). A module whose changes
// were all reverted needs no build.
func UnbuiltModules(spec Spec, diff string, records []BuildRecord) []string {
	targets := BuildTargets(spec)
	final := moduleSections(targets, SectionDigests(diff))
	var unbuilt []string
	for module, sections := range final {
		relevant := false
		for header := range sections {
			p, _ := SectionPath(header)
			relevant = relevant || buildRelevant(p)
		}
		if !relevant {
			continue
		}
		var built map[string]string
		found := false
		for _, r := range records {
			if r.Status == 200 && r.Passed && covers(r.Target, module) {
				built, found = moduleSections(targets, r.Sections)[module], true
			}
		}
		if !found || !sameSections(built, sections) {
			unbuilt = append(unbuilt, module)
		}
	}
	slices.Sort(unbuilt)
	return unbuilt
}

func sameSections(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
