package project

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// A dependency version update is the one change to a dependency key file the
// verifier accepts (issue #1036, epic #1035 step 3): a vulnerability fix that
// only moves a declared Maven dependency to another release, or drops its
// pinned version so the managed (BOM) version applies. Everything else in a
// key file stays harness, because the dependency cache was filled from the
// base revision's files with network access.
//
// The accepted grammar, between the base and the candidate pom.xml, read as
// XML trees with comments and whitespace-only text ignored:
//
//   - the trees are identical except inside the project's properties (see
//     the last item) and inside dependency elements at
//     project/dependencies/dependency or
//     project/dependencyManagement/dependencies/dependency (in the project's
//     namespace; profiles, plugins, extensions and the parent are not
//     included);
//   - such a dependency keeps its attributes and every child other than
//     version, in order and byte for byte (so groupId, artifactId, type,
//     classifier, scope, optional and exclusions are unchanged);
//   - the base declares exactly one version child, a leaf; the candidate
//     declares the same leaf with a literal release version
//     (ReleaseVersion), or none;
//   - or, outside dependencies, only the value of a project property that
//     is read as such a dependency version and nowhere else changes, to a
//     literal release (a property version update, pomproperties.go).
//
// A file either side cannot read this way (not UTF-8, a DOCTYPE, entity or
// other directive, a processing instruction other than the leading XML
// declaration, a comment holding "--", an xml:space attribute, more than one
// root, too deep or too large) is not a version update.

// DependencyVersionChange is one dependency whose version a candidate's
// pom.xml changes. To is "" when the candidate removes the version. The
// fields are repository data in a conservative character set, safe to show
// the reviewer and to bind into a decision.
type DependencyVersionChange struct {
	Path       string `json:"path"`
	GroupID    string `json:"groupId"`
	ArtifactID string `json:"artifactId"`
	// Managed marks a dependency of dependencyManagement.
	Managed bool `json:"managed,omitempty"`
	// BOM marks a managed import of a bill of materials (type pom, scope
	// import): its version moves every version the BOM manages.
	BOM  bool   `json:"bom,omitempty"`
	From string `json:"from"`
	To   string `json:"to"`
	// Property names the project property the candidate changes when the
	// dependency's version is "${Property}" on both sides (a property
	// version update, see pomproperties.go). It is omitted otherwise, so
	// literal changes and their digests are unchanged.
	Property string `json:"property,omitempty"`
	// Plugin marks a build plugin whose version a platform version move
	// changes with the BOM (pomplatform.go); GroupID and ArtifactID are the
	// plugin's. It is omitted otherwise.
	Plugin bool `json:"plugin,omitempty"`
	// Added marks the managed BOM import an advised dependency override
	// adds (pomoverride.go, issue #1531): From is "" and To is the BOM's
	// release. It is omitted otherwise, so other changes and their digests
	// are unchanged.
	Added bool `json:"added,omitempty"`
}

// Bounds of a version update.
const (
	// MaxDependencyVersionChanges bounds the changes of one candidate. A
	// candidate with more is not a version update: the reviewer always
	// sees the complete list.
	MaxDependencyVersionChanges = 32
	maxPOMBytes                 = MaxPublishedFileBytes
	maxPOMDepth                 = 64
	maxPOMNodes                 = 65536
)

// xmlTrim trims what Java's String.trim, which Maven applies to values,
// removes from XML text: the characters up to U+0020, of which XML allows
// only these four. Other Unicode spaces (U+00A0, U+0085, U+2028, U+3000)
// are content, so a change to them is a real difference.
func xmlTrim(s string) string { return strings.Trim(s, " \t\r\n") }

var (
	errNotVersionUpdate = errors.New("not a dependency version update")
	// releaseVersion is a literal release: it starts with a digit and holds
	// only letters, digits, '.', '_', '+' and '-' (no property, range or
	// list).
	releaseVersion = regexp.MustCompile(`^[0-9][0-9A-Za-z._+-]{0,63}$`)
	// timestampedSnapshot is a deployed snapshot's unique version
	// (1.0-20240101.123456-7), which names a snapshot without the word.
	timestampedSnapshot = regexp.MustCompile(`-[0-9]{8}\.[0-9]{6}-[0-9]+$`)
	// coordinateText is how a reported groupId or artifactId (or a base
	// version, which may be a property reference) may look.
	coordinateText = regexp.MustCompile(`^[0-9A-Za-z._${}-]{1,128}$`)
)

// ReleaseVersion reports whether v is a version the grammar accepts as a new
// value: a literal release, not a SNAPSHOT, and not Maven's LATEST or RELEASE
// meta versions.
func ReleaseVersion(v string) bool {
	upper := strings.ToUpper(v)
	return releaseVersion.MatchString(v) && !timestampedSnapshot.MatchString(v) && !strings.Contains(upper, "SNAPSHOT") && upper != "LATEST" && upper != "RELEASE"
}

// ValidDependencyVersionChange reports whether a recorded change has the
// shape DependencyVersionChanges produces.
func ValidDependencyVersionChange(d DependencyVersionChange) bool {
	if d.Added {
		// Only an advised override adds an entry: a managed BOM import of
		// literal coordinates at a literal release (AdvisedOverrideChange).
		return cleanPath(d.Path) == nil && path.Base(d.Path) == "pom.xml" && overlayCoordinate.MatchString(d.GroupID) &&
			overlayCoordinate.MatchString(d.ArtifactID) && d.Managed && d.BOM && d.From == "" && ReleaseVersion(d.To) &&
			d.Property == "" && !d.Plugin
	}
	return cleanPath(d.Path) == nil && path.Base(d.Path) == "pom.xml" && coordinateText.MatchString(d.GroupID) &&
		coordinateText.MatchString(d.ArtifactID) && coordinateText.MatchString(d.From) && d.From != d.To && (!d.BOM || d.Managed) &&
		(d.To == "" || ReleaseVersion(d.To)) && (d.Property == "" || (d.To != "" && versionProperty(d.Property)) ||
		(d.To != "" && (d.BOM || d.Plugin) && platformProperty(d.Property))) &&
		(!d.Plugin || (!d.Managed && !d.BOM && d.Property != ""))
}

// VersionUpdatable reports whether a changed path may be a version update:
// a pom.xml that only the dependency key globs make harness. A path the
// manifest's own harnessGlobs name stays harness whatever its change.
func (v Verification) VersionUpdatable(file string) bool {
	return path.Base(file) == "pom.xml" && v.MatchesDependencies(file) && !v.matchesHarnessGlobs(file)
}

// DependencyVersionChanges returns the dependency version updates between
// the base and candidate contents of a modified pom.xml at file, sorted, and
// ok when the change is nothing else (an empty list for a whitespace or
// comment change). ok is false for any other change, or a file either side
// cannot read.
func DependencyVersionChanges(file string, base, candidate []byte) ([]DependencyVersionChange, bool) {
	if cleanPath(file) != nil || path.Base(file) != "pom.xml" {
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
	changes := []DependencyVersionChange{}
	var properties []propertyChange
	if !a.isProject() || a.name != b.name || !sameAttrs(a.attrs, b.attrs) || len(a.children) != len(b.children) {
		return nil, false
	}
	for i := range a.children {
		x, y := a.children[i], b.children[i]
		var section string
		switch {
		case x.element(a.name.Space, "dependencies"):
			section = "dependencies"
		case x.element(a.name.Space, "dependencyManagement"):
			section = "dependencyManagement"
		case x.element(a.name.Space, "properties"):
			changed, ok := compareProperties(x, y)
			if !ok {
				return nil, false
			}
			properties = append(properties, changed...)
			continue
		default:
			if !sameNode(x, y) {
				return nil, false
			}
			continue
		}
		if !compareSection(file, a.name.Space, section, x, y, &changes) {
			return nil, false
		}
	}
	if len(properties) > 0 && !propertyVersionChanges(file, a, b, properties, &changes) {
		return nil, false
	}
	if len(changes) > MaxDependencyVersionChanges {
		return nil, false
	}
	sortVersionChanges(changes)
	return changes, true
}

func sortVersionChanges(changes []DependencyVersionChange) {
	sort.SliceStable(changes, func(i, j int) bool {
		a, b := changes[i], changes[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Plugin != b.Plugin {
			return !a.Plugin
		}
		if a.Managed != b.Managed {
			return !a.Managed
		}
		if a.GroupID != b.GroupID {
			return a.GroupID < b.GroupID
		}
		return a.ArtifactID < b.ArtifactID
	})
}

// compareSection compares a project's dependencies (section
// "dependencies") or dependencyManagement element.
func compareSection(file, space, section string, a, b *pomNode, changes *[]DependencyVersionChange) bool {
	if !sameShell(a, b) {
		return false
	}
	for i := range a.children {
		x, y := a.children[i], b.children[i]
		switch {
		case section == "dependencyManagement" && x.element(space, "dependencies"):
			if !compareSection(file, space, "managed", x, y, changes) {
				return false
			}
		case section != "dependencyManagement" && x.element(space, "dependency"):
			if !compareDependency(file, space, section == "managed", x, y, changes) {
				return false
			}
		default:
			if !sameNode(x, y) {
				return false
			}
		}
	}
	return true
}

// compareDependency compares one dependency element.
func compareDependency(file, space string, managed bool, a, b *pomNode, changes *[]DependencyVersionChange) bool {
	if sameNode(a, b) {
		return true
	}
	if a.name != b.name || !sameAttrs(a.attrs, b.attrs) {
		return false
	}
	restA, versionA := splitVersion(space, a)
	restB, versionB := splitVersion(space, b)
	if len(versionA) != 1 || len(versionB) > 1 || len(restA) != len(restB) {
		return false
	}
	for i := range restA {
		if !sameNode(restA[i], restB[i]) {
			return false
		}
	}
	from, ok := leafText(versionA[0])
	if !ok || !coordinateText.MatchString(from) {
		return false
	}
	to := ""
	if len(versionB) == 1 {
		if to, ok = leafText(versionB[0]); !ok || versionA[0].name != versionB[0].name {
			return false
		}
		if to == from {
			return true
		}
		if !ReleaseVersion(to) {
			return false
		}
	}
	group, artifact, ok := coordinates(space, restA)
	if !ok {
		return false
	}
	bom, ok := importScope(space, managed, restA)
	if !ok {
		return false
	}
	*changes = append(*changes, DependencyVersionChange{Path: file, GroupID: group, ArtifactID: artifact, Managed: managed, BOM: bom, From: from, To: to})
	return len(*changes) <= MaxDependencyVersionChanges
}

// importScope reports whether a managed dependency is a bill-of-materials
// import: an import (Maven requires type pom with it) moves every version the
// BOM manages, so the reviewer is told. A scope that cannot be read in one
// piece is not a version update (ok false).
func importScope(space string, managed bool, children []*pomNode) (bom, ok bool) {
	if !managed {
		return false, true
	}
	for _, c := range children {
		if c.element(space, "scope") {
			scope, ok := leafText(c)
			if !ok {
				return false, false
			}
			bom = bom || scope == "import"
		}
	}
	return bom, true
}

// splitVersion separates a dependency's version elements from its other
// children.
func splitVersion(space string, n *pomNode) (rest, versions []*pomNode) {
	for _, c := range n.children {
		if c.element(space, "version") {
			versions = append(versions, c)
		} else {
			rest = append(rest, c)
		}
	}
	return rest, versions
}

// coordinates returns the groupId and artifactId leaves of a dependency.
func coordinates(space string, children []*pomNode) (group, artifact string, ok bool) {
	var groups, artifacts int
	for _, c := range children {
		switch {
		case c.element(space, "groupId"):
			groups++
			group, ok = leafText(c)
		case c.element(space, "artifactId"):
			artifacts++
			artifact, ok = leafText(c)
		default:
			continue
		}
		if !ok {
			return "", "", false
		}
	}
	if groups != 1 || artifacts != 1 || !coordinateText.MatchString(group) || !coordinateText.MatchString(artifact) {
		return "", "", false
	}
	return group, artifact, true
}

// pomNode is an element or a text node of a parsed POM. Comments and
// whitespace-only text are dropped; text is kept trimmed, as Maven reads
// values.
type pomNode struct {
	name     xml.Name // zero for text
	attrs    []xml.Attr
	children []*pomNode
	text     string
	// raw accumulates a text node's fragments until its element ends, so
	// many fragments are joined once (trimText).
	raw []string
	// fragments is how many text tokens (split by comments or CDATA)
	// made the text.
	fragments int
}

func (n *pomNode) isText() bool { return n.name.Local == "" }

func (n *pomNode) element(space, local string) bool {
	return !n.isText() && n.name.Space == space && n.name.Local == local
}

func (n *pomNode) isProject() bool { return n.element("", "project") }

// leafText is the trimmed text of an element without attributes or child
// elements.
func leafText(n *pomNode) (string, bool) {
	if n.isText() || len(n.attrs) != 0 || len(n.children) > 1 {
		return "", false
	}
	if len(n.children) == 0 {
		return "", true
	}
	// A value split by a comment or CDATA section is refused: the reported
	// value must be exactly what a reader sees in one piece.
	if !n.children[0].isText() || n.children[0].fragments != 1 {
		return "", false
	}
	return n.children[0].text, true
}

// sameShell compares two elements' names, attributes and child count.
func sameShell(a, b *pomNode) bool {
	return !a.isText() && a.name == b.name && sameAttrs(a.attrs, b.attrs) && len(a.children) == len(b.children)
}

func sameNode(a, b *pomNode) bool {
	if a.isText() || b.isText() {
		return a.isText() && b.isText() && a.text == b.text
	}
	if !sameShell(a, b) {
		return false
	}
	for i := range a.children {
		if !sameNode(a.children[i], b.children[i]) {
			return false
		}
	}
	return true
}

func sameAttrs(a, b []xml.Attr) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// parsePOM reads a POM strictly: UTF-8 only (encoding/xml refuses another
// declared encoding without a CharsetReader), no directive (so no DOCTYPE
// and no entity can be declared; strict mode refuses undeclared entities
// beyond the five predefined ones), no processing instruction other than a
// leading XML declaration, comments without "--", matching end elements, one
// root element, only literal whitespace outside it (no CDATA section or
// character reference, which RawToken would decode to whitespace), bounded
// depth and node count. Names are kept raw, prefix
// and local name as written (RawToken), because Maven reads POMs without
// namespace processing: <p:plugin> is not <plugin> to Maven, whatever p is
// bound to, so it is not to the comparison either. The project and its
// sections must be unprefixed.
func parsePOM(raw []byte) (*pomNode, error) {
	if len(raw) == 0 || len(raw) > maxPOMBytes || bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return nil, errNotVersionUpdate
	}
	d := xml.NewDecoder(bytes.NewReader(raw))
	d.Strict = true
	var root *pomNode
	stack := []*pomNode{}
	nodes := 0
	for first := true; ; first = false {
		start := d.InputOffset()
		token, err := d.RawToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errNotVersionUpdate
		}
		if nodes++; nodes > maxPOMNodes {
			return nil, errNotVersionUpdate
		}
		switch t := token.(type) {
		case xml.ProcInst:
			if !first || t.Target != "xml" || !utf8Declaration(string(t.Inst)) {
				return nil, errNotVersionUpdate
			}
		case xml.Directive:
			return nil, errNotVersionUpdate
		case xml.Comment:
			if bytes.Contains(t, []byte("--")) || bytes.HasSuffix(t, []byte("-")) {
				return nil, errNotVersionUpdate
			}
		case xml.CharData:
			if len(stack) == 0 {
				// Outside the root only literal whitespace is well-formed.
				// RawToken decodes a CDATA section or a character
				// reference there to text, so the raw span is checked:
				// <![CDATA[ ]]> or &#32; after </project> is refused, as
				// any XML parser refuses it.
				end := d.InputOffset()
				if start < 0 || end > int64(len(raw)) || start > end || xmlTrim(string(raw[start:end])) != "" {
					return nil, errNotVersionUpdate
				}
				continue
			}
			// Text is kept raw until the element ends, so text on both
			// sides of a dropped comment (or CDATA next to text) is one
			// value, as Maven reads it.
			parent := stack[len(stack)-1]
			if k := len(parent.children); k > 0 && parent.children[k-1].isText() {
				parent.children[k-1].raw = append(parent.children[k-1].raw, string(t))
			} else {
				parent.children = append(parent.children, &pomNode{raw: []string{string(t)}})
			}
		case xml.StartElement:
			if (len(stack) == 0 && root != nil) || len(stack) >= maxPOMDepth {
				return nil, errNotVersionUpdate
			}
			attrs := append([]xml.Attr{}, t.Attr...)
			sort.Slice(attrs, func(i, j int) bool {
				if attrs[i].Name.Space != attrs[j].Name.Space {
					return attrs[i].Name.Space < attrs[j].Name.Space
				}
				return attrs[i].Name.Local < attrs[j].Name.Local
			})
			for i, a := range attrs {
				if i > 0 && a.Name == attrs[i-1].Name {
					return nil, errNotVersionUpdate
				}
				// Maven keeps the text of an element with
				// xml:space="preserve" untrimmed, which the comparison
				// would hide: such a file is never a version update.
				if a.Name.Local == "space" && a.Name.Space == "xml" {
					return nil, errNotVersionUpdate
				}
			}
			n := &pomNode{name: t.Name, attrs: attrs}
			if len(stack) == 0 {
				root = n
			} else {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, n)
			}
			stack = append(stack, n)
		case xml.EndElement:
			// RawToken does not match end elements itself.
			if len(stack) == 0 || stack[len(stack)-1].name != t.Name {
				return nil, errNotVersionUpdate
			}
			trimText(stack[len(stack)-1])
			stack = stack[:len(stack)-1]
		}
	}
	if root == nil || len(stack) != 0 {
		return nil, errNotVersionUpdate
	}
	return root, nil
}

// trimText trims an ended element's text children and drops the ones that
// held only whitespace.
func trimText(n *pomNode) {
	kept := n.children[:0]
	for _, c := range n.children {
		if c.isText() {
			c.text, c.fragments, c.raw = xmlTrim(strings.Join(c.raw, "")), len(c.raw), nil
			if c.text == "" {
				continue
			}
		}
		kept = append(kept, c)
	}
	n.children = kept
}

// utf8Declaration reports whether an XML declaration's encoding, if any, is
// UTF-8.
func utf8Declaration(inst string) bool {
	i := strings.Index(inst, "encoding")
	if i < 0 {
		return true
	}
	rest := strings.TrimLeft(inst[i+len("encoding"):], " \t\r\n")
	if !strings.HasPrefix(rest, "=") {
		return false
	}
	rest = strings.TrimLeft(rest[1:], " \t\r\n")
	if rest == "" || (rest[0] != '"' && rest[0] != '\'') {
		return false
	}
	end := strings.IndexByte(rest[1:], rest[0])
	return end >= 0 && strings.EqualFold(rest[1:1+end], "UTF-8")
}
