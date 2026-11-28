package externalreview

import (
	"bytes"
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// ManifestScope adapts a reviewed project manifest to Scope. With a
// verification block, its harness globs and dependency files are the
// harness. A manifest without one (the built-in reference repositories) has
// neither, so DefaultHarness protects the common build, dependency, test
// and test-configuration files instead.
type ManifestScope struct{ Manifest project.Manifest }

func (m ManifestScope) Allows(path string) bool { return m.Manifest.Publication.Allows(path) }
func (m ManifestScope) Harness(path string) bool {
	if m.Manifest.Verification == nil {
		return DefaultHarness(path)
	}
	return m.Manifest.Verification.MatchesHarness(path)
}

// defaultHarnessNames are file name patterns (path.Match, on the last path
// element) that define how a project builds, resolves dependencies or runs
// and reports tests.
var defaultHarnessNames = []string{
	// JavaScript and TypeScript
	"package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml", "pnpm-workspace.yaml", ".npmrc", ".yarnrc", ".yarnrc.yml",
	"tsconfig*.json", "jest.config.*", "vitest.config.*", "vitest.workspace.*", "karma.conf.*", "playwright.config.*", "cypress.config.*", ".mocharc*",
	"babel.config.*", ".babelrc*", "webpack.config.*", "vite.config.*", "rollup.config.*", "eslint.config.*", ".eslintrc*",
	// JVM
	"pom.xml", "mvnw", "mvnw.cmd", "build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts", "gradle.properties", "gradlew", "gradlew.bat",
	// Go, Rust, Ruby, PHP
	"go.mod", "go.sum", "go.work", "go.work.sum", "Cargo.toml", "Cargo.lock", "Gemfile", "Gemfile.lock", "composer.json", "composer.lock",
	// Python
	"requirements*.txt", "constraints*.txt", "pyproject.toml", "setup.py", "setup.cfg", "Pipfile", "Pipfile.lock", "poetry.lock", "uv.lock",
	"tox.ini", "noxfile.py", "pytest.ini", "conftest.py",
	// Build and CI entry points
	"Makefile", "GNUmakefile", "CMakeLists.txt", "Dockerfile", "Containerfile", "docker-compose*.yml", "docker-compose*.yaml", "Jenkinsfile", ".gitlab-ci.yml",
	// Test files by name
	"*.test.*", "*.spec.*", "*_test.*", "test_*.py", "*Test.java", "*Tests.java", "*IT.java", "*Test.kt", "*Tests.kt",
}

// defaultHarnessDirs are directory names whose whole subtree is test code,
// test data or build tool configuration.
var defaultHarnessDirs = map[string]bool{"test": true, "tests": true, "__tests__": true, "spec": true, "testdata": true, "fixtures": true, "__mocks__": true, "e2e": true, ".mvn": true, "gradle": true}

// DefaultHarness reports whether path is in the default harness set used for
// a manifest without verification: any path with a directory component in
// defaultHarnessDirs, or whose file name matches defaultHarnessNames. A path
// that is not clean and relative counts as harness.
func DefaultHarness(p string) bool {
	if p == "" || path.IsAbs(p) || path.Clean(p) != p || strings.HasPrefix(p, "../") || p == ".." {
		return true
	}
	parts := strings.Split(p, "/")
	for _, dir := range parts[:len(parts)-1] {
		if defaultHarnessDirs[dir] {
			return true
		}
	}
	name := parts[len(parts)-1]
	for _, pattern := range defaultHarnessNames {
		if ok, _ := path.Match(pattern, name); ok {
			return true
		}
	}
	return false
}

// MaxDeltaFiles bounds the files one repaired delta may change.
const MaxDeltaFiles = 64

var (
	ErrOutsideScope = errors.New("external repair changes a file outside the publication scope")
	ErrHarness      = errors.New("external repair changes the test harness")
	ErrDelta        = errors.New("external repair delta refused")
)

// CheckDelta enforces, in code and independent of any prompt, the files a
// repaired candidate may change relative to the published head: every path
// must be one the publication allows (deny rules and repository automation
// such as .github/** win) and none may be part of the test harness or the
// dependency set. An empty or oversized delta is refused. It names only the
// class of the refusal, never the path.
func CheckDelta(s Scope, changed []string) error {
	if s == nil || len(changed) == 0 || len(changed) > MaxDeltaFiles {
		return ErrDelta
	}
	seen := map[string]bool{}
	for _, path := range changed {
		if seen[path] {
			return ErrDelta
		}
		seen[path] = true
		if !s.Allows(path) {
			return ErrOutsideScope
		}
		if s.Harness(path) {
			return ErrHarness
		}
	}
	return nil
}

// ChangedPaths lists the files whose content differs between two cumulative
// candidate deltas of the same original source: the paths a repaired
// candidate changes relative to the candidate it started from. A path one
// delta changes and the other leaves at its original content counts, as does
// a different mode, content or presence. The order is sorted.
func ChangedPaths(start, result candidate.Delta) ([]string, error) {
	if start.SourceSHA != result.SourceSHA || start.SourceTreeSHA256 != result.SourceTreeSHA256 {
		return nil, ErrDelta
	}
	type side struct {
		changed bool
		file    *workspacebundle.File
	}
	sides := map[string][2]side{}
	for i, d := range []candidate.Delta{start, result} {
		for _, c := range d.Changes {
			s := sides[c.Path]
			if s[i].changed {
				return nil, ErrDelta
			}
			s[i] = side{true, c.After}
			sides[c.Path] = s
		}
	}
	paths := []string{}
	for path, s := range sides {
		a, b := s[0], s[1]
		same := a.changed == b.changed
		if same && a.changed {
			switch {
			case a.file == nil || b.file == nil:
				same = a.file == nil && b.file == nil
			default:
				same = a.file.Mode == b.file.Mode && bytes.Equal(a.file.Data, b.file.Data)
			}
		}
		if !same {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths, nil
}
