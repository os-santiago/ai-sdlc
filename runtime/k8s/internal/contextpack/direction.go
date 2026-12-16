package contextpack

import (
	"path"
	"slices"
	"strings"
)

// resolveModules keeps the issue's module-like names that are modules, in
// order: a module directory itself, or a bare name (api-client) that is the
// last segment of exactly one module directory (packages/api-client). A name
// is only compared with module directories, never opened.
func (s *selector) resolveModules(names []string) []string {
	var dirs []string
	known := func() []string {
		if dirs == nil {
			dirs = append(dirs, s.modules...)
			for _, p := range s.paths {
				if slices.Contains(buildFiles, path.Base(p)) {
					dirs = append(dirs, path.Dir(p))
				}
			}
			dirs = uniqueSorted(dirs)
		}
		return dirs
	}
	var out []string
	for _, name := range names {
		resolved := ""
		if s.isModule(name) {
			resolved = name
		} else if !strings.Contains(name, "/") {
			for _, d := range known() {
				if d != "." && path.Base(d) == name && strings.Contains(d, "/") {
					if resolved != "" {
						resolved = ""
						break
					}
					resolved = d
				}
			}
		}
		if resolved != "" && !slices.Contains(out, resolved) {
			out = append(out, resolved)
		}
	}
	return out
}

// Directional cues: the words before a module name say whether the issue
// changes it or follows it. Only a strong target cue can pick a target on
// its own: "to" or "into" ("add it to payment-service", "port ... into
// rest-heroes") or a change verb right before the name ("change rest-heroes",
// "bring rest-heroes in line"). Weak target cues ("in", "on", "for",
// "inside", "within") are as often about the reference ("the fix in
// rest-villains", "added in rest-villains"), so they only break ties between
// strong candidates. Reference cues mark the module to follow ("like
// rest-villains", "following the rest-villains fix", "same approach as
// rest-villains", "similar to", "according to", "as in", "in line with").
var (
	strongTargetCues = map[string]bool{"to": true, "into": true}
	targetVerbs      = map[string]bool{"change": true, "update": true, "modify": true, "extend": true, "harden": true, "patch": true,
		"bring": true, "fix": true}
	weakTargetCues = map[string]bool{"in": true, "on": true, "for": true, "inside": true, "within": true}
	referenceCues  = map[string]bool{"like": true, "following": true, "follow": true, "follows": true, "mirror": true, "mirroring": true, "mirrors": true,
		"as": true, "from": true, "matching": true, "match": true, "per": true}
	// "similar to X", "according to X" are reference cues, not "to X".
	referenceBeforeTo = map[string]bool{"similar": true, "identical": true, "analogous": true, "equivalent": true, "according": true}
	// Words skipped between a cue and the module name.
	fillerWords = map[string]bool{"the": true, "a": true, "an": true, "its": true, "their": true, "our": true, "this": true, "that": true,
		"existing": true, "current": true}
)

// maxCueWords bounds the words looked at before a module name.
const maxCueWords = 3

// Cue kinds (cueBefore).
const (
	cueNone = iota
	cueStrongTarget
	cueWeakTarget
	cueReference
)

// votes are a module's weighted cues.
type votes struct{ strong, weak, reference int }

// cueVotes adds, per module, the cues before each of its mentions in text,
// each worth weight.
func cueVotes(text string, modules []string, weight int, v map[string]*votes) {
	locs := tokenPattern.FindAllStringIndex(text, maxTokens)
	raw := make([]string, len(locs))
	toks := make([]string, len(locs))
	for i, l := range locs {
		raw[i] = text[l[0]:l[1]]
		toks[i] = strings.ToLower(strings.TrimPrefix(strings.TrimRight(raw[i], "./#-"), "./"))
	}
	for i, tok := range toks {
		for _, m := range modules {
			if tok != strings.ToLower(m) && (!strings.Contains(m, "/") || tok != strings.ToLower(path.Base(m))) {
				continue
			}
			switch cueBefore(text, locs, raw, toks, i) {
			case cueStrongTarget:
				v[m].strong += weight
			case cueWeakTarget:
				v[m].weak += weight
			case cueReference:
				v[m].reference += weight
			}
		}
	}
}

// cueBefore is the nearest cue before token i, looking at most maxCueWords
// words back within the sentence and skipping fillers. A change verb counts
// only right before the name.
func cueBefore(text string, locs [][]int, raw, toks []string, i int) int {
	words := 0
	for j := i - 1; j >= 0 && words < maxCueWords; j-- {
		if strings.ContainsAny(text[locs[j][1]:locs[j+1][0]], ".;:!?\n") || strings.HasSuffix(raw[j], ".") {
			return cueNone
		}
		w := toks[j]
		if fillerWords[w] {
			continue
		}
		prev := ""
		if j > 0 && !strings.ContainsAny(text[locs[j-1][1]:locs[j][0]], ".;:!?\n") {
			prev = toks[j-1]
		}
		switch {
		case w == "in" && prev == "as", w == "to" && referenceBeforeTo[prev], w == "with" && prev == "line":
			return cueReference
		case strongTargetCues[w], words == 0 && targetVerbs[w]:
			return cueStrongTarget
		case weakTargetCues[w]:
			return cueWeakTarget
		case referenceCues[w]:
			return cueReference
		}
		words++
	}
	return cueNone
}

// orient puts the target module first and reports whether the issue gave a
// direction. Cues count twice in the title. The target is the module whose
// strong target cues outnumber its reference cues the most; weak target cues
// only break a tie between such modules, and a tie they do not break is no
// direction. Without such a module, the target is the one named module
// without a reference cue, when every other module has a reference cue or is
// only the module of a selected file. Otherwise the order is kept and the
// direction is unknown.
func orient(issue Issue, modules, named []string) ([]string, bool) {
	if len(modules) < 2 {
		return modules, true
	}
	v := map[string]*votes{}
	for _, m := range modules {
		v[m] = &votes{}
	}
	cueVotes(issue.Title, modules, 2, v)
	cueVotes(issue.Body, modules, 1, v)
	for _, c := range issue.AcceptanceCriteria {
		cueVotes(c, modules, 1, v)
	}
	chosen, tie := "", false
	for _, m := range modules {
		net := v[m].strong - v[m].reference
		if net <= 0 {
			continue
		}
		if chosen == "" {
			chosen = m
			continue
		}
		best := v[chosen].strong - v[chosen].reference
		switch {
		case net > best || (net == best && v[m].weak > v[chosen].weak):
			chosen, tie = m, false
		case net == best && v[m].weak == v[chosen].weak:
			tie = true
		}
	}
	if tie {
		return modules, false
	}
	if chosen == "" {
		for _, m := range modules {
			if !slices.Contains(named, m) || v[m].reference > 0 {
				continue
			}
			if chosen != "" {
				return modules, false
			}
			chosen = m
		}
		if chosen == "" {
			return modules, false
		}
	}
	order := []string{chosen}
	for _, m := range modules {
		if m != chosen {
			order = append(order, m)
		}
	}
	return order, true
}
