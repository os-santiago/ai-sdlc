package project

import (
	"regexp"
	"strings"
)

// A platform version move (issue #1499) upgrades a platform such as Quarkus
// the way its projects declare it: one property holds the platform release,
// and both the platform BOM import and the platform's build plugin read it,
//
//	<quarkus.version>3.32.1</quarkus.version>
//	<dependency><groupId>io.quarkus.platform</groupId><artifactId>quarkus-bom</artifactId>
//	  <version>${quarkus.version}</version><type>pom</type><scope>import</scope></dependency>
//	<plugin><groupId>${quarkus.platform.group-id}</groupId><artifactId>quarkus-maven-plugin</artifactId>
//	  <version>${quarkus.version}</version></plugin>
//
// Moving the BOM alone does not build (the old plugin cannot read the new
// platform's model), so the two move together. A candidate is a platform
// version move when, besides the literal grammar of pomversions.go:
//
//   - exactly one property changes, from coordinate text to a literal release
//     (ReleaseVersion), and nothing else in the POM changes, not even a
//     literal dependency version;
//   - its name is a plain version property (versionProperty), or ends in
//     ".version" in a namespace plugins read as parameters
//     (pluginPropertyPrefixes: quarkus.version, kotlin.version). Maven's and
//     the JVM's own namespaces (project., maven., java., ...) and the
//     reserved names stay refused;
//   - in both the base and the candidate POM the property is defined exactly
//     once, in project/properties, and every mention of its name is exactly
//     "${name}", the whole version leaf of either
//     (a) a dependency of project/dependencyManagement/dependencies with one
//     scope "import" and one type "pom" (a BOM import), at least one, or
//     (b) a plugin of project/build/plugins or
//     project/build/pluginManagement/plugins, at least one (a property only
//     BOM imports read is a plain property version update, pomproperties.go,
//     which keeps refusing the plugin namespaces);
//   - every such BOM and plugin has one groupId and one artifactId, each
//     literal or "${p}" for a property p defined exactly once, in
//     project/properties, with a literal value (not a built-in or reserved
//     name, and not the moved property), and all of them share the BOMs'
//     groupId. A plugin without a groupId (org.apache.maven.plugins) or of
//     another group, a dependency of project/dependencies, a profile, another
//     property or any other reader refuses it.
//
// Why relaxing the reserved prefix is safe for this shape only: those
// namespaces are reserved because a plugin may read a project property by
// name, without any "${...}" in the POM, as a parameter or (Quarkus) as build
// configuration. A name that ends in ".version", whose value is a release and
// that the POM reads only as the version of the platform's own BOM and
// plugins, can only select a release of that platform, which is exactly what
// the reviewer is shown. PropertyReferencesIsolated still requires that no
// other file of the tree reads the name.
//
// Each BOM is recorded as a managed BOM change and each plugin as a Plugin
// change, all with Property set, so the reviewer sees the plugin move too and
// the overlay resolves the candidate's dependencies under the new BOM
// (OverlayNeedsPOM, PlatformDependencies).

var (
	// propertyReference is a whole "${name}" value.
	propertyReference = regexp.MustCompile(`^\$\{([A-Za-z0-9_][A-Za-z0-9_.-]{0,127})\}$`)
)

// platformProperty reports whether name is a property a platform version
// move may change: a version property, or a ".version" name in a plugin
// parameter namespace.
func platformProperty(name string) bool {
	if versionProperty(name) {
		return true
	}
	if !versionPropertyName.MatchString(name) || !strings.HasSuffix(name, ".version") || reservedPropertyNames[name] {
		return false
	}
	for _, prefix := range builtinPropertyPrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	for _, prefix := range pluginPropertyPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// platformMove returns the changes of a platform version move of property p
// between the base (a) and candidate (b) POMs, ok false when the change does
// not have that shape. The caller has checked that p is the only change.
func platformMove(file string, a, b *pomNode, p propertyChange) ([]DependencyVersionChange, bool) {
	if !platformProperty(p.name) {
		return nil, false
	}
	var moved []DependencyVersionChange
	for side, root := range []*pomNode{a, b} {
		changes, ok := platformReaders(file, root, p)
		if !ok {
			return nil, false
		}
		if side == 1 {
			moved = changes
		}
	}
	return moved, len(moved) <= MaxDependencyVersionChanges
}

// platformReaders records every reader of p in one POM, ok false unless
// they are BOM imports and plugins of the BOMs' group only.
func platformReaders(file string, root *pomNode, p propertyChange) ([]DependencyVersionChange, bool) {
	uses, plugins, ok := propertyReads(root, p.name)
	if !ok || len(uses) == 0 || len(plugins) == 0 {
		return nil, false
	}
	var changes []DependencyVersionChange
	group := ""
	for _, u := range uses {
		rest, versions := splitVersion("", u.dependency)
		if !u.managed || len(versions) != 1 || leafValues(rest, "scope") != "import" || leafValues(rest, "type") != "pom" {
			return nil, false
		}
		g, artifact, ok := platformCoordinates(root, rest, p.name)
		if !ok || (group != "" && g != group) {
			return nil, false
		}
		group = g
		changes = append(changes, DependencyVersionChange{Path: file, GroupID: g, ArtifactID: artifact, Managed: true, BOM: true,
			From: p.from, To: p.to, Property: p.name})
	}
	for _, plugin := range plugins {
		rest, versions := splitVersion("", plugin)
		g, artifact, ok := platformCoordinates(root, rest, p.name)
		if len(versions) != 1 || !ok || g != group {
			return nil, false
		}
		changes = append(changes, DependencyVersionChange{Path: file, GroupID: g, ArtifactID: artifact, Plugin: true,
			From: p.from, To: p.to, Property: p.name})
	}
	return changes, len(changes) <= MaxDependencyVersionChanges
}

// leafValues returns the value of the only child leaf named local, or ""
// when there is none, more than one, or it is not a leaf.
func leafValues(children []*pomNode, local string) string {
	value, count := "", 0
	for _, c := range children {
		if c.element("", local) {
			count++
			v, ok := leafText(c)
			if !ok {
				return ""
			}
			value = v
		}
	}
	if count != 1 {
		return ""
	}
	return value
}

// platformCoordinates returns the literal groupId and artifactId of a BOM
// import or plugin, each literal or a reference to a once-defined literal
// property (platformValue).
func platformCoordinates(root *pomNode, children []*pomNode, moved string) (group, artifact string, ok bool) {
	group, artifact, ok = coordinates("", children)
	if !ok {
		return "", "", false
	}
	if group, ok = platformValue(root, group, moved); !ok {
		return "", "", false
	}
	if artifact, ok = platformValue(root, artifact, moved); !ok {
		return "", "", false
	}
	return group, artifact, true
}

// platformValue resolves a coordinate: a literal (overlayCoordinate) as it
// is, or "${p}" when p is not moved, not built-in or reserved, and defined
// exactly once in the whole POM (so no profile overrides it), in
// project/properties, with a literal value.
func platformValue(root *pomNode, value, moved string) (string, bool) {
	if overlayCoordinate.MatchString(value) {
		return value, true
	}
	m := propertyReference.FindStringSubmatch(value)
	if m == nil || m[1] == moved || reservedPropertyNames[m[1]] {
		return "", false
	}
	for _, prefix := range builtinPropertyPrefixes {
		if strings.HasPrefix(m[1], prefix) {
			return "", false
		}
	}
	var definition *pomNode
	count := 0
	walkPOM(root, nil, func(n *pomNode, chain []*pomNode) bool {
		if !n.isText() && n.name.Local == m[1] {
			count++
			if n.name.Space == "" && len(chain) == 2 && chain[1].element("", "properties") {
				definition = n
			}
		}
		return true
	})
	if count != 1 || definition == nil {
		return "", false
	}
	resolved, ok := leafText(definition)
	return resolved, ok && overlayCoordinate.MatchString(resolved)
}

// pluginVersionLeafOf returns the plugin whose version element ends chain
// (the ancestors of a text node, root first), when it is a build plugin or a
// managed build plugin of the project (not of a profile).
func pluginVersionLeafOf(chain []*pomNode) (*pomNode, bool) {
	switch {
	case chainIs(chain, "project", "build", "plugins", "plugin", "version"):
		return chain[3], true
	case chainIs(chain, "project", "build", "pluginManagement", "plugins", "plugin", "version"):
		return chain[4], true
	}
	return nil, false
}

// chainIs reports whether chain is exactly the unprefixed elements want.
func chainIs(chain []*pomNode, want ...string) bool {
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

// OverlayNeedsPOM reports whether a pom.xml's accepted version changes move
// a BOM import or a platform plugin. Their new releases change versions no
// coordinate names (everything the BOM manages and the Quarkus deployment
// artifacts), so the overlay also resolves the candidate POM's dependency
// list (PlatformDependencies) under the new BOM, from coordinates only
// (docs/operations/dependency-cache.md#candidate-overlays).
func OverlayNeedsPOM(changes []DependencyVersionChange) bool {
	for _, c := range changes {
		if (c.BOM || c.Plugin) && c.To != "" {
			return true
		}
	}
	return false
}
