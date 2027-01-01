package project

import (
	"fmt"
	"regexp"
	"strings"
)

// Tekton declares which reviewed Tekton catalog pipelines run for a
// repository, and when: before generation (their bounded results become
// reviewed context for the generator), as generator tools (the generator may
// request them with a declared target), and after generation (a required CI
// check). It is optional and omitted when absent, so manifests without it keep
// their canonical form and digest. Pipelines and their tasks are installed by
// `./install.sh local --tekton-ci` (docs/architecture/tekton-task-integration.md).
type Tekton struct {
	// Modules are the Maven module directories a Maven pipeline may target,
	// each with its reviewed test services and Maven switches.
	Modules map[string]TektonModule `json:"modules,omitempty"`
	// NpmDirectories are the directories (with package-lock.json) an npm
	// pipeline may target.
	NpmDirectories []string           `json:"npmDirectories,omitempty"`
	Pre            []TektonInvocation `json:"pre,omitempty"`
	Tools          []TektonTool       `json:"tools,omitempty"`
	Post           []TektonInvocation `json:"post,omitempty"`
}

// TektonModule is one Maven module's reviewed test environment.
type TektonModule struct {
	Services  []string `json:"services"`
	MavenArgs []string `json:"mavenArgs,omitempty"`
	// Browser opts the module into browser UI tests: its Maven pipelines run
	// in their reviewed -browser variants (ai-sdlc-maven-build-test-browser,
	// ai-sdlc-maven-dependencies-browser), whose maven step uses a pinned
	// Playwright Java image with Chromium. MavenArgs then select the UI tests
	// too. Omitted when false, so existing manifests keep their digest.
	Browser bool `json:"browser,omitempty"`
}

// TektonInvocation runs one pipeline for one declared target. Pipelines that
// write a shared cache (maven-dependencies) are operator steps
// (tools/tekton_ci_run.py) and cannot appear in a manifest stage. Check names the
// required check a post-generation run reports; it must be one of the merge
// section's required contexts.
type TektonInvocation struct {
	Pipeline string `json:"pipeline"`
	Target   string `json:"target"`
	Check    string `json:"check,omitempty"`
}

// TektonTool exposes one pipeline to the generator under a tool name. The
// generator chooses only a declared target and, for npm, validated package
// specifications; every other input comes from this manifest.
type TektonTool struct {
	Name     string `json:"name"`
	Pipeline string `json:"pipeline"`
}

// Tekton catalog pipelines and their target kinds.
const (
	TektonMavenBuildTest    = "maven-build-test"
	TektonMavenDependencies = "maven-dependencies"
	TektonNpmLockUpdate     = "npm-lock-update"
)

// Bounds of the Tekton section.
const (
	MaxTektonModules     = 16
	MaxTektonDirectories = 16
	MaxTektonInvocations = 8
	MaxTektonTools       = 4
	MaxTektonMavenArgs   = 16
)

var (
	// TektonServices are the sidecar services the catalog's Maven tasks provide.
	TektonServices = map[string]bool{"postgres": true, "mongodb": true}
	tektonPath     = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$`)
	tektonToolName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	// TektonMavenArg admits simple switches such as -Dtest=!UIResourceTests,!*IT.
	TektonMavenArg = regexp.MustCompile(`^-[A-Za-z][A-Za-z0-9_.:=,!*/@+-]{0,199}$`)
)

// TektonTargetPath reports whether value is a relative directory without dot
// segments (or "." when root is allowed).
func TektonTargetPath(value string, root bool) bool {
	if value == "." {
		return root
	}
	if !tektonPath.MatchString(value) {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// TektonMavenArgs reports whether args are reviewed switches that change
// neither settings, POM, offline mode nor the local repository.
func TektonMavenArgs(args []string) bool {
	if len(args) > MaxTektonMavenArgs {
		return false
	}
	for _, arg := range args {
		if !TektonMavenArg.MatchString(arg) {
			return false
		}
		for _, prefix := range []string{"-s", "-gs", "-f", "-o", "-Dmaven.repo.local", "--settings", "--file", "--offline"} {
			if strings.HasPrefix(arg, prefix) {
				return false
			}
		}
	}
	return true
}

// TektonServiceList reports whether services is a non-empty, duplicate-free
// list of catalog services, or exactly ["none"].
func TektonServiceList(services []string) bool {
	if len(services) == 1 && services[0] == "none" {
		return true
	}
	seen := map[string]bool{}
	for _, service := range services {
		if !TektonServices[service] || seen[service] {
			return false
		}
		seen[service] = true
	}
	return len(services) > 0
}

// TargetKind is the target a pipeline accepts: a Maven module or an npm directory.
func TektonTargetKind(pipeline string) string {
	switch pipeline {
	case TektonMavenBuildTest, TektonMavenDependencies:
		return "module"
	case TektonNpmLockUpdate:
		return "npm"
	}
	return ""
}

func (t Tekton) validate(m Manifest) error {
	switch {
	case len(t.Modules) > MaxTektonModules:
		return sizeErr("tekton.modules", len(t.Modules), 0, MaxTektonModules)
	case len(t.NpmDirectories) > MaxTektonDirectories:
		return sizeErr("tekton.npmDirectories", len(t.NpmDirectories), 0, MaxTektonDirectories)
	case len(t.Pre) > MaxTektonInvocations:
		return sizeErr("tekton.pre", len(t.Pre), 0, MaxTektonInvocations)
	case len(t.Post) > MaxTektonInvocations:
		return sizeErr("tekton.post", len(t.Post), 0, MaxTektonInvocations)
	case len(t.Tools) > MaxTektonTools:
		return sizeErr("tekton.tools", len(t.Tools), 0, MaxTektonTools)
	case len(t.Pre)+len(t.Post)+len(t.Tools) == 0:
		return invalid("tekton", "declares no pre, post or tools entry")
	}
	for _, name := range sortedKeys(t.Modules) {
		module := t.Modules[name]
		if !TektonTargetPath(name, true) {
			return invalid("tekton.modules", "has a key that is not a relative directory without dot segments (or .)")
		}
		// A valid key is a reviewed directory name in a safe character set;
		// keyField bounds its length.
		field := keyField("tekton.modules", name)
		if !TektonServiceList(module.Services) {
			return invalid(field+".services", "must be distinct catalog services (postgres, mongodb) or exactly [none]")
		}
		if !TektonMavenArgs(module.MavenArgs) {
			return invalid(field+".mavenArgs", "must be at most %d simple switches that change neither settings, POM, offline mode nor the local repository", MaxTektonMavenArgs)
		}
	}
	directories := map[string]bool{}
	for i, directory := range t.NpmDirectories {
		field := fmt.Sprintf("tekton.npmDirectories[%d]", i)
		if !TektonTargetPath(directory, false) {
			return invalid(field, "is not a relative directory without dot segments")
		}
		if directories[directory] {
			return invalid(field, "repeats an earlier directory")
		}
		directories[directory] = true
	}
	target := func(pipeline, value string) bool {
		switch TektonTargetKind(pipeline) {
		case "module":
			_, ok := t.Modules[value]
			return ok
		case "npm":
			return directories[value]
		}
		return false
	}
	for i, run := range t.Pre {
		// Filling the shared Maven cache (maven-dependencies) is an operator
		// step: admission admits it only for cluster administrators, so no
		// manifest stage may request it.
		if err := invocationProblem(fmt.Sprintf("tekton.pre[%d]", i), run, target); err != nil {
			return err
		}
		if run.Check != "" {
			return invalid(fmt.Sprintf("tekton.pre[%d].check", i), "must be empty before generation")
		}
	}
	checks := map[string]bool{}
	for _, required := range m.Merge.Required {
		checks[required.Context] = true
	}
	for i, run := range t.Post {
		// After generation the pipeline tests the candidate head: never the
		// cache-writing dependencies pipeline.
		if err := invocationProblem(fmt.Sprintf("tekton.post[%d]", i), run, target); err != nil {
			return err
		}
		if !checks[run.Check] {
			return invalid(fmt.Sprintf("tekton.post[%d].check", i), "must be one of merge.required's contexts")
		}
	}
	names := map[string]bool{}
	for i, tool := range t.Tools {
		field := fmt.Sprintf("tekton.tools[%d]", i)
		switch {
		case !tektonToolName.MatchString(tool.Name):
			return invalid(field+".name", "must match [a-z][a-z0-9_]{0,31}")
		case names[tool.Name]:
			return invalid(field+".name", "repeats an earlier tool")
		case tool.Pipeline == TektonMavenDependencies || TektonTargetKind(tool.Pipeline) == "":
			return invalid(field+".pipeline", "must be %s or %s", TektonMavenBuildTest, TektonNpmLockUpdate)
		case TektonTargetKind(tool.Pipeline) == "module" && len(t.Modules) == 0:
			return invalid(field+".pipeline", "targets a Maven module, but tekton.modules is empty")
		case TektonTargetKind(tool.Pipeline) == "npm" && len(directories) == 0:
			return invalid(field+".pipeline", "targets an npm directory, but tekton.npmDirectories is empty")
		}
		names[tool.Name] = true
	}
	return nil
}

// invocationProblem refuses a pre or post run of the cache-writing
// dependencies pipeline, of an unknown pipeline or for an undeclared target.
func invocationProblem(field string, run TektonInvocation, target func(pipeline, value string) bool) error {
	if run.Pipeline == TektonMavenDependencies || TektonTargetKind(run.Pipeline) == "" {
		return invalid(field+".pipeline", "must be %s or %s (%s is an operator step)", TektonMavenBuildTest, TektonNpmLockUpdate, TektonMavenDependencies)
	}
	if !target(run.Pipeline, run.Target) {
		if TektonTargetKind(run.Pipeline) == "npm" {
			return invalid(field+".target", "is not a declared tekton.npmDirectories entry")
		}
		return invalid(field+".target", "is not a declared tekton.modules key")
	}
	return nil
}
