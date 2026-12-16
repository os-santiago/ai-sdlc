package contextpack

import (
	"cmp"
	"path"
	"slices"
	"strings"
	"unicode"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Module map bounds (VersionMap packs). A module's listing, its analog pairs
// and the layout are cut further by MaxBytes.
const (
	MaxModuleFiles = 128 // listed files of one module
	MaxModuleDirs  = 64  // directories of one module's listing
	MaxModuleRoots = 8   // source roots of one module
	MaxAnalogs     = 16  // analog file pairs
	MaxLayout      = 32  // other modules of the repository
	// mapReserveBytes is the room the files leave for the module map: at
	// most this much, and only what the map needs.
	mapReserveBytes = 8 * 1024
	// maxSiblings bounds the reference modules compared with the target.
	maxSiblings = 2
	// maxAnalogFiles bounds the reference files one sibling adds.
	maxAnalogFiles = 2
	// maxWords bounds the distinct issue words the analog ranking uses;
	// maxAnalogScanBytes bounds the reference file contents it reads.
	maxWords           = 256
	maxAnalogScanBytes = 4 * 1024 * 1024
)

// Module is a module directory ("." for the repository root) the selection
// touches. In a VersionMap pack it carries its build file, its source roots
// (src/<set>/<kind>) and a listing of its files with their sizes: source
// files first, then the files at most two levels below a source root or
// directly in the module directory, each group in path order; MoreFiles
// counts its other files. Every path is a repository path. Tests and
// MoreTests are the VersionLegacy form (test files only).
type Module struct {
	Path      string   `json:"path"`
	Build     string   `json:"build,omitempty"`
	Roots     []string `json:"roots,omitempty"`
	Dirs      []Dir    `json:"dirs,omitempty"`
	MoreFiles int      `json:"moreFiles,omitempty"`
	Tests     []string `json:"tests,omitempty"`
	MoreTests int      `json:"moreTests,omitempty"`
}

// Dir is one directory of a module listing ("." for the repository root)
// and its listed files.
type Dir struct {
	Path  string  `json:"path"`
	Files []Entry `json:"files"`
}

// Entry is a listed file: its name in its directory and its size.
type Entry struct {
	Name  string `json:"name"`
	Bytes int    `json:"bytes"`
}

// Analog pairs a file of the target module with the file of a sibling
// module at the corresponding path (Analogs).
type Analog struct {
	Target    string `json:"target"`
	Reference string `json:"reference"`
}

// LayoutModule is another module of the repository and its build file.
type LayoutModule struct {
	Path  string `json:"path"`
	Build string `json:"build,omitempty"`
}

// sibling is a reference module whose name differs from the target's in one
// word (rest-villains for rest-heroes). Its files correspond to the target's
// when renaming that word, in its plural, singular, lower, Title and UPPER
// forms, maps one path onto the other.
type sibling struct {
	target, ref string
	words       []string // the two module words and their singular forms, lower case
	namesake    string   // the target's class name after its module word: Hero
	pairs       []Analog // every corresponding eligible pair: non-test targets first, then path order
	counterpart map[string]string
}

// moduleOrder lists the modules in first, then those of the picked files,
// then the named modules that are modules, in order, at most MaxModules.
func (s *selector) moduleOrder(first []string, picked []pick, named []string) []string {
	var order []string
	add := func(dir string) {
		if dir != "" && !slices.Contains(order, dir) && len(order) < MaxModules {
			order = append(order, dir)
		}
	}
	for _, dir := range first {
		add(dir)
	}
	for _, p := range picked {
		add(s.moduleOf(p.path))
	}
	for _, name := range named {
		if s.isModule(name) {
			add(name)
		}
	}
	return order
}

// siblings are the modules after the first (the target) that are its
// siblings: the same parent directory and a name of the same words, all
// lower-case letters and digits separated by - or _, but for one word of
// letters. At most maxSiblings, in order.
func (s *selector) siblings(modules []string) []sibling {
	if len(modules) < 2 {
		return nil
	}
	target := modules[0]
	var out []sibling
	for _, ref := range modules[1:] {
		if len(out) >= maxSiblings {
			break
		}
		from, to, ok := renamedWord(ref, target)
		if !ok {
			continue
		}
		out = append(out, s.pair(target, ref, from, to))
	}
	return out
}

// renamedWord is the one word that differs between two sibling module
// directories, as it is in a and in b.
func renamedWord(a, b string) (string, string, bool) {
	if a == "." || b == "." || a == b || path.Dir(a) != path.Dir(b) {
		return "", "", false
	}
	split := func(s string) []string {
		return strings.FieldsFunc(s, func(r rune) bool { return r == '-' || r == '_' })
	}
	wa, wb := split(path.Base(a)), split(path.Base(b))
	if len(wa) != len(wb) || len(wa) == 0 {
		return "", "", false
	}
	diff := -1
	for i := range wa {
		if !lowerWord(wa[i]) || !lowerWord(wb[i]) {
			return "", "", false
		}
		if wa[i] != wb[i] {
			if diff >= 0 {
				return "", "", false
			}
			diff = i
		}
	}
	if diff < 0 || len(wa[diff]) < 3 || len(wb[diff]) < 3 || !letters(wa[diff]) || !letters(wb[diff]) {
		return "", "", false
	}
	return wa[diff], wb[diff], true
}

func lowerWord(w string) bool {
	return w != "" && strings.IndexFunc(w, func(r rune) bool { return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') }) < 0
}

func letters(w string) bool {
	return strings.IndexFunc(w, func(r rune) bool { return !(r >= 'a' && r <= 'z') }) < 0
}

// singular is a plural English word's singular, by suffix only: heroes to
// hero, villains to villain, stories to story; any other word is itself.
func singular(w string) string {
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y"
	case len(w) > 4 && (strings.HasSuffix(w, "oes") || strings.HasSuffix(w, "ses") || strings.HasSuffix(w, "xes") || strings.HasSuffix(w, "ches") || strings.HasSuffix(w, "shes")):
		return w[:len(w)-2]
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		return w[:len(w)-1]
	}
	return w
}

// renamer maps a module word onto another in its plural and singular forms,
// each lower case, Title case and upper case; a plural is tried before its
// singular, so heroes never becomes villaines.
func renamer(from, to string) *strings.Replacer {
	forms := [][2]string{{from, to}, {singular(from), singular(to)}}
	var args []string
	for _, f := range forms {
		args = append(args, f[0], f[1], title(f[0]), title(f[1]), strings.ToUpper(f[0]), strings.ToUpper(f[1]))
	}
	return strings.NewReplacer(args...)
}

// pair finds the corresponding eligible files of the target and the
// reference module, renaming each module-relative path in both directions;
// a renamed path is only looked up among eligible files, never opened.
func (s *selector) pair(target, ref, refWord, targetWord string) sibling {
	sib := sibling{target: target, ref: ref, counterpart: map[string]string{}, namesake: title(singular(targetWord)),
		words: uniqueSorted([]string{refWord, targetWord, singular(refWord), singular(targetWord)})}
	toTarget, toRef := renamer(refWord, targetWord), renamer(targetWord, refWord)
	seen := map[Analog]bool{}
	look := func(file, fromModule, toModule string, r *strings.Replacer, refSide bool) {
		mapped := toModule + "/" + r.Replace(strings.TrimPrefix(file, fromModule+"/"))
		if _, ok := s.files[mapped]; !ok || s.moduleOf(mapped) != toModule {
			return
		}
		a := Analog{Target: mapped, Reference: file}
		if !refSide {
			a = Analog{Target: file, Reference: mapped}
		}
		if !seen[a] {
			seen[a] = true
			sib.pairs = append(sib.pairs, a)
		}
	}
	for _, file := range s.moduleFiles(ref) {
		look(file, ref, target, toTarget, true)
	}
	for _, file := range s.moduleFiles(target) {
		look(file, target, ref, toRef, false)
	}
	slices.SortFunc(sib.pairs, func(a, b Analog) int {
		if ta, tb := s.isTest(a.Target), s.isTest(b.Target); ta != tb {
			if ta {
				return 1
			}
			return -1
		}
		return cmp.Or(strings.Compare(a.Target, b.Target), strings.Compare(a.Reference, b.Reference))
	})
	for _, a := range sib.pairs {
		if _, ok := sib.counterpart[a.Target]; !ok {
			sib.counterpart[a.Target] = a.Reference
		}
		if _, ok := sib.counterpart[a.Reference]; !ok {
			sib.counterpart[a.Reference] = a.Target
		}
	}
	return sib
}

func title(w string) string { return strings.ToUpper(w[:1]) + w[1:] }

// namesakePair is the first pair of non-test source files named after the
// target's module word (Hero.java for rest-heroes, with Villain.java): the
// entity a service module is usually named after.
func (s *selector) namesakePair(sib sibling) (Analog, bool) {
	for _, a := range sib.pairs {
		if stemOf(path.Base(a.Target)) == sib.namesake && sourceExtensions[path.Ext(a.Target)] && !s.isTest(a.Target) {
			return a, true
		}
	}
	return Analog{}, false
}

func uniqueSorted(list []string) []string {
	slices.Sort(list)
	return slices.Compact(list)
}

// moduleFiles are the eligible files of a module, in path order: below its
// directory and not in a nested module.
func (s *selector) moduleFiles(module string) []string {
	var files []string
	for _, p := range s.paths {
		if s.ctx.Err() != nil {
			return nil
		}
		if (module == "." || strings.HasPrefix(p, module+"/")) && s.moduleOf(p) == module {
			files = append(files, p)
		}
	}
	return files
}

// weights counts the issue's words (words), each at most maxWeight times:
// a word the issue repeats says more about it than one it uses once.
func weights(text string) map[string]int {
	counts := map[string]int{}
	for _, w := range splitWords(text) {
		if _, ok := counts[w]; ok || len(counts) < maxWords {
			counts[w] = min(counts[w]+1, maxWeight)
		}
	}
	return counts
}

// maxWeight bounds the weight of one issue word.
const maxWeight = 8

// words splits text into its distinct lower-case words of at least four
// letters or digits, camelCase and snake_case split, plurals made singular,
// in order of first appearance.
func words(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, w := range splitWords(text) {
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

// splitWords is every word of text, as words splits them, repeats included.
func splitWords(text string) []string {
	var out []string
	var word []rune
	flush := func() {
		if len(word) >= 4 {
			out = append(out, singular(strings.ToLower(string(word))))
		}
		word = word[:0]
	}
	runes := []rune(text)
	for i, r := range runes {
		if r > unicode.MaxASCII || !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			flush()
			continue
		}
		// A word ends before an upper-case letter that follows a lower-case
		// letter (heroName) or starts a word after capitals (HTTPServer).
		if len(word) > 0 && r >= 'A' && r <= 'Z' {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z'
			if prev >= 'a' && prev <= 'z' || prev >= '0' && prev <= '9' || (prev >= 'A' && prev <= 'Z' && nextLower) {
				flush()
			}
		}
		word = append(word, r)
	}
	flush()
	return out
}

// analogFiles ranks the reference module's listed files (source and
// near-root files) by the issue words they share, ignoring the module words
// and "test": a word in the file name counts eight times its weight
// (weights) times its rarity among those names, a word in the contents its
// weight times its rarity among those contents (a word in more than half of
// them counts nothing). Rarity is the number of candidates divided by the
// number holding the word, so the ranking is integer and deterministic. Ties
// prefer non-test files, then path order. It returns at most maxAnalogFiles
// files with a positive score.
func (s *selector) analogFiles(sib sibling, issueWeights map[string]int) []string {
	want := map[string]int{}
	for w, weight := range issueWeights {
		// The module words name every file of both modules, and "test"
		// only says what a file is, which the ranking already weighs.
		if !slices.Contains(sib.words, w) && w != "test" {
			want[w] = weight
		}
	}
	if len(want) == 0 {
		return nil
	}
	var candidates []string
	for _, file := range s.moduleFiles(sib.ref) {
		if s.tier(sib.ref, file) < 2 {
			candidates = append(candidates, file)
		}
	}
	n := len(candidates)
	if n == 0 {
		return nil
	}
	nameWords := make([][]string, n)
	contentWords := make([][]string, n)
	nameDF, contentDF := map[string]int{}, map[string]int{}
	scanned, exhausted := 0, false
	for i, file := range candidates {
		if s.ctx.Err() != nil {
			return nil
		}
		for _, w := range words(stemOf(path.Base(file))) {
			if want[w] > 0 {
				nameWords[i] = append(nameWords[i], w)
				nameDF[w]++
			}
		}
		// Contents are read in path order until the budget is spent; a file
		// larger than maxScanFileBytes is skipped.
		data := s.files[file]
		if exhausted || len(data) > maxScanFileBytes {
			continue
		}
		if scanned+len(data) > maxAnalogScanBytes {
			exhausted = true
			continue
		}
		scanned += len(data)
		for _, w := range words(string(data)) {
			if want[w] > 0 {
				contentWords[i] = append(contentWords[i], w)
				contentDF[w]++
			}
		}
	}
	type ranked struct {
		file  string
		score int
		test  bool
	}
	var list []ranked
	for i, file := range candidates {
		score := 0
		for _, w := range nameWords[i] {
			score += 8 * want[w] * (n / nameDF[w])
		}
		for _, w := range contentWords[i] {
			if contentDF[w]*2 <= n {
				score += want[w] * (n / contentDF[w])
			}
		}
		if score > 0 {
			list = append(list, ranked{file, score, s.isTest(file)})
		}
	}
	slices.SortFunc(list, func(a, b ranked) int {
		if a.score != b.score {
			return b.score - a.score
		}
		if a.test != b.test {
			if a.test {
				return 1
			}
			return -1
		}
		return strings.Compare(a.file, b.file)
	})
	var out []string
	for _, r := range list[:min(len(list), maxAnalogFiles)] {
		out = append(out, r.file)
	}
	return out
}

// tier orders a module's files for its listing: 0 for a source file, 1 for
// another file at most two levels below a source root (src/<set>/<kind>) or
// directly in the module directory, 2 for any other file (counted only).
func (s *selector) tier(module, file string) int {
	if sourceExtensions[path.Ext(file)] {
		return 0
	}
	rel := file
	if module != "." {
		rel = strings.TrimPrefix(file, module+"/")
	}
	if !strings.Contains(rel, "/") {
		return 1
	}
	if r, below := sourceRoot(module, file); r != "" && below <= 2 {
		return 1
	}
	return 2
}

// root is a module file's source root, or "".
func root(module, file string) string {
	r, _ := sourceRoot(module, file)
	return r
}

// sourceRoot is a module file's source root, src/<set>/<kind> below the
// module (rest/src/main/java), or <set>/<kind> below a module whose own
// directory is src (src/main/java for the module src), and the number of
// path segments below it; "" when the file is under no source root.
func sourceRoot(module, file string) (string, int) {
	rel := file
	if module != "." {
		rel = strings.TrimPrefix(file, module+"/")
	}
	segments := strings.Split(rel, "/")
	switch {
	case len(segments) >= 4 && segments[0] == "src":
		r := strings.Join(segments[:3], "/")
		if module != "." {
			r = module + "/" + r
		}
		return r, len(segments) - 3
	case module != "." && path.Base(module) == "src" && len(segments) >= 3:
		return module + "/" + strings.Join(segments[:2], "/"), len(segments) - 2
	}
	return "", 0
}

// buildFile is the module's first eligible build file (buildFiles order).
func (s *selector) buildFile(module string) string {
	for _, b := range buildFiles {
		candidate := b
		if module != "." {
			candidate = module + "/" + b
		}
		if _, ok := s.files[candidate]; ok {
			return candidate
		}
	}
	return ""
}

// moduleListing is a module's header and its listing candidates, in listing
// priority (tier, then path), at most MaxModuleFiles; total counts every
// eligible file of the module.
type moduleListing struct {
	header  Module
	entries []string
	total   int
}

func (s *selector) listing(module string) moduleListing {
	l := moduleListing{header: Module{Path: module, Build: s.buildFile(module)}}
	files := s.moduleFiles(module)
	l.total = len(files)
	var roots []string
	for _, f := range files {
		if r := root(module, f); r != "" && !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
	}
	slices.Sort(roots)
	l.header.Roots = roots[:min(len(roots), MaxModuleRoots)]
	for t := 0; t < 2; t++ {
		for _, f := range files {
			if len(l.entries) < MaxModuleFiles && s.tier(module, f) == t {
				l.entries = append(l.entries, f)
			}
		}
	}
	return l
}

// dirsOf groups listed files by directory, in path order. It reports false
// when they need more than MaxModuleDirs directories.
func (s *selector) dirsOf(files []string) ([]Dir, bool) {
	// By directory, then path: a directory's files are contiguous even when
	// a sibling file sorts after its subdirectories (go.mod, internal/x.go,
	// main.go), and directories come in the order Valid requires.
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b string) int { return cmp.Or(strings.Compare(path.Dir(a), path.Dir(b)), strings.Compare(a, b)) })
	var dirs []Dir
	for _, f := range sorted {
		dir := path.Dir(f)
		if len(dirs) == 0 || dirs[len(dirs)-1].Path != dir {
			if len(dirs) == MaxModuleDirs {
				return nil, false
			}
			dirs = append(dirs, Dir{Path: dir, Files: []Entry{}})
		}
		d := &dirs[len(dirs)-1]
		d.Files = append(d.Files, Entry{Name: path.Base(f), Bytes: len(s.files[f])})
	}
	return dirs, true
}

// layout lists the repository's other modules: the manifest's Maven modules
// and the directories with an eligible build file, not in exclude and
// holding at least one eligible file (so it names no module the publication
// scope hides entirely), the shallowest first, then in path order, at most
// MaxLayout.
func (s *selector) layout(exclude []string) []LayoutModule {
	set := map[string]bool{}
	for _, m := range s.modules {
		set[m] = true
	}
	for _, p := range s.paths {
		if slices.Contains(buildFiles, path.Base(p)) {
			set[path.Dir(p)] = true
		}
	}
	var dirs []string
	for d := range set {
		if !slices.Contains(exclude, d) && (d == "." || workspacebundle.ValidPath(d)) && s.holdsEligible(d) {
			dirs = append(dirs, d)
		}
	}
	depth := func(d string) int {
		if d == "." {
			return 0
		}
		return strings.Count(d, "/") + 1
	}
	slices.SortFunc(dirs, func(a, b string) int { return cmp.Or(depth(a)-depth(b), strings.Compare(a, b)) })
	var out []LayoutModule
	for _, d := range dirs[:min(len(dirs), MaxLayout)] {
		out = append(out, LayoutModule{Path: d, Build: s.buildFile(d)})
	}
	return out
}

// holdsEligible reports whether a directory holds an eligible file.
func (s *selector) holdsEligible(dir string) bool {
	if dir == "." {
		return len(s.paths) > 0
	}
	i, _ := slices.BinarySearch(s.paths, dir+"/")
	return i < len(s.paths) && strings.HasPrefix(s.paths[i], dir+"/")
}

// analogList is the pairs the pack lists: first the pairs of picked files,
// in pick order, then the others in their sibling order, at most MaxAnalogs.
func analogList(sibs []sibling, picked []pick) []Analog {
	var out []Analog
	seen := map[Analog]bool{}
	add := func(a Analog) {
		if !seen[a] && len(out) < MaxAnalogs {
			seen[a] = true
			out = append(out, a)
		}
	}
	for _, p := range picked {
		for _, sib := range sibs {
			for _, a := range sib.pairs {
				if a.Target == p.path || a.Reference == p.path {
					add(a)
				}
			}
		}
	}
	for _, sib := range sibs {
		for _, a := range sib.pairs {
			add(a)
		}
	}
	return out
}

// validMap checks a VersionMap pack's module listings, analogs and layout.
func (p Pack) validMap() bool {
	under := func(module, file string) bool {
		return module == "." || strings.HasPrefix(file, module+"/")
	}
	modules := map[string]bool{}
	for _, m := range p.Modules {
		if (m.Path != "." && !workspacebundle.ValidPath(m.Path)) || modules[m.Path] || m.Tests != nil || m.MoreTests != 0 ||
			len(m.Roots) > MaxModuleRoots || len(m.Dirs) > MaxModuleDirs || m.MoreFiles < 0 || m.MoreFiles > workspacebundle.MaxFiles {
			return false
		}
		modules[m.Path] = true
		if m.Build != "" && (!workspacebundle.ValidPath(m.Build) || !slices.Contains(buildFiles, path.Base(m.Build)) || path.Dir(m.Build) != m.Path) {
			return false
		}
		for i, r := range m.Roots {
			if !workspacebundle.ValidPath(r) || !under(m.Path, r) || (i > 0 && m.Roots[i-1] >= r) {
				return false
			}
		}
		listed := 0
		for i, d := range m.Dirs {
			if (d.Path != "." && !workspacebundle.ValidPath(d.Path)) || (d.Path == "." && m.Path != ".") || (d.Path != "." && !under(m.Path, d.Path+"/x")) ||
				(i > 0 && m.Dirs[i-1].Path >= d.Path) || len(d.Files) == 0 {
				return false
			}
			for j, e := range d.Files {
				full := e.Name
				if d.Path != "." {
					full = d.Path + "/" + e.Name
				}
				if e.Name == "" || strings.Contains(e.Name, "/") || !workspacebundle.ValidPath(full) || e.Bytes < 0 || e.Bytes > workspacebundle.MaxFileBytes ||
					(j > 0 && d.Files[j-1].Name >= e.Name) {
					return false
				}
				listed++
			}
		}
		if listed > MaxModuleFiles {
			return false
		}
	}
	if len(p.Analogs) > MaxAnalogs || len(p.Layout) > MaxLayout {
		return false
	}
	// Reasons and pairs agree with the direction.
	directed, undirected := false, false
	for _, f := range p.Files {
		directed = directed || f.Reason == ReasonAnalog || f.Reason == ReasonCounterpart
		undirected = undirected || f.Reason == ReasonSibling
	}
	switch p.Direction {
	case "":
		if directed || undirected || len(p.Analogs) > 0 {
			return false
		}
	case DirectionDirected:
		if undirected {
			return false
		}
	case DirectionUndirected:
		if directed {
			return false
		}
	default:
		return false
	}
	pairs := map[Analog]bool{}
	for _, a := range p.Analogs {
		if !workspacebundle.ValidPath(a.Target) || !workspacebundle.ValidPath(a.Reference) || a.Target == a.Reference || pairs[a] {
			return false
		}
		pairs[a] = true
	}
	for _, l := range p.Layout {
		if (l.Path != "." && !workspacebundle.ValidPath(l.Path)) || modules[l.Path] ||
			(l.Build != "" && (!workspacebundle.ValidPath(l.Build) || !slices.Contains(buildFiles, path.Base(l.Build)) || path.Dir(l.Build) != l.Path)) {
			return false
		}
		modules[l.Path] = true
	}
	return true
}
