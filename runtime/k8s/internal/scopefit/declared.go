package scopefit

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

// Declared-module conformance (issue #1353). An issue that explicitly
// declares one module (a conventional title scope, a "Module:" line or the
// issue form's module field, all naming the same module) asks for a change
// in that module. Verification refuses a candidate that changes only other
// modules (project.ModuleMismatch), and its one repair is told the declared
// module. Both read the declaration here, from the issue text alone, so they
// always name the same module; verification then confirms the name against
// the repository tree (ModuleDirectories) before it judges anything.
//
// Unlike admission's declarations, a declared name need not be known to a
// manifest: a manifest's publication scope often lists only some modules,
// and the declared one may be outside it. The name is bounded to a clean
// relative path in a conservative character set, so naming it in a fixed
// repair note adds no markup and no line.

// moduleName is a name a declaration may give a module: one to four clean
// path segments of letters, digits, ".", "_" and "-".
var moduleName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}(?:/[A-Za-z0-9][A-Za-z0-9._-]{0,99}){0,3}$`)

// Declaration is the single module an issue explicitly declares
// (DeclaredModule).
type Declaration struct {
	// Module is the declared module name (ValidModuleName).
	Module string
	// TitleScope are the other names of the title's conventional scope,
	// when the body declares the module: often a category ("fix(security)")
	// rather than a module. A caller that can see the repository tree treats
	// the declaration as ambiguous when one of them is a module too.
	TitleScope []string
	// FromTitle reports a declaration by the title's conventional scope
	// alone (no body declaration): it names a module only as a module root
	// itself (ModuleDirectories).
	FromTitle bool
}

// DeclaredModule returns the single module an issue explicitly declares,
// and whether there is exactly one. The body's explicit declarations (each
// "Module:"/"Modules:" line and the first line of the issue form's module
// field; never a fenced line, an excluded section or a negated line)
// contribute the names of their leading lists, and together they must name
// exactly one module. Without any body declaration the title's
// conventional scope ("feat(ui-super-heroes): ...") must name exactly one;
// a body declaration with no plain name ("Modules: (ui, api)") is no
// declaration, and the title then names none either.
// A leading list stops at anything but a plain name ("ui-super-heroes (the
// UI)" names one module); several names, or different names in different
// body declarations, are no single declaration, nor is an issue body longer
// than the estimate reads.
func DeclaredModule(title, body string) (Declaration, bool) {
	if len(body) > maxBodyBytes {
		return Declaration{}, false
	}
	var inBody, inTitle []string
	bodyDeclared := false
	scanDeclarations(title, body, func(text string, titleScope bool) {
		if !titleScope {
			bodyDeclared = true
		}
		for _, name := range plainList(text) {
			if titleScope {
				addName(&inTitle, name)
			} else {
				addName(&inBody, name)
			}
		}
	}, func(string, bool) {})
	switch {
	case len(inBody) == 1:
		return Declaration{Module: inBody[0], TitleScope: slices.DeleteFunc(inTitle, func(n string) bool { return n == inBody[0] })}, true
	// A body declaration that names no plain module ("Modules: (ui, api)")
	// is unreadable, not absent: the title never stands in for it.
	case !bodyDeclared && len(inTitle) == 1:
		return Declaration{Module: inTitle[0], FromTitle: true}, true
	}
	return Declaration{}, false
}

// plainList is the leading list of plain module names of a declaration:
// tokens up to the first one that is neither a separator nor a plain name,
// or up to and including one ending in ".", ";" or ":".
func plainList(text string) []string {
	var list []string
	for _, loc := range listToken.FindAllStringIndex(text, -1) {
		raw := text[loc[0]:loc[1]]
		if listSeparator(raw) {
			continue
		}
		// A list ends after a token that ends in ".", ";" or ":", inside or
		// outside its quotes ("`a`." and "`a.`").
		trimmed := strings.TrimRight(raw, ".;:")
		token := strings.Trim(trimmed, "`*_'\"")
		end := strings.TrimRight(token, ".;:")
		stop := trimmed != raw || end != token
		end = strings.TrimSuffix(end, "/")
		if !ValidModuleName(end) {
			return list
		}
		addName(&list, end)
		if stop {
			return list
		}
	}
	return list
}

// ValidModuleName reports whether name is a module name a declaration may
// give (DeclaredModule): a clean relative path of one to four segments in a
// conservative character set.
func ValidModuleName(name string) bool {
	return moduleName.MatchString(name) && project.CleanPath(name) == nil
}

// buildFiles mark a module root: a directory below the repository root
// that holds its own Maven, Gradle, npm, Go, Python or Cargo build file.
// The list is init-manifest's MODULE_BUILD_FILES plus setup.cfg (a
// setuptools build file of its own); init-manifest also counts the root
// pom's <module> entries and Gradle settings includes as modules, which a
// build file of their own need not mark here.
var buildFiles = []string{"pom.xml", "build.gradle", "build.gradle.kts", "package.json", "go.mod", "pyproject.toml",
	"setup.py", "setup.cfg", "Cargo.toml"}

// assetRoot reports whether dir sits under a conventional asset source
// root of a JVM module ("src/main/webui", Quinoa, or
// "src/main/resources"): a build file there ("src/main/webui/package.json")
// is the module's asset tooling, so for a title-only declaration it marks
// no module root of its own.
func assetRoot(dir string) bool {
	parts := strings.Split(dir, "/")
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] == "src" && parts[i+1] == "main" && (parts[i+2] == "webui" || parts[i+2] == "resources") {
			return true
		}
	}
	return false
}

// moduleRoots are the directories of a repository tree, given by its file
// paths, that hold a build file of their own; the repository root is never
// one. For a title-only declaration a build file under an asset source
// root (assetRoot) marks none.
func moduleRoots(files []string, titleOnly bool) map[string]bool {
	roots := map[string]bool{}
	for _, f := range files {
		dir, base := path.Split(f)
		if dir = strings.TrimSuffix(dir, "/"); dir == "" || !slices.Contains(buildFiles, base) {
			continue
		}
		if titleOnly && assetRoot(dir) {
			continue
		}
		roots[dir] = true
	}
	return roots
}

// ModuleDirectories returns the module roots (directories below the
// repository root that hold their own build file) a declaration names in a
// repository tree, given by its file paths:
//   - the directory at exactly the declared path, when it is a module root;
//   - for a body declaration, otherwise the nearest module root above that
//     directory ("rest-villains/src/main/resources" is anchored at
//     "rest-villains");
//   - a deeper module root whose path ends with the declared path (a
//     nested module named by its last segments);
//   - for a body declaration whose declared path is a directory no module
//     root anchors, that directory itself: a plain "config/" beside a
//     nested "services/config" module both answer to "Module: config", so
//     a change inside the exact directory counts as inside and the suffix
//     match never lets the nested root win alone.
//
// A title scope alone names a module only as a module root itself: a scope
// such as "config", "api", "cli" or "ui" usually names a plain directory or
// a category, never a module, so a title scope whose name is an existing
// directory that holds no build file names no module (the nested root of
// the same last segment does not stand in for it), and a build file under
// an asset source root (assetRoot) marks no module for it. A declaration
// whose directory lies in no module root below the repository root (a
// single-module repository) names no module, and nothing is judged.
func ModuleDirectories(d Declaration, files []string) []string {
	if !ValidModuleName(d.Module) {
		return nil
	}
	roots := moduleRoots(files, d.FromTitle)
	var dirs []string
	anchored := false
	if namesDirectory(d.Module, files) {
		for dir := d.Module; dir != "." && dir != ""; dir = path.Dir(dir) {
			if roots[dir] {
				addName(&dirs, dir)
				anchored = true
				break
			}
			if d.FromTitle {
				break
			}
		}
	}
	if !anchored && existingDirectory(d.Module, files) {
		// The declared path is a plain directory of the tree. For a title
		// scope it names no module at all; for a body declaration it is a
		// directory the change may live in.
		if d.FromTitle {
			return nil
		}
		addName(&dirs, d.Module)
	}
	suffix := "/" + d.Module
	for dir := range roots {
		if strings.HasSuffix(dir, suffix) {
			addName(&dirs, dir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// existingDirectory reports whether name is a directory of a repository
// tree, given by its file paths.
func existingDirectory(name string, files []string) bool {
	for _, f := range files {
		if strings.HasPrefix(f, name+"/") {
			return true
		}
	}
	return false
}

// namesDirectory reports whether name is a directory of a repository tree,
// or the last segments of a module root's path (a nested module): what a
// title scope must not name for a body declaration to stay unambiguous.
func namesDirectory(name string, files []string) bool {
	if !ValidModuleName(name) {
		return false
	}
	if existingDirectory(name, files) {
		return true
	}
	for dir := range moduleRoots(files, false) {
		if strings.HasSuffix(dir, "/"+name) {
			return true
		}
	}
	return false
}

// ChangesOnlyOtherModules reports whether a candidate's changed paths miss
// every one of the declared module's directories (ModuleDirectories) and
// change code elsewhere: no changed path lies inside a module directory,
// and at least one is a file in some directory that is not a test (by
// directory or conventional file name, so "api/count_test.go" beside the
// code is a test, or by isTest: the manifest's verification test globs),
// documentation or repository automation path, nor an ancestor build file
// of the declared module (the parent or aggregator "services/pom.xml" of a
// nested "services/rest-narration" accompanies its change and names no
// other module).
// Tests and documentation accompany a change wherever they live, and a
// change of root files only (a build file, a README) names no module, so
// neither refuses.
func ChangesOnlyOtherModules(dirs, changed []string, isTest func(string) bool) bool {
	if len(dirs) == 0 {
		return false
	}
	elsewhere := false
	for _, p := range changed {
		for _, dir := range dirs {
			if strings.HasPrefix(p, dir+"/") {
				return false
			}
		}
		if strings.Contains(p, "/") && !testPath(p) && (isTest == nil || !isTest(p)) && !documentation(p) &&
			!strings.HasPrefix(p, ".github/") && !ancestorBuildFile(p, dirs) {
			elsewhere = true
		}
	}
	return elsewhere
}

// ancestorBuildFile reports whether p is a build file in an ancestor
// directory of one of the module directories: the parent or aggregator
// build file of a nested module ("services/pom.xml" for
// "services/rest-narration"), which accompanies a change to it.
func ancestorBuildFile(p string, dirs []string) bool {
	if !slices.Contains(buildFiles, path.Base(p)) {
		return false
	}
	parent := path.Dir(p)
	return slices.ContainsFunc(dirs, func(dir string) bool {
		return strings.HasPrefix(dir, parent+"/")
	})
}

// ModuleMismatch reports whether a candidate misses an issue's declared
// module (issue #1353): the declaration names a module root of the
// repository tree (ModuleDirectories over its file paths), no other name of
// the title's scope names a directory (the declaration would be
// ambiguous), and the candidate's changed paths change only other modules
// (ChangesOnlyOtherModules; isTest, when set, marks more test paths).
func ModuleMismatch(d Declaration, files, changed []string, isTest func(string) bool) bool {
	dirs := ModuleDirectories(d, files)
	if len(dirs) == 0 {
		return false
	}
	for _, other := range d.TitleScope {
		if namesDirectory(other, files) {
			return false
		}
	}
	return ChangesOnlyOtherModules(dirs, changed, isTest)
}
