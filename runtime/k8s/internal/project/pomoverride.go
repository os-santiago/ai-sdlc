package project

import (
	"path"
	"regexp"
	"strings"
)

// An advised dependency override (issue #1531) fixes a vulnerable package
// that a module's platform BOM manages when no release of that BOM in its
// major line manages the fixed version (for example
// io.opentelemetry:opentelemetry-api under the Quarkus 3.x BOM). The
// vulnerability intake files it only for a deterministic advisory from a
// source its policy allows, and names the override in the issue body with
// one marker:
//
//	<!-- ai-sdlc-advised-override: <manifest> <groupId>:<artifactId>:<version> -->
//
// The override is the package family's official BOM at the advised version,
// imported ahead of every other BOM import:
//
//	<dependencyManagement><dependencies>
//	  <dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-bom</artifactId>
//	    <version>1.67.0</version><type>pom</type><scope>import</scope></dependency>
//	  <dependency><groupId>io.quarkus.platform</groupId><artifactId>quarkus-bom</artifactId>...
//
// Why a BOM import placed first, not a managed entry of the package: Maven
// applies the first import that manages a key, and every explicit
// dependencyManagement entry wins over every import. An explicit entry for
// opentelemetry-api alone would move the API and leave
// opentelemetry-context, -sdk and the rest of the family at the platform's
// version, a misaligned family. The family BOM, imported before the platform
// BOM, moves the whole family together and nothing outside it.
//
// Verification accepts the candidate's pom.xml as such an override, besides
// the literal grammar of pomversions.go, only when all of these hold:
//
//   - the admitted issue carries exactly one marker, in the exact grammar
//     (ParseAdvisedOverride), and the pom.xml is the one it names;
//   - the BOM's groupId is a literal coordinate and its version a literal
//     release (ReleaseVersion);
//   - the base and candidate POMs are identical except that
//     project/dependencyManagement/dependencies gains exactly one dependency
//     element: no attributes, and exactly the children groupId, artifactId,
//     version, type and scope (each once, a one-piece leaf, in any order)
//     with the marker's groupId, artifactId and version, type "pom" and
//     scope "import" (no classifier, optional or exclusions);
//   - the base declares project/dependencyManagement and its dependencies
//     exactly once, does not already list the BOM, and lists at least one
//     BOM import; no dependency before the inserted one is an import (or has
//     a scope that cannot be read in one piece), so the override precedes
//     every BOM import.
//
// The change is recorded as one added managed BOM change (Added, From ""),
// so the reviewer sees it, and the overlay resolves the candidate POM's BOM
// imports in order (OverlayNeedsPOM, PlatformDependencies). The dependency
// maintenance rule never accepts it (Upgrade is false for an added import):
// the pass needs a test that fails on the base code, which shows the
// resolved version moved.

// AdvisedOverride is the override an admitted issue's marker names.
type AdvisedOverride struct {
	Manifest   string
	GroupID    string
	ArtifactID string
	Version    string
}

const advisedOverridePrefix = "<!-- ai-sdlc-advised-override:"

var advisedOverrideMarker = regexp.MustCompile(`^<!-- ai-sdlc-advised-override: ([A-Za-z0-9._@+/-]+) ([A-Za-z0-9_][A-Za-z0-9_.-]{0,99}):([A-Za-z0-9_][A-Za-z0-9_.-]{0,99}):([0-9][0-9A-Za-z._+-]{0,63}) -->$`)

// ParseAdvisedOverride returns the override an issue body names, ok false
// unless the body holds the marker prefix exactly once, on a line of its own
// that is exactly the marker grammar, naming a clean path to a pom.xml and a
// literal release. A second marker, even a malformed one, refuses: the issue
// cannot name two overrides, and which one counts is never guessed.
func ParseAdvisedOverride(body string) (AdvisedOverride, bool) {
	if strings.Count(body, advisedOverridePrefix) != 1 {
		return AdvisedOverride{}, false
	}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !strings.Contains(line, advisedOverridePrefix) {
			continue
		}
		m := advisedOverrideMarker.FindStringSubmatch(line)
		if m == nil {
			return AdvisedOverride{}, false
		}
		o := AdvisedOverride{Manifest: m[1], GroupID: m[2], ArtifactID: m[3], Version: m[4]}
		if cleanPath(o.Manifest) != nil || path.Base(o.Manifest) != "pom.xml" || !ReleaseVersion(o.Version) ||
			!overlayCoordinate.MatchString(o.GroupID) || !overlayCoordinate.MatchString(o.ArtifactID) {
			return AdvisedOverride{}, false
		}
		return o, true
	}
	return AdvisedOverride{}, false
}

// AdvisedOverrideChange returns the one change an advised override makes to
// the pom.xml at file, ok false unless the change from base to candidate is
// exactly that override (see above).
func AdvisedOverrideChange(file string, base, candidate []byte, o AdvisedOverride) ([]DependencyVersionChange, bool) {
	if cleanPath(file) != nil || file != o.Manifest || path.Base(file) != "pom.xml" || !ReleaseVersion(o.Version) ||
		!overlayCoordinate.MatchString(o.GroupID) || !overlayCoordinate.MatchString(o.ArtifactID) {
		return nil, false
	}
	a, err := parsePOM(base)
	if err != nil {
		return nil, false
	}
	b, err := parsePOM(candidate)
	if err != nil {
		return nil, false
	}
	if !a.isProject() || a.name != b.name || !sameAttrs(a.attrs, b.attrs) || len(a.children) != len(b.children) {
		return nil, false
	}
	space := a.name.Space
	found := false
	for i := range a.children {
		x, y := a.children[i], b.children[i]
		if !x.element(space, "dependencyManagement") {
			if !sameNode(x, y) {
				return nil, false
			}
			continue
		}
		// One dependencyManagement only: a second one is ambiguous.
		if found || !sameShell(x, y) {
			return nil, false
		}
		found = true
		lists := 0
		for j := range x.children {
			p, q := x.children[j], y.children[j]
			if !p.element(space, "dependencies") {
				if !sameNode(p, q) {
					return nil, false
				}
				continue
			}
			if lists++; lists > 1 || !overrideInserted(space, p, q, o) {
				return nil, false
			}
		}
		if lists != 1 {
			return nil, false
		}
	}
	if !found {
		return nil, false
	}
	return []DependencyVersionChange{{Path: file, GroupID: o.GroupID, ArtifactID: o.ArtifactID, Managed: true, BOM: true,
		Added: true, To: o.Version}}, true
}

// overrideInserted reports whether the candidate's managed dependencies q
// are the base's p with exactly the override's import inserted before every
// BOM import of p, and before every entry whose scope is interpolated (it
// may resolve to import); a possible import with interpolated coordinates
// refuses, since it may be the family BOM.
func overrideInserted(space string, p, q *pomNode, o AdvisedOverride) bool {
	if p.name != q.name || !sameAttrs(p.attrs, q.attrs) || len(q.children) != len(p.children)+1 {
		return false
	}
	at := len(p.children)
	for i := range p.children {
		if !sameNode(p.children[i], q.children[i]) {
			at = i
			break
		}
	}
	for i := at; i < len(p.children); i++ {
		if !sameNode(p.children[i], q.children[i+1]) {
			return false
		}
	}
	if !overrideImport(space, q.children[at], o) {
		return false
	}
	imports := 0
	for i, d := range p.children {
		if !d.element(space, "dependency") {
			if d.isText() {
				return false
			}
			continue
		}
		group, artifact, ok := coordinates(space, d.children)
		if !ok || (group == o.GroupID && artifact == o.ArtifactID) {
			// The BOM is already listed (its version moves by the
			// literal grammar instead), or a coordinate is unreadable.
			return false
		}
		bom, ok := importScope(space, true, d.children)
		if !ok {
			return false
		}
		// An interpolated scope may resolve to import, as
		// PlatformDependencies resolves it, so such an entry counts as a
		// possible import: the override must come before it too. A possible
		// import with interpolated coordinates may be the family BOM itself.
		if bom || interpolatedScope(space, d.children) {
			if i < at || strings.Contains(group, "${") || strings.Contains(artifact, "${") {
				return false
			}
		}
		if bom {
			imports++
		}
	}
	return imports > 0
}

// interpolatedScope reports whether a dependency's scope holds a property
// reference.
func interpolatedScope(space string, children []*pomNode) bool {
	for _, c := range children {
		if c.element(space, "scope") {
			if scope, ok := leafText(c); !ok || strings.Contains(scope, "${") {
				return true
			}
		}
	}
	return false
}

// overrideImport reports whether d is exactly the override's BOM import.
func overrideImport(space string, d *pomNode, o AdvisedOverride) bool {
	if !d.element(space, "dependency") || len(d.attrs) != 0 || len(d.children) != 5 {
		return false
	}
	want := map[string]string{"groupId": o.GroupID, "artifactId": o.ArtifactID, "version": o.Version, "type": "pom", "scope": "import"}
	seen := map[string]bool{}
	for _, c := range d.children {
		if c.isText() || c.name.Space != space {
			return false
		}
		value, ok := want[c.name.Local]
		if !ok || seen[c.name.Local] {
			return false
		}
		seen[c.name.Local] = true
		text, ok := leafText(c)
		if !ok || text != value {
			return false
		}
	}
	return len(seen) == 5
}
