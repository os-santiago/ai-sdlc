package project

import (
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
//     name is a plain property name that says it holds a version
//     (versionProperty: foo.version, fooVersion; no Maven built-in or
//     reserved prefix such as project., env., settings., maven. or
//     surefire.), whose base value is coordinate text and whose new value is
//     a literal release (ReleaseVersion); the properties element keeps its
//     attributes and every other child;
//   - in both the base and the candidate POM the property is defined exactly
//     once, there, and every text or attribute that mentions the name at all
//     (so also "${project.properties(name)}") is exactly "${name}", the whole
//     value of the version leaf of a dependency at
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
//
// A property that a BOM import and the build plugins of the BOM's group read
// together is a platform version move instead (pomplatform.go, issue #1499).

// propertyChange is one changed project property.
type propertyChange struct{ name, from, to string }

var (
	// versionPropertyName is a property name a version update may change.
	versionPropertyName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	// versionPropertySuffix: the name must say it holds a version
	// (foo.version, foo-version, foo_version, fooVersion). Plugins also read
	// project properties by name, without any "${...}" in the POM (Surefire's
	// surefire.rerunFailingTestsCount, for example); no list of plugins can
	// enumerate those names, but a name that ends in "version" and whose
	// value is a release can only select a release of something.
	versionPropertySuffix = regexp.MustCompile(`(^|[._-])[Vv]ersion$|[a-z0-9]Version$`)
	// reservedPropertyPrefixes are the namespaces Maven fills itself or
	// plugins read as parameters (maven.compiler.release, for example), so
	// changing one could change the build rather than a dependency.
	reservedPropertyPrefixes = append(append([]string{}, builtinPropertyPrefixes...), pluginPropertyPrefixes...)
	// builtinPropertyPrefixes are the namespaces Maven and the JVM fill
	// themselves (project.version, maven.version, java.version): never
	// changed, not even by a platform version move (pomplatform.go).
	builtinPropertyPrefixes = []string{"project.", "pom.", "parent.", "env.", "settings.", "maven.", "java.", "user.", "os.", "line.", "file.", "path."}
	// pluginPropertyPrefixes are the namespaces plugins read as parameters.
	// A platform version move may change a name of these ending in
	// ".version" (quarkus.version), and nothing else of them.
	pluginPropertyPrefixes = []string{"surefire.", "failsafe.", "jacoco.", "sonar.", "quarkus.", "kotlin."}
	reservedPropertyNames  = map[string]bool{"basedir": true, "project": true, "pom": true, "settings": true, "env": true, "version": true, "groupId": true, "artifactId": true}
)

// versionProperty reports whether name is a property a version update may
// change.
func versionProperty(name string) bool {
	if !versionPropertyName.MatchString(name) || !versionPropertySuffix.MatchString(name) || reservedPropertyNames[name] {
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
		if x.isText() || y.isText() || x.name != y.name || x.name.Space != "" || !platformProperty(x.name.Local) {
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
	// A platform version move (pomplatform.go) is the whole change: one
	// property and nothing else, not even a literal version.
	if len(properties) == 1 && len(*changes) == 0 {
		if moved, ok := platformMove(file, a, b, properties[0]); ok {
			*changes = append(*changes, moved...)
			return true
		}
	}
	for _, p := range properties {
		// compareProperties also admits the names only a platform move may
		// change; any other update needs a plain version property.
		if !versionProperty(p.name) {
			return false
		}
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
			// As in the literal grammar: exactly one version child, and
			// exactly one groupId and artifactId (coordinates).
			rest, versions := splitVersion("", u.dependency)
			group, artifact, ok := coordinates("", rest)
			if !ok || len(versions) != 1 {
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
	uses, plugins, ok := propertyReads(root, name)
	return uses, ok && len(plugins) == 0
}

// propertyReads is propertyUses that also admits a read as the whole version
// leaf of a build plugin (pluginVersionLeafOf), returned apart: only a
// platform version move accepts those.
func propertyReads(root *pomNode, name string) ([]dependencyUse, []*pomNode, bool) {
	ref := "${" + name + "}"
	var uses []dependencyUse
	var plugins []*pomNode
	definitions := 0
	// Any mention of the name counts, not only "${name}": Maven also reads
	// a property through other expressions, such as
	// "${project.properties(name)}". Text and attribute values are already
	// decoded (character references), as Maven reads them.
	ok := walkPOM(root, nil, func(n *pomNode, chain []*pomNode) bool {
		if n.isText() {
			if !strings.Contains(n.text, name) {
				return true
			}
			dependency, managed, ok := versionLeafOf(chain)
			plugin, isPlugin := pluginVersionLeafOf(chain)
			version := chain[len(chain)-1]
			if (!ok && !isPlugin) || n.text != ref || n.fragments != 1 || len(version.attrs) != 0 || len(version.children) != 1 {
				return false
			}
			if isPlugin {
				plugins = append(plugins, plugin)
			} else {
				uses = append(uses, dependencyUse{dependency: dependency, managed: managed})
			}
			return true
		}
		for _, attr := range n.attrs {
			if strings.Contains(attr.Value, name) {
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
	return uses, plugins, ok && definitions == 1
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
// tree (the candidate tree): a module POM could inherit them, a parent POM's
// inherited build, pluginManagement or profiles are interpolated with the
// child's properties in Maven's effective model, and a filtered resource
// could read them. Changes without a property need nothing (true, without
// reading any file).
//
//   - Every pom.xml of the tree must be readable as XML the way the literal
//     grammar reads it (UTF-8 only); otherwise the update is refused. Text,
//     attributes and element names are read decoded (so a character
//     reference such as "${a&#46;version}" is seen as Maven sees it).
//   - The POM's parent chain must resolve inside the tree (pomAncestors);
//     a parent outside the tree, such as spring-boot-starter-parent, could
//     read the property in its pluginManagement and cannot be checked.
//     An in-tree ancestor must not mention the name at all, even when it
//     defines the property itself, because the child's value overrides it
//     in what the ancestor's inherited build reads.
//   - Any other POM that mentions the name (in any text, attribute or
//     element name other than its own definition) must define the property
//     in its own project/properties, which overrides an inherited value
//     (a sibling module with its own value).
//   - Any other file must not mention the name inside a "${...}" expression
//     or as "@name@", in its content or its path (fileNameFiltering
//     interpolates resource file names). This is a byte search, as resource filtering with the
//     default delimiters reads the file; it does not see custom filter
//     delimiters, a name split across lines or escapes, or character
//     references in a filtered XML resource. Resource directories are
//     normally harness globs (src/main/resources/application*, test
//     resources) in the manifest, so a candidate change there is refused
//     anyway.
func PropertyReferencesIsolated(file string, changes []DependencyVersionChange, tree []DependencyFile) bool {
	names := map[string]bool{}
	for _, c := range changes {
		if c.Property != "" {
			names[c.Property] = true
		}
	}
	if len(names) == 0 {
		return true
	}
	poms := map[string]*pomNode{}
	for _, f := range tree {
		if path.Base(f.Path) != "pom.xml" {
			continue
		}
		root, err := parsePOM(f.Data)
		if err != nil || !root.isProject() {
			return false
		}
		poms[f.Path] = root
	}
	ancestors, ok := pomAncestors(file, poms)
	if !ok {
		return false
	}
	for name := range names {
		filtered := regexp.MustCompile(`\$\{[^}]*` + regexp.QuoteMeta(name) + `|@` + regexp.QuoteMeta(name) + `@`)
		for _, f := range tree {
			if f.Path == file {
				continue
			}
			if root, ok := poms[f.Path]; ok {
				mentioned, defined := pomMentions(root, name)
				if ancestors[f.Path] && (mentioned || defined) {
					return false
				}
				if mentioned && !defined {
					return false
				}
				continue
			}
			// fileNameFiltering also interpolates resource file names.
			if filtered.Match(f.Data) || filtered.MatchString(f.Path) {
				return false
			}
		}
	}
	return true
}

// maxPOMAncestors bounds a parent chain.
const maxPOMAncestors = 32

// pomAncestors returns the in-tree ancestors of the POM at file (its parent,
// the parent's parent, and so on), ok false when one cannot be resolved
// inside the tree the way Maven resolves it locally: a parent element
// without relativePath means "../pom.xml"; an empty relativePath means the
// repository; a relativePath naming a directory means its pom.xml. The POM
// found must carry the parent's groupId, artifactId and version (its own or
// inherited from its parent), otherwise Maven takes the parent from the
// repository. A chain that loops or is longer than maxPOMAncestors is
// refused too.
func pomAncestors(file string, poms map[string]*pomNode) (map[string]bool, bool) {
	ancestors := map[string]bool{}
	current := file
	for depth := 0; ; depth++ {
		root, ok := poms[current]
		if !ok || depth > maxPOMAncestors {
			return nil, false
		}
		ref, has, ok := pomParent(root)
		if !ok {
			return nil, false
		}
		if !has {
			return ancestors, true
		}
		if ref.relativePath == "" {
			return nil, false
		}
		next := path.Join(path.Dir(current), ref.relativePath)
		if path.Base(next) != "pom.xml" {
			next = path.Join(next, "pom.xml")
		}
		parent, ok := poms[next]
		if cleanPath(next) != nil || !ok || next == file || ancestors[next] {
			return nil, false
		}
		group, artifact, version, ok := pomCoordinates(parent)
		if !ok || group != ref.groupID || artifact != ref.artifactID || version != ref.version {
			return nil, false
		}
		ancestors[next] = true
		current = next
	}
}

// parentRef is a project's parent element.
type parentRef struct{ groupID, artifactID, version, relativePath string }

// pomParent reads a project's parent element: has false without one, ok
// false when it is not one parent of leaves with exactly one groupId,
// artifactId and version and at most one relativePath.
func pomParent(root *pomNode) (parentRef, bool, bool) {
	var parent *pomNode
	for _, c := range root.children {
		if c.element("", "parent") {
			if parent != nil {
				return parentRef{}, false, false
			}
			parent = c
		}
	}
	if parent == nil {
		return parentRef{}, false, true
	}
	ref := parentRef{relativePath: "../pom.xml"}
	counts := map[string]int{}
	for _, c := range parent.children {
		if c.isText() {
			return parentRef{}, true, false
		}
		value, ok := leafText(c)
		if !ok || c.name.Space != "" {
			return parentRef{}, true, false
		}
		counts[c.name.Local]++
		switch c.name.Local {
		case "groupId":
			ref.groupID = value
		case "artifactId":
			ref.artifactID = value
		case "version":
			ref.version = value
		case "relativePath":
			ref.relativePath = value
		}
	}
	if counts["groupId"] != 1 || counts["artifactId"] != 1 || counts["version"] != 1 || counts["relativePath"] > 1 {
		return parentRef{}, true, false
	}
	return ref, true, true
}

// pomCoordinates returns a project's groupId, artifactId and version, the
// groupId and version inherited from its parent element when absent.
func pomCoordinates(root *pomNode) (group, artifact, version string, ok bool) {
	counts := map[string]int{}
	for _, c := range root.children {
		if c.isText() || c.name.Space != "" {
			continue
		}
		switch c.name.Local {
		case "groupId", "artifactId", "version":
			value, ok := leafText(c)
			if !ok {
				return "", "", "", false
			}
			counts[c.name.Local]++
			switch c.name.Local {
			case "groupId":
				group = value
			case "artifactId":
				artifact = value
			case "version":
				version = value
			}
		}
	}
	if counts["groupId"] > 1 || counts["artifactId"] != 1 || counts["version"] > 1 {
		return "", "", "", false
	}
	if group == "" || version == "" {
		ref, has, ok := pomParent(root)
		if !ok || !has {
			return "", "", "", false
		}
		if group == "" {
			group = ref.groupID
		}
		if version == "" {
			version = ref.version
		}
	}
	return group, artifact, version, group != "" && version != ""
}

// pomMentions reports whether a POM mentions name in any text, attribute or
// element name other than a definition in its own project/properties
// (mentioned), and whether it has that definition (defined).
func pomMentions(root *pomNode, name string) (mentioned, defined bool) {
	walkPOM(root, nil, func(n *pomNode, chain []*pomNode) bool {
		if n.isText() {
			mentioned = mentioned || strings.Contains(n.text, name)
			return true
		}
		for _, attr := range n.attrs {
			mentioned = mentioned || strings.Contains(attr.Value, name)
		}
		if strings.Contains(n.name.Local, name) || strings.Contains(n.name.Space, name) {
			if n.name.Local == name && n.name.Space == "" && len(chain) == 2 && chain[1].element("", "properties") {
				defined = true
			} else {
				mentioned = true
			}
		}
		return true
	})
	return mentioned, defined
}
