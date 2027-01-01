// Package contextpack builds the bounded repository context a generation
// starts from: the files and symbols the issue names, the modules they belong
// to and their nearby tests, selected from the verified workspace bundle
// before the generator runs, and a module map: those modules' build files,
// source roots and file listings with sizes, the corresponding files of
// sibling modules (rest-heroes and rest-villains), and the repository's
// other modules. The map spares the generator the read_file and list_dir
// steps it would otherwise spend finding its way (issue #1002).
//
// The issue text is untrusted. It never names a path that is opened: every
// name it contains is only compared, as a string, against the paths of the
// verified bundle, and only files the reviewed publication scope allows, that
// the generator's own deny rules would let it read, and that are UTF-8 text
// are eligible. No output of the generation that receives the pack chooses
// files. A sibling module's corresponding path is derived from a bundle
// path by renaming the module word and is only looked up among eligible
// files. A repair generation's pack (BuildFocused) starts from its Focus:
// recorded, authenticated facts the controller already holds (the paths its
// review items name, the names in its recorded review feedback, and the paths
// its parent candidate changed), compared against bundle paths by the same
// rules. For a repair, file contents can be the previous candidate's, written
// by a model, and the prompt fences them as untrusted data. The same inputs
// and bundle always give the same pack, so it is bound by the digest of the
// assignment that carries it.
package contextpack

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Version identifies the pack format Build writes: the selected files and a
// module map (modules with their build file, source roots and file listing,
// analog pairs of sibling modules, and the repository's other modules).
const Version = VersionMap

// Pack formats. VersionLegacy packs (selected files and their modules' test
// files) are still valid, so an assignment prepared before an upgrade parses
// after it; Build never writes one.
const (
	VersionLegacy = "ai-sdlc.context-pack/v1"
	VersionMap    = "ai-sdlc.context-pack/v2"
)

// Bounds of a pack. MaxBytes bounds its JSON encoding, the form it takes in
// the assignment and the prompt; it fills the assignment room the pack
// shares with the external review items (executor.MaxContextPackBytes).
// legacyMaxBytes is the VersionLegacy bound.
const (
	MaxBytes        = 20*1024 - 64
	legacyMaxBytes  = 16 * 1024
	MaxFiles        = 8
	MaxExcerptBytes = 6 * 1024
	MaxModules      = 8
	MaxModuleTests  = 32
	// minExcerptBytes is the smallest excerpt worth sending; a file that does
	// not fit even that is listed by path only.
	minExcerptBytes = 512
	// maxMatchesPerName bounds the files one name selects.
	maxMatchesPerName = 3
	// Symbol search reads file contents for at most maxSymbols method-like
	// names, at most maxSymbolFiles files each, within maxScanBytes of
	// candidate files of at most maxScanFileBytes each.
	maxSymbols       = 4
	maxSymbolFiles   = 2
	maxScanBytes     = 16 * 1024 * 1024
	maxScanFileBytes = 512 * 1024
	maxTestsPerFile  = 2
)

// Reasons a file is in the pack.
const (
	ReasonNamed  = "named"  // the issue names its path or file name
	ReasonSymbol = "symbol" // the issue names a class, type or function it declares
	ReasonTest   = "test"   // a test next to, or named after, a selected file
	// A repair generation's Focus (BuildFocused) only.
	ReasonFeedback = "feedback" // its review items or review feedback name the file
	ReasonChanged  = "changed"  // its parent candidate changed the file
	// VersionMap packs only: sibling modules (rest-heroes and rest-villains).
	// With DirectionDirected, the issue says which module follows which.
	ReasonAnalog      = "analog"      // a reference module's file the target should follow
	ReasonCounterpart = "counterpart" // the target module's file corresponding to a reference file
	// With DirectionUndirected, the issue names sibling modules without
	// saying which one is the model.
	ReasonSibling = "sibling" // a sibling module's file corresponding to another's
)

// Directions of a pack with sibling modules (Pack.Direction).
const (
	DirectionDirected   = "directed"   // the first module is the target, its siblings the references
	DirectionUndirected = "undirected" // the issue does not say which sibling is the model
)

// validReason reports a reason a pack may carry.
func validReason(version, reason string) bool {
	switch reason {
	case ReasonNamed, ReasonSymbol, ReasonTest, ReasonFeedback, ReasonChanged:
		return true
	case ReasonAnalog, ReasonCounterpart, ReasonSibling:
		return version == VersionMap
	}
	return false
}

// Pack is the bounded repository context. Files come first in priority order.
// Modules lists the modules of the selected files and the named modules, the
// target first; Analogs pairs corresponding files of the target and its
// sibling modules; Layout lists the repository's other modules.
type Pack struct {
	Version string         `json:"version"`
	Files   []File         `json:"files"`
	Modules []Module       `json:"modules,omitempty"`
	Analogs []Analog       `json:"analogs,omitempty"`
	Layout  []LayoutModule `json:"layout,omitempty"`
	// Direction is set when the selection found sibling modules.
	Direction string `json:"direction,omitempty"`
}

// File is one repository file: whole when Truncated is false, otherwise its
// first lines (Content) out of Bytes in total, or only its path when Content
// is empty.
type File struct {
	Path      string `json:"path"`
	Reason    string `json:"reason"`
	Bytes     int    `json:"bytes"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated,omitempty"`
}

// ErrInvalid reports a pack outside its bounds.
var ErrInvalid = errors.New("invalid context pack")

// Issue is the untrusted text names are taken from.
type Issue struct {
	Title              string
	Body               string
	AcceptanceCriteria []string
}

// Valid checks a pack's shape and bounds; it cannot check the selection,
// which needs the bundle and the manifest.
func (p Pack) Valid() error {
	if (p.Version != VersionMap && p.Version != VersionLegacy) || len(p.Files) > MaxFiles || len(p.Modules) > MaxModules || len(p.Files)+len(p.Modules) == 0 || p.Files == nil {
		return ErrInvalid
	}
	seen := map[string]bool{}
	for _, f := range p.Files {
		if !workspacebundle.ValidPath(f.Path) || seen[f.Path] || !validReason(p.Version, f.Reason) ||
			len(f.Content) > MaxExcerptBytes || f.Bytes < len(f.Content) || f.Bytes > workspacebundle.MaxFileBytes ||
			!utf8.ValidString(f.Content) || f.Truncated != (len(f.Content) < f.Bytes) {
			return ErrInvalid
		}
		seen[f.Path] = true
	}
	limit, shape := MaxBytes, p.validMap
	if p.Version == VersionLegacy {
		limit, shape = legacyMaxBytes, p.validLegacy
	}
	if !shape() {
		return ErrInvalid
	}
	raw, err := json.Marshal(p)
	if err != nil || len(raw) > limit {
		return ErrInvalid
	}
	return nil
}

// validLegacy checks a VersionLegacy pack's modules: test files only.
func (p Pack) validLegacy() bool {
	if p.Analogs != nil || p.Layout != nil || p.Direction != "" {
		return false
	}
	modules := map[string]bool{}
	for _, m := range p.Modules {
		if (m.Path != "." && !workspacebundle.ValidPath(m.Path)) || modules[m.Path] || len(m.Tests) > MaxModuleTests || m.MoreTests < 0 || m.MoreTests > workspacebundle.MaxFiles ||
			m.Build != "" || m.Roots != nil || m.Dirs != nil || m.MoreFiles != 0 {
			return false
		}
		modules[m.Path] = true
		for _, t := range m.Tests {
			if !workspacebundle.ValidPath(t) {
				return false
			}
		}
	}
	return true
}

// Focus is what a repair generation's pack starts from, before the issue's
// names. Every entry is compared with bundle paths only; none is opened.
type Focus struct {
	// Paths are exact repository paths that review items name.
	Paths []string
	// Located are compiler error locations of a verification repair's
	// failure summary: a repository-relative path, or only a file name when
	// the compiler named a file outside the workspace. Each is matched as a
	// whole path or a path-segment suffix (byPath), never followed.
	Located []string
	// Text is recorded review feedback; its names are matched like issue text.
	Text string
	// Changed are the paths the parent candidate changed, in delta order.
	Changed []string
}

func (f Focus) empty() bool {
	return len(f.Paths) == 0 && len(f.Located) == 0 && f.Text == "" && len(f.Changed) == 0
}

// Build selects the pack for an issue from the verified bundle, within the
// scope of the reviewed manifest. It returns nil when nothing matches, and
// ctx's error when ctx ends first. Its work is bounded by the bundle's own
// bounds: indexes are built once, and every name is looked up in them.
func Build(ctx context.Context, issue Issue, bundle workspacebundle.Bundle, m project.Manifest) (*Pack, error) {
	return BuildFocused(ctx, issue, Focus{}, bundle, m)
}

// BuildFocused is Build for a repair generation: the files its focus names
// come first (the paths its review items name, then the files its review
// feedback names, then the files its parent changed), followed by the issue's
// names and the nearby tests of every selected file, within the same bounds.
// An empty focus gives exactly Build's pack.
func BuildFocused(ctx context.Context, issue Issue, focus Focus, bundle workspacebundle.Bundle, m project.Manifest) (*Pack, error) {
	p, err := build(ctx, issue, focus, bundle, m)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

func build(ctx context.Context, issue Issue, focus Focus, bundle workspacebundle.Bundle, m project.Manifest) (*Pack, error) {
	s := newSelector(ctx, bundle, m)
	text := issue.Title + "\n" + issue.Body + "\n" + strings.Join(issue.AcceptanceCriteria, "\n")
	paths, idents, modules := names(text)

	var picked []pick
	chosen := map[string]bool{}
	add := func(file, reason string) bool {
		if chosen[file] || len(picked) >= MaxFiles {
			return false
		}
		chosen[file] = true
		picked = append(picked, pick{file, reason})
		return true
	}
	if !focus.empty() {
		s.focus(focus, add)
	}
	for _, name := range paths {
		for _, file := range s.byPath(name) {
			add(file, ReasonNamed)
		}
	}
	// An identifier names the files it is the name of; a method-like one that
	// names no file is looked up as a symbol in source files.
	var unmatched []string
	for _, name := range idents {
		files := s.byStem(name)
		for _, file := range files {
			add(file, ReasonSymbol)
		}
		if len(files) == 0 && isMethodName(name) {
			unmatched = append(unmatched, name)
		}
	}
	for _, file := range s.bySymbol(unmatched) {
		add(file, ReasonSymbol)
	}
	// Sibling modules. The issue's directional cues choose the target (orient:
	// "add it to rest-heroes", "same approach as rest-villains"); a later
	// module whose name differs from it in one word is a reference
	// (rest-villains for rest-heroes). Without a clear direction the modules
	// keep their order and their files are only "sibling". The corresponding
	// files of the selected files come next, then for each reference the
	// files named after the module word (Hero.java and Villain.java) and the
	// reference files that share the issue's words, each after its target
	// counterpart.
	named := s.resolveModules(modules)
	early, directed := orient(issue, s.moduleOrder(nil, picked, named), named)
	sibs := s.siblings(early)
	direction, counterpart, analog := DirectionDirected, ReasonCounterpart, ReasonAnalog
	if !directed {
		direction, counterpart, analog = DirectionUndirected, ReasonSibling, ReasonSibling
	}
	if len(sibs) > 0 {
		for _, p := range slices.Clone(picked) {
			for _, sib := range sibs {
				if c, ok := sib.counterpart[p.path]; ok {
					add(c, counterpart)
				}
			}
		}
		issueWeights := weights(text)
		for _, sib := range sibs {
			if a, ok := s.namesakePair(sib); ok {
				add(a.Target, counterpart)
				add(a.Reference, analog)
			}
			for _, ref := range s.analogFiles(sib, issueWeights) {
				if c, ok := sib.counterpart[ref]; ok {
					add(c, counterpart)
				}
				add(ref, analog)
			}
		}
	}
	// Nearby tests of the selected non-test files, in selection order.
	for _, p := range slices.Clone(picked) {
		if s.isTest(p.path) {
			continue
		}
		for _, file := range s.nearbyTests(p.path) {
			add(file, ReasonTest)
		}
	}

	moduleOrder := s.moduleOrder(early, picked, named)
	if len(picked) == 0 && len(moduleOrder) == 0 {
		return nil, nil
	}
	return s.fit(picked, moduleOrder, sibs, direction)
}

type pick struct{ path, reason string }

// maxFocusEntries bounds the focus paths considered, as maxTokens bounds the
// issue's words.
const maxFocusEntries = 256

// focus adds a repair's focus files: the exact eligible paths its review items
// name, the files and symbols its feedback text names (as issue text does),
// then the eligible files its parent changed. A path the bundle does not hold
// (a deleted file) or that is not eligible adds nothing.
func (s *selector) focus(f Focus, add func(file, reason string) bool) {
	exact := func(list []string, reason string) {
		for _, file := range list[:min(len(list), maxFocusEntries)] {
			if _, ok := s.files[file]; ok {
				add(file, reason)
			}
		}
	}
	exact(f.Paths, ReasonFeedback)
	for _, name := range f.Located[:min(len(f.Located), maxFocusEntries)] {
		for _, file := range s.byPath(name) {
			add(file, ReasonFeedback)
		}
	}
	if f.Text != "" {
		paths, idents, _ := names(f.Text)
		for _, name := range paths {
			for _, file := range s.byPath(name) {
				add(file, ReasonFeedback)
			}
		}
		var unmatched []string
		for _, name := range idents {
			files := s.byStem(name)
			for _, file := range files {
				add(file, ReasonFeedback)
			}
			if len(files) == 0 && isMethodName(name) {
				unmatched = append(unmatched, name)
			}
		}
		for _, file := range s.bySymbol(unmatched) {
			add(file, ReasonFeedback)
		}
	}
	exact(f.Changed, ReasonChanged)
}

type selector struct {
	ctx      context.Context
	files    map[string][]byte
	paths    []string // eligible files, sorted
	stems    map[string][]string
	bases    map[string][]string // eligible files by file name, sorted
	moduleIn map[string]string   // moduleOf by directory
	all      map[string]bool     // every bundle path, eligible or not
	manifest project.Manifest
	modules  []string // manifest Maven modules, longest first, "." last
}

func newSelector(ctx context.Context, bundle workspacebundle.Bundle, m project.Manifest) *selector {
	s := &selector{ctx: ctx, files: map[string][]byte{}, stems: map[string][]string{}, bases: map[string][]string{}, moduleIn: map[string]string{},
		all: map[string]bool{}, manifest: m}
	for _, f := range bundle.Files {
		if ctx.Err() != nil {
			return s
		}
		s.all[f.Path] = true
		if !s.eligible(f.Path, f.Data) {
			continue
		}
		s.files[f.Path] = f.Data
		s.paths = append(s.paths, f.Path)
	}
	slices.Sort(s.paths)
	for _, p := range s.paths {
		base := path.Base(p)
		s.stems[stemOf(base)] = append(s.stems[stemOf(base)], p)
		s.bases[base] = append(s.bases[base], p)
	}
	if m.Tekton != nil {
		for module := range m.Tekton.Modules {
			s.modules = append(s.modules, module)
		}
	}
	// Longest first, and the root module "." always last, so a file in a
	// declared module's directory belongs to that module.
	slices.SortFunc(s.modules, func(a, b string) int {
		if (a == ".") != (b == ".") {
			if a == "." {
				return 1
			}
			return -1
		}
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	return s
}

// eligible admits only text files the publication scope allows and that the
// generator could read itself (its configuration denies secret-shaped paths).
func (s *selector) eligible(file string, data []byte) bool {
	return s.manifest.Publication.Allows(file) && !deniedPath(file) && utf8.Valid(data) && !slices.Contains(data, 0)
}

// deniedPath mirrors the generator configuration's denyPaths (case-folded, so
// it refuses at least as much): .env, .env.*, **/*.key, **/*.pem, **/id_rsa*,
// **/.ssh/* and **/credentials*.
func deniedPath(file string) bool {
	lower := strings.ToLower(file)
	base := path.Base(lower)
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".key") || strings.HasSuffix(base, ".pem") ||
		strings.HasPrefix(base, "id_rsa") || strings.HasPrefix(base, "credentials") {
		return true
	}
	return slices.Contains(strings.Split(path.Dir(lower), "/"), ".ssh")
}

// byPath matches a path-shaped name against eligible paths: the whole path,
// or a suffix starting at a path segment.
func (s *selector) byPath(name string) []string {
	var found []string
	if _, ok := s.files[name]; ok {
		found = append(found, name)
	}
	suffix := "/" + name
	for _, p := range s.bases[path.Base(name)] {
		if len(found) >= maxMatchesPerName {
			break
		}
		if strings.HasSuffix(p, suffix) && p != name {
			found = append(found, p)
		}
	}
	return found
}

// byStem matches an identifier against file names without their extension,
// preferring non-test files.
func (s *selector) byStem(name string) []string {
	files := slices.Clone(s.stems[name])
	slices.SortStableFunc(files, func(a, b string) int {
		ta, tb := s.isTest(a), s.isTest(b)
		switch {
		case ta == tb:
			return 0
		case tb:
			return -1
		default:
			return 1
		}
	})
	if len(files) > maxMatchesPerName {
		files = files[:maxMatchesPerName]
	}
	return files
}

var sourceExtensions = map[string]bool{".java": true, ".kt": true, ".scala": true, ".groovy": true, ".go": true, ".py": true, ".js": true, ".jsx": true,
	".ts": true, ".tsx": true, ".mjs": true, ".cjs": true, ".rs": true, ".rb": true, ".php": true, ".cs": true, ".c": true, ".h": true, ".cc": true,
	".cpp": true, ".hpp": true, ".swift": true, ".m": true, ".vue": true, ".svelte": true, ".dart": true, ".ex": true, ".exs": true}

// bySymbol finds, for the first maxSymbols names, the non-test source files
// that contain the name as a whole word, scanning eligible files in path
// order within maxScanBytes.
func (s *selector) bySymbol(symbols []string) []string {
	if len(symbols) > maxSymbols {
		symbols = symbols[:maxSymbols]
	}
	if len(symbols) == 0 {
		return nil
	}
	found := make([][]string, len(symbols))
	scanned := 0
	for _, p := range s.paths {
		if s.ctx.Err() != nil {
			break
		}
		data := s.files[p]
		if !sourceExtensions[path.Ext(p)] || s.isTest(p) || len(data) > maxScanFileBytes {
			continue
		}
		if scanned += len(data); scanned > maxScanBytes {
			break
		}
		for i, symbol := range symbols {
			if len(found[i]) < maxSymbolFiles && containsWord(data, symbol) {
				found[i] = append(found[i], p)
			}
		}
	}
	var files []string
	for _, f := range found {
		files = append(files, f...)
	}
	return files
}

func containsWord(data []byte, word string) bool {
	text := string(data)
	for offset := 0; ; {
		i := strings.Index(text[offset:], word)
		if i < 0 {
			return false
		}
		start, end := offset+i, offset+i+len(word)
		if (start == 0 || !identByte(text[start-1])) && (end == len(text) || !identByte(text[end])) {
			return true
		}
		offset = start + 1
	}
}

func identByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// isTest uses the manifest's test globs when it declares them, otherwise the
// common test layouts and names.
func (s *selector) isTest(file string) bool {
	if v := s.manifest.Verification; v != nil && len(v.TestGlobs) > 0 {
		return v.MatchesTest(file)
	}
	lower := strings.ToLower(file)
	if strings.HasPrefix(lower, "test/") || strings.HasPrefix(lower, "tests/") || strings.Contains(lower, "/test/") || strings.Contains(lower, "/tests/") || strings.Contains(lower, "__tests__/") {
		return true
	}
	stem := stemOf(path.Base(file))
	return strings.HasSuffix(stem, "Test") || strings.HasSuffix(stem, "Tests") || strings.HasSuffix(stem, "IT") || strings.HasPrefix(stem, "Test") ||
		strings.HasPrefix(stem, "test_") || strings.HasSuffix(stem, "_test") || strings.HasSuffix(stem, ".test") || strings.HasSuffix(stem, ".spec")
}

// nearbyTests are the test files of the same module named after the file
// (FooTest, FooTests, FooIT, TestFoo, test_foo, foo_test, foo.test, foo.spec)
// or, when there are none, the tests in the mirrored test directory
// (src/main/... to src/test/...).
func (s *selector) nearbyTests(file string) []string {
	stem := stemOf(path.Base(file))
	module := s.moduleOf(file)
	// A test of the same module: a nested module's tests belong to it.
	inModule := func(p string) bool {
		return module == "" || s.moduleOf(p) == module
	}
	want := map[string]bool{stem + "Test": true, stem + "Tests": true, stem + "IT": true, "Test" + stem: true, "test_" + stem: true,
		stem + "_test": true, stem + ".test": true, stem + ".spec": true}
	var found []string
	for _, p := range s.paths {
		if len(found) >= maxTestsPerFile {
			return found
		}
		if p != file && want[stemOf(path.Base(p))] && inModule(p) && s.isTest(p) {
			found = append(found, p)
		}
	}
	if len(found) > 0 {
		return found
	}
	dir := path.Dir(file)
	if !strings.Contains("/"+dir+"/", "/main/") {
		return nil
	}
	mirror := strings.TrimPrefix(strings.Replace("/"+dir+"/", "/main/", "/test/", 1), "/")
	mirror = strings.TrimSuffix(mirror, "/")
	for _, p := range s.paths {
		if len(found) >= maxTestsPerFile {
			break
		}
		if path.Dir(p) == mirror && s.isTest(p) {
			found = append(found, p)
		}
	}
	return found
}

var buildFiles = []string{"pom.xml", "build.gradle", "build.gradle.kts", "package.json", "go.mod", "Cargo.toml", "pyproject.toml", "setup.py"}

// moduleOf is the longest manifest Maven module containing the file, else the
// nearest directory with a build file ("." for the root), else "". It is
// cached by directory.
func (s *selector) moduleOf(file string) string {
	dir := path.Dir(file)
	if module, ok := s.moduleIn[dir]; ok {
		return module
	}
	module := s.findModule(dir)
	s.moduleIn[dir] = module
	return module
}

func (s *selector) findModule(dir string) string {
	for _, m := range s.modules {
		if m == "." || strings.HasPrefix(dir+"/", m+"/") {
			return m
		}
	}
	for ; ; dir = path.Dir(dir) {
		for _, b := range buildFiles {
			candidate := b
			if dir != "." {
				candidate = dir + "/" + b
			}
			if s.all[candidate] {
				return dir
			}
		}
		if dir == "." {
			return ""
		}
	}
}

// isModule reports whether a directory name is a manifest Maven module or a
// directory with a build file.
func (s *selector) isModule(dir string) bool {
	if slices.Contains(s.modules, dir) {
		return true
	}
	for _, b := range buildFiles {
		if s.all[dir+"/"+b] {
			return true
		}
	}
	return false
}

// fit encodes the picks and the module map within MaxBytes. The files come
// first, within MaxBytes less the room the map needs (at most
// mapReserveBytes): whole files or their first lines, then path-only entries.
// The map then takes what is left, in this order: the modules' headers
// (path, build file, source roots), each module's listing (the longest
// prefix of its listing candidates that fits, the target first), the analog
// pairs, then the layout of the other modules.
func (s *selector) fit(picked []pick, modules []string, sibs []sibling, direction string) (*Pack, error) {
	pack := &Pack{Version: Version, Files: []File{}}
	if len(sibs) > 0 {
		pack.Direction = direction
	}
	size := func() int { raw, _ := json.Marshal(pack); return len(raw) }

	listings := make([]moduleListing, len(modules))
	for i, dir := range modules {
		listings[i] = s.listing(dir)
	}
	analogs := analogList(sibs, picked)
	layout := s.layout(modules)
	empty := size()
	for _, l := range listings {
		m := l.header
		m.Dirs, _ = s.dirsOf(l.entries)
		m.MoreFiles = l.total - len(l.entries)
		pack.Modules = append(pack.Modules, m)
	}
	pack.Analogs, pack.Layout = analogs, layout
	reserve := min(size()-empty, mapReserveBytes)
	pack.Modules, pack.Analogs, pack.Layout = nil, nil, nil
	filesLimit := MaxBytes - reserve

	for _, p := range picked {
		data := s.files[p.path]
		limit := min(len(data), MaxExcerptBytes)
		placed := false
		for limit >= minExcerptBytes || limit == len(data) {
			content := excerpt(data, limit)
			pack.Files = append(pack.Files, File{Path: p.path, Reason: p.reason, Bytes: len(data), Content: content, Truncated: len(content) < len(data)})
			if size() <= filesLimit {
				placed = true
				break
			}
			pack.Files = pack.Files[:len(pack.Files)-1]
			if limit == 0 {
				break
			}
			limit /= 2
		}
		if !placed {
			pack.Files = append(pack.Files, File{Path: p.path, Reason: p.reason, Bytes: len(data), Truncated: len(data) > 0})
			if size() > filesLimit {
				pack.Files = pack.Files[:len(pack.Files)-1]
				break
			}
		}
	}

	// longest is the largest n in [0, max] for which set(n) keeps the pack
	// within MaxBytes (sizes grow with n), leaving set(n) applied.
	longest := func(max int, set func(n int) bool) int {
		lo, hi := 0, max
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if set(mid) && size() <= MaxBytes {
				lo = mid
			} else {
				hi = mid - 1
			}
		}
		set(lo)
		return lo
	}
	for _, l := range listings {
		header := l.header
		header.MoreFiles = l.total
		pack.Modules = append(pack.Modules, header)
		if size() > MaxBytes {
			pack.Modules = pack.Modules[:len(pack.Modules)-1]
			listings = listings[:len(pack.Modules)]
			break
		}
	}
	for i, l := range listings {
		module := &pack.Modules[i]
		longest(len(l.entries), func(n int) bool {
			dirs, ok := s.dirsOf(l.entries[:n])
			module.Dirs, module.MoreFiles = dirs, l.total-n
			return ok
		})
		if size() > MaxBytes { // only an empty listing was measured with the later headers
			module.Dirs, module.MoreFiles = nil, l.total
		}
	}
	longest(len(analogs), func(n int) bool {
		pack.Analogs = analogs[:n:n]
		if n == 0 {
			pack.Analogs = nil
		}
		return true
	})
	longest(len(layout), func(n int) bool {
		pack.Layout = layout[:n:n]
		if n == 0 {
			pack.Layout = nil
		}
		return true
	})
	if len(pack.Files)+len(pack.Modules) == 0 {
		return nil, nil
	}
	return settle(pack)
}

// settle returns the pack when it is valid; otherwise the largest valid
// pack it degrades to, dropping first the layout and the analog pairs, then
// the module listings (keeping the module paths), then the modules. A pack
// that stays invalid with its files alone is an error, never a silent "no
// pack": the selection broke an invariant, and preparation stops on it.
func settle(p *Pack) (*Pack, error) {
	if p.Valid() == nil {
		return p, nil
	}
	steps := []func(){
		func() { p.Layout, p.Analogs = nil, nil },
		func() {
			for i := range p.Modules {
				p.Modules[i] = Module{Path: p.Modules[i].Path}
			}
		},
		func() { p.Modules = nil },
	}
	for _, step := range steps {
		step()
		if len(p.Files)+len(p.Modules) == 0 {
			return nil, ErrInvalid
		}
		if p.Valid() == nil {
			return p, nil
		}
	}
	return nil, ErrInvalid
}

// excerpt is the whole file when it fits, else its leading complete lines
// within limit bytes.
func excerpt(data []byte, limit int) string {
	if len(data) <= limit {
		return string(data)
	}
	cut := data[:limit]
	if i := strings.LastIndexByte(string(cut), '\n'); i >= 0 {
		cut = cut[:i+1]
	} else {
		cut = cut[:0]
	}
	return string(cut)
}

// stemOf is a file name without its last extension; a leading dot is part of
// the name.
func stemOf(base string) string {
	if i := strings.LastIndexByte(base, '.'); i > 0 {
		return base[:i]
	}
	return base
}

var (
	tokenPattern  = regexp.MustCompile(`[A-Za-z0-9_][A-Za-z0-9_./#-]*`)
	identPattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	classPattern  = regexp.MustCompile(`^[A-Z][A-Za-z0-9_]*[a-z][A-Za-z0-9_]*$`)
	methodPattern = regexp.MustCompile(`^[a-z][a-z0-9]*([A-Z][a-z0-9]*)+$|^[a-z][a-z0-9]*(_[a-z0-9]+)+$`)
	extPattern    = regexp.MustCompile(`\.[A-Za-z0-9]{1,10}$`)
)

// maxTokens bounds the words of the issue text considered.
const maxTokens = 8192

func isMethodName(name string) bool { return len(name) >= 4 && methodPattern.MatchString(name) }

// names splits the issue text into the names it may mention, each kind in
// order of first appearance: paths and file names, identifiers that may name
// a file or a symbol (class-like, camelCase or snake_case, at least four
// characters), and directories that may name a module. A name is never
// resolved: it is only compared with bundle paths, and a path that is
// absolute or has dot segments is dropped.
func names(text string) (paths, idents, modules []string) {
	seen := map[string]bool{}
	take := func(list *[]string, kind, name string) {
		if !seen[kind+name] {
			seen[kind+name] = true
			*list = append(*list, name)
		}
	}
	for _, token := range tokenPattern.FindAllString(text, maxTokens) {
		token = strings.TrimPrefix(strings.TrimRight(token, "./#-"), "./")
		if token == "" || len(token) > workspacebundle.MaxPathBytes {
			continue
		}
		if strings.Contains(token, "/") {
			if !strings.Contains(token, "#") && workspacebundle.ValidPath(token) {
				// A path names a file (scripts/check) or a module directory.
				take(&paths, "p", token)
				if !extPattern.MatchString(path.Base(token)) {
					take(&modules, "m", token)
				}
			}
			continue
		}
		if extPattern.MatchString(token) && !strings.Contains(token, "#") && workspacebundle.ValidPath(token) {
			// A file name; Hero.findRandom is also read as identifiers below.
			take(&paths, "p", token)
		}
		parts := strings.FieldsFunc(token, func(r rune) bool { return r == '.' || r == '#' })
		if qualifiedName(token) {
			// io.example.HeroResource names the class HeroResource.
			parts = parts[len(parts)-1:]
		}
		for _, part := range parts {
			if len(part) >= 4 && identPattern.MatchString(part) && (classPattern.MatchString(part) || isMethodName(part)) {
				take(&idents, "i", part)
			}
		}
		if len(parts) == 1 && !strings.Contains(token, ".") && strings.ToLower(token) == token {
			take(&modules, "m", token) // rest-heroes, ui: kept only when a module
		}
	}
	return paths, idents, modules
}

// qualifiedName reports a dotted name of at least three identifiers whose
// last part is capitalized, such as io.example.HeroResource.
func qualifiedName(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) < 3 {
		return false
	}
	for _, p := range parts {
		if !identPattern.MatchString(p) {
			return false
		}
	}
	last := parts[len(parts)-1]
	return last[0] >= 'A' && last[0] <= 'Z'
}
