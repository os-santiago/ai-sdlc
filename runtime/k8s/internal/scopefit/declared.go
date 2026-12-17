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
}

// DeclaredModule returns the single module an issue explicitly declares,
// and whether there is exactly one. The body's explicit declarations (each
// "Module:"/"Modules:" line and the first line of the issue form's module
// field; never a fenced line, an excluded section or a negated line)
// contribute the names of their leading lists, and together they must name
// exactly one module. Without any body declaration the title's
// conventional scope ("feat(ui-super-heroes): ...") must name exactly one.
// A leading list stops at anything but a plain name ("ui-super-heroes (the
// UI)" names one module); several names, or different names in different
// body declarations, are no single declaration, nor is an issue body longer
// than the estimate reads.
func DeclaredModule(title, body string) (Declaration, bool) {
	if len(body) > maxBodyBytes {
		return Declaration{}, false
	}
	var inBody, inTitle []string
	scanDeclarations(title, body, func(text string, titleScope bool) {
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
	case len(inBody) == 0 && len(inTitle) == 1:
		return Declaration{Module: inTitle[0]}, true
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
		switch strings.ToLower(raw) {
		case ",", "and", "y", "e", "/", "&", "+":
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

// buildFiles mark a module directory below the repository root.
var buildFiles = []string{"pom.xml", "build.gradle", "build.gradle.kts", "package.json", "go.mod", "pyproject.toml",
	"setup.py", "setup.cfg", "Cargo.toml"}

// ModuleDirectories returns the directories of a repository tree, given by
// its file paths, that a declared module names: the directory at exactly
// that path, or a deeper directory whose path ends with it and that holds a
// build file of its own (a nested Maven, Gradle, npm, Go, Python or Cargo
// module). A name that matches no directory is no module of the repository.
func ModuleDirectories(module string, files []string) []string {
	if !ValidModuleName(module) {
		return nil
	}
	var dirs []string
	suffix := "/" + module
	for _, f := range files {
		if strings.HasPrefix(f, module+"/") {
			addName(&dirs, module)
			continue
		}
		dir, base := path.Split(f)
		dir = strings.TrimSuffix(dir, "/")
		if strings.HasSuffix(dir, suffix) && slices.Contains(buildFiles, base) {
			addName(&dirs, dir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// ChangesOnlyOtherModules reports whether a candidate's changed paths miss
// every one of the declared module's directories (ModuleDirectories) and
// change code elsewhere: no changed path lies inside a module directory,
// and at least one is a file in some directory that is not a test,
// documentation or repository automation path. Tests and documentation
// accompany a change wherever they live, and a change of root files only
// (a build file, a README) names no module, so neither refuses.
func ChangesOnlyOtherModules(dirs, changed []string) bool {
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
		if strings.Contains(p, "/") && !testPath(p) && !documentation(p) && !strings.HasPrefix(p, ".github/") {
			elsewhere = true
		}
	}
	return elsewhere
}

// ModuleMismatch reports whether a candidate misses an issue's declared
// module (issue #1353): the declared module names a directory of the
// repository tree (ModuleDirectories over its file paths), no other name of
// the title's scope does (the declaration would be ambiguous), and the
// candidate's changed paths change only other modules
// (ChangesOnlyOtherModules).
func ModuleMismatch(d Declaration, files, changed []string) bool {
	dirs := ModuleDirectories(d.Module, files)
	if len(dirs) == 0 {
		return false
	}
	for _, other := range d.TitleScope {
		if len(ModuleDirectories(other, files)) > 0 {
			return false
		}
	}
	return ChangesOnlyOtherModules(dirs, changed)
}
