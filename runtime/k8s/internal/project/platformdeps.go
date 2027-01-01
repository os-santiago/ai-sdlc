package project

import (
	"regexp"
	"strings"
)

// The dependency list of a BOM or platform version move (issue #1499). A new
// BOM release changes versions no coordinate names: every dependency it
// manages and the Quarkus deployment artifacts of the extensions it moves.
// The overlay resolves them without running any code the candidate selects:
// the verifier sends the candidate POM's BOM imports and dependencies as
// coordinates, and the resolve task writes its own minimal POM from them (no
// build section, plugin, extension, profile, parent or repository) and runs
// only the pinned maven-dependency-plugin on it
// (deploy/tekton-ci/ci/task-maven-dependency-overlay.yaml). The candidate's
// plugins run only in the offline verification sandbox.
//
// One line per entry, joined by "\n":
//
//	bom:groupId:artifactId:version
//	dep:groupId:artifactId:type:classifier:scope:version
//
// classifier is "-" for none and version "-" for a managed version. The task
// and the admission policy check the same grammar.

// Bounds of the platform dependency list.
const (
	MaxPlatformDependencies     = 256
	MaxPlatformDependenciesText = 64 << 10
)

var (
	platformBOMLine = regexp.MustCompile(`^bom:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}:[0-9][0-9A-Za-z._+-]{0,63}$`)
	platformDepLine = regexp.MustCompile(`^dep:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}:[a-z][a-z0-9-]{0,31}:(-|[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}):(compile|provided|runtime|test):(-|[0-9][0-9A-Za-z._+-]{0,63})$`)
	platformType    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	platformClass   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
)

// ValidPlatformDependenciesParam reports whether s is "" or a list the
// resolve task accepts: 1 to MaxPlatformDependencies distinct lines of the
// grammar, at least one bom line, release versions only, at most
// MaxPlatformDependenciesText bytes.
func ValidPlatformDependenciesParam(s string) bool {
	if s == "" {
		return true
	}
	lines := strings.Split(s, "\n")
	if len(s) > MaxPlatformDependenciesText || len(lines) > MaxPlatformDependencies {
		return false
	}
	seen, boms := map[string]bool{}, 0
	for _, line := range lines {
		if seen[line] {
			return false
		}
		seen[line] = true
		parts := strings.Split(line, ":")
		switch {
		case platformBOMLine.MatchString(line):
			boms++
		case platformDepLine.MatchString(line):
		default:
			return false
		}
		if v := parts[len(parts)-1]; v != "-" && !ReleaseVersion(v) {
			return false
		}
	}
	return boms > 0
}

// PlatformDependencies returns the dependency list of a candidate pom.xml
// whose accepted version changes move a BOM import or a platform plugin
// (OverlayNeedsPOM): its BOM imports in order and its project dependencies,
// each groupId, artifactId, version, type, classifier and scope literal or a
// once-defined literal property (platformValue). ok is false when an entry
// cannot be read that way (a system scope, an unresolved property, a
// snapshot), there is no BOM, or the list exceeds its bounds; the overlay
// then holds only the coordinates and a version missing offline fails the
// candidate (the safe side). Exclusions, optional flags, non-import managed
// versions and profiles are not carried, so the resolution is a superset
// of, or close to, the candidate's.
func PlatformDependencies(candidate []byte) (string, bool) {
	root, err := parsePOM(candidate)
	if err != nil || !root.isProject() {
		return "", false
	}
	var lines []string
	add := func(line string) {
		for _, l := range lines {
			if l == line {
				return
			}
		}
		lines = append(lines, line)
	}
	for _, section := range root.children {
		managed := section.element("", "dependencyManagement")
		if !managed && !section.element("", "dependencies") {
			continue
		}
		list := section
		if managed {
			list = nil
			for _, c := range section.children {
				if c.element("", "dependencies") {
					list = c
				}
			}
			if list == nil {
				continue
			}
		}
		for _, d := range list.children {
			if !d.element("", "dependency") {
				continue
			}
			line, ok := platformEntry(root, d, managed)
			if !ok {
				return "", false
			}
			if line != "" {
				add(line)
			}
		}
	}
	s := strings.Join(lines, "\n")
	if !strings.Contains(s, "bom:") || !ValidPlatformDependenciesParam(s) {
		return "", false
	}
	return s, true
}

// platformEntry is the line of one dependency: a bom line for a managed
// import, "" for another managed dependency, a dep line for a project
// dependency.
func platformEntry(root, d *pomNode, managed bool) (string, bool) {
	group, artifact, ok := platformCoordinates(root, d.children, "")
	if !ok {
		return "", false
	}
	field := func(local, fallback string, valid func(string) bool) (string, bool) {
		count, value := 0, fallback
		for _, c := range d.children {
			if c.element("", local) {
				count++
				raw, ok := leafText(c)
				if !ok {
					return "", false
				}
				resolved, ok := platformValue(root, raw, "")
				switch {
				case ok:
					value = resolved
				case local == "version" && ReleaseVersion(raw):
					value = raw
				default:
					return "", false
				}
			}
		}
		return value, count <= 1 && valid(value)
	}
	version, ok := field("version", "-", func(v string) bool { return v == "-" || ReleaseVersion(v) })
	if !ok {
		return "", false
	}
	typ, ok := field("type", "jar", platformType.MatchString)
	if !ok {
		return "", false
	}
	classifier, ok := field("classifier", "-", func(v string) bool { return v == "-" || platformClass.MatchString(v) })
	if !ok {
		return "", false
	}
	scope, ok := field("scope", "compile", func(v string) bool {
		return v == "compile" || v == "provided" || v == "runtime" || v == "test" || (managed && v == "import")
	})
	if !ok {
		return "", false
	}
	if managed {
		if scope != "import" {
			return "", true
		}
		if typ != "pom" || version == "-" {
			return "", false
		}
		return "bom:" + group + ":" + artifact + ":" + version, true
	}
	return "dep:" + group + ":" + artifact + ":" + typ + ":" + classifier + ":" + scope + ":" + version, true
}
