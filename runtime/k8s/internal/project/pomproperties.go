package project

import (
	"bytes"
	"path"
	"regexp"
	"strings"
)

// A property version update is the standard Maven way to move a dependency
// to another release (and the one Dependabot and Renovate use): the
// dependency declares <version>${name}</version> and the candidate changes
// only the value of <name> in the project's <properties>. It is accepted as a
// dependency version update (issue #1073) when, besides the literal grammar
// of pomversions.go:
//
//   - every changed child of project/properties is an unprefixed leaf whose
//     name is a plain property name (versionProperty: no Maven built-in or
//     reserved prefix such as project., env., settings. or maven.), whose
//     base value is coordinate text and whose new value is a literal release
//     (ReleaseVersion); the properties element keeps its attributes and
//     every other child;
//   - in both the base and the candidate POM the property is defined exactly
//     once, there, and every occurrence of "${name}" (in any text or
//     attribute) is the whole value of the version leaf of a dependency at
//     project/dependencies/dependency or
//     project/dependencyManagement/dependencies/dependency, so a plugin, the
//     parent, a profile, another property, a repository or the build cannot
//     read it;
//   - the candidate references it from at least one such dependency.
//
// Each referencing dependency is recorded as a DependencyVersionChange from
// the property's base value to its new value, with Property set, so the
// overlay resolves exactly those coordinates and the reviewer sees them. A
// property is inherited by child modules and can be filtered into resources,
// so BuildTrees also requires PropertyReferencesIsolated over the whole
// candidate tree.

// propertyChange is one changed project property.
type propertyChange struct{ name, from, to string }

var (
	// versionPropertyName is a property name a version update may change.
	versionPropertyName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	// reservedPropertyPrefixes are the namespaces Maven fills itself or
	// plugins read as parameters (maven.compiler.release, for example), so
	// changing one could change the build rather than a dependency.
	reservedPropertyPrefixes = []string{"project.", "pom.", "parent.", "env.", "settings.", "maven.", "java.", "user.", "os.", "line.", "file.", "path."}
	reservedPropertyNames    = map[string]bool{"basedir": true, "project": true, "pom": true, "settings": true, "env": true, "version": true, "groupId": true, "artifactId": true}
)

// versionProperty reports whether name is a property a version update may
// change.
func versionProperty(name string) bool {
	if !versionPropertyName.MatchString(name) || reservedPropertyNames[name] {
		return false
	}
	for _, prefix := range reservedPropertyPrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

// compareProperties compares the project's properties elements and returns
// the changed properties, ok false for any other change.
func compareProperties(a, b *pomNode) ([]propertyChange, bool) {
	if !sameShell(a, b) {
		return nil, false
	}
	var changed []propertyChange
	for i := range a.children {
		x, y := a.children[i], b.children[i]
		if sameNode(x, y) {
			continue
		}
		if x.isText() || y.isText() || x.name != y.name || x.name.Space != "" || !versionProperty(x.name.Local) {
			return nil, false
		}
		from, ok := leafText(x)
		if !ok || !coordinateText.MatchString(from) {
			return nil, false
		}
		to, ok := leafText(y)
		if !ok || to == from || !ReleaseVersion(to) {
			return nil, false
		}
		changed = append(changed, propertyChange{name: x.name.Local, from: from, to: to})
	}
	return changed, true
}

// propertyVersionChanges checks where each changed property is defined and
// read in the base (a) and candidate (b) POMs and records a change for every
// dependency of the candidate that reads it. ok is false when a property is
// defined or read anywhere else.
func propertyVersionChanges(file string, a, b *pomNode, properties []propertyChange, changes *[]DependencyVersionChange) bool {
	for _, p := range properties {
		var users []dependencyUse
		for side, root := range []*pomNode{a, b} {
			found, ok := propertyUses(root, p.name)
			if !ok {
				return false
			}
			if side == 1 {
				users = found
			}
		}
		if len(users) == 0 {
			return false
		}
		for _, u := range users {
			rest, _ := splitVersion("", u.dependency)
			group, artifact, ok := coordinates("", rest)
			if !ok {
				return false
			}
			bom, ok := importScope("", u.managed, rest)
			if !ok {
				return false
			}
			*changes = append(*changes, DependencyVersionChange{Path: file, GroupID: group, ArtifactID: artifact, Managed: u.managed,
				BOM: bom, From: p.from, To: p.to, Property: p.name})
			if len(*changes) > MaxDependencyVersionChanges {
				return false
			}
		}
	}
	return true
}

// dependencyUse is a dependency whose version is "${property}".
type dependencyUse struct {
	dependency *pomNode
	managed    bool
}

// propertyUses returns the dependencies of a POM whose version leaf is
// exactly "${name}", and ok when the property is defined exactly once, in
// project/properties, and read nowhere else.
func propertyUses(root *pomNode, name string) ([]dependencyUse, bool) {
	ref := "${" + name + "}"
	var uses []dependencyUse
	definitions := 0
	ok := walkPOM(root, nil, func(n *pomNode, chain []*pomNode) bool {
		if n.isText() {
			if !strings.Contains(n.text, ref) {
				return true
			}
			dependency, managed, ok := versionLeafOf(chain)
			version := chain[len(chain)-1]
			if !ok || n.text != ref || n.fragments != 1 || len(version.attrs) != 0 || len(version.children) != 1 {
				return false
			}
			uses = append(uses, dependencyUse{dependency: dependency, managed: managed})
			return true
		}
		for _, attr := range n.attrs {
			if strings.Contains(attr.Value, ref) {
				return false
			}
		}
		if n.name.Local == name {
			if n.name.Space != "" || len(chain) != 2 || !chain[1].element("", "properties") {
				return false
			}
			definitions++
		}
		return true
	})
	return uses, ok && definitions == 1
}

// versionLeafOf returns the dependency whose version element ends chain (the
// ancestors of a text node, root first), when it is one of the project's
// dependencies or managed dependencies.
func versionLeafOf(chain []*pomNode) (dependency *pomNode, managed bool, ok bool) {
	names := func(want ...string) bool {
		if len(chain) != len(want) {
			return false
		}
		for i, w := range want {
			if !chain[i].element("", w) {
				return false
			}
		}
		return true
	}
	switch {
	case names("project", "dependencies", "dependency", "version"):
		return chain[2], false, true
	case names("project", "dependencyManagement", "dependencies", "dependency", "version"):
		return chain[3], true, true
	}
	return nil, false, false
}

// walkPOM visits n and its descendants in document order with their
// ancestors (root first) and stops, returning false, when visit does.
func walkPOM(n *pomNode, chain []*pomNode, visit func(n *pomNode, chain []*pomNode) bool) bool {
	if !visit(n, chain) {
		return false
	}
	if n.isText() {
		return true
	}
	inner := append(chain[:len(chain):len(chain)], n)
	for _, c := range n.children {
		if !walkPOM(c, inner, visit) {
			return false
		}
	}
	return true
}

// PropertyReferencesIsolated reports whether the properties that the
// recorded changes of the pom.xml at file move are read by no other file of
// tree (the candidate tree): a module POM could inherit them and a filtered
// resource could read them ("${name}" or "@name@"). Another pom.xml that
// mentions one is accepted only when it defines the property itself in its
// own project/properties, which overrides an inherited value. Changes
// without a property need nothing.
func PropertyReferencesIsolated(file string, changes []DependencyVersionChange, tree []DependencyFile) bool {
	names := map[string]bool{}
	for _, c := range changes {
		if c.Property != "" {
			names[c.Property] = true
		}
	}
	for name := range names {
		refs := [][]byte{[]byte("${" + name + "}"), []byte("@" + name + "@")}
		for _, f := range tree {
			if f.Path == file || (!bytes.Contains(f.Data, refs[0]) && !bytes.Contains(f.Data, refs[1])) {
				continue
			}
			if path.Base(f.Path) != "pom.xml" || !definesProperty(f.Data, name) {
				return false
			}
		}
	}
	return true
}

// definesProperty reports whether a POM defines name in its own
// project/properties.
func definesProperty(raw []byte, name string) bool {
	root, err := parsePOM(raw)
	if err != nil || !root.isProject() {
		return false
	}
	for _, section := range root.children {
		if !section.element("", "properties") {
			continue
		}
		for _, p := range section.children {
			if p.element("", name) {
				return true
			}
		}
	}
	return false
}
