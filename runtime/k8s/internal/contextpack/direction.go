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

// Directional cues: the word before a module name says whether the issue
// changes it ("add it to payment-service", "in rest-heroes") or follows it
// ("like rest-villains", "following the rest-villains fix", "same approach as
// rest-villains", "similar to order-service").
var (
	targetCues    = map[string]bool{"to": true, "in": true, "into": true, "for": true, "on": true, "inside": true, "within": true}
	referenceCues = map[string]bool{"like": true, "following": true, "follow": true, "follows": true, "mirror": true, "mirroring": true, "mirrors": true,
		"as": true, "from": true, "matching": true, "match": true, "per": true}
	// "similar to X", "according to X" and "as in X" follow X.
	referenceBeforeTo = map[string]bool{"similar": true, "identical": true, "analogous": true, "equivalent": true, "according": true}
	// Words skipped between a cue and the module name.
	fillerWords = map[string]bool{"the": true, "a": true, "an": true, "its": true, "their": true, "our": true, "this": true, "that": true,
		"existing": true, "current": true}
)

// maxCueWords bounds the words looked at before a module name.
const maxCueWords = 3

// cueVotes counts, per module, the target and reference cues before each of
// its mentions in text, each worth weight.
func cueVotes(text string, modules []string, weight int, target, reference map[string]int) {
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
			case 't':
				target[m] += weight
			case 'r':
				reference[m] += weight
			}
		}
	}
}

// cueBefore is 't' for a target cue, 'r' for a reference cue or 0, looking
// at most maxCueWords words back within the sentence, skipping fillers.
func cueBefore(text string, locs [][]int, raw, toks []string, i int) byte {
	words := 0
	for j := i - 1; j >= 0 && words < maxCueWords; j-- {
		if strings.ContainsAny(text[locs[j][1]:locs[j+1][0]], ".;:!?\n") || strings.HasSuffix(raw[j], ".") {
			return 0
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
		case w == "in" && prev == "as", w == "to" && referenceBeforeTo[prev]:
			return 'r'
		case targetCues[w]:
			return 't'
		case referenceCues[w]:
			return 'r'
		}
		words++
	}
	return 0
}

// orient puts the target module first and reports whether the issue gave a
// direction. Cues count twice in the title. The target is the one module
// whose target cues outnumber its reference cues the most; failing that, the
// one named module without reference cues when every other module has a
// reference cue or is only the module of a selected file. Otherwise the
// order is kept and the direction is unknown.
func orient(issue Issue, modules, named []string) ([]string, bool) {
	if len(modules) < 2 {
		return modules, true
	}
	target, reference := map[string]int{}, map[string]int{}
	cueVotes(issue.Title, modules, 2, target, reference)
	cueVotes(issue.Body, modules, 1, target, reference)
	for _, c := range issue.AcceptanceCriteria {
		cueVotes(c, modules, 1, target, reference)
	}
	chosen, best, tie := "", 0, false
	for _, m := range modules {
		switch net := target[m] - reference[m]; {
		case net > best:
			chosen, best, tie = m, net, false
		case net == best && net > 0:
			tie = true
		}
	}
	if chosen == "" || tie {
		chosen = ""
		for _, m := range modules {
			if !slices.Contains(named, m) || reference[m] > 0 {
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
