package verification

import (
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// RecipeForManifest and PrepareBound use only the manifest they are given,
// never the one installed in this process (#982): a reload that clears it
// between a policy load and the plan changes nothing.
func TestPrepareBoundReadsOnlyTheGivenManifest(t *testing.T) {
	project.SetInstalled(nil)
	m := project.Manifest{Version: project.ManifestVersion, Repository: "example/heroes", BaseBranch: "main",
		Verification: &project.Verification{Command: []string{"mvn", "test"}, Result: project.Result{ExitCode: true}, Repeat: 1}}
	if RecipeForManifest(project.Homedir, project.Manifest{}) != LocaleRecipe || RecipeForManifest(project.Saferus, project.Manifest{}) != LifetimeRecipe ||
		RecipeForManifest(m.Repository, m) != repositorytests.Recipe || RecipeForManifest("example/other", m) != "" ||
		RecipeForManifest(m.Repository, project.Manifest{Repository: m.Repository}) != "" {
		t.Fatal("recipe for manifest")
	}
	if RecipeForRepository(m.Repository) != "" {
		t.Fatal("fixture: a manifest is installed")
	}
	source := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{
		{Path: "src/Hero.java", Mode: 0644, Data: []byte("class Hero {}\n")}}}
	result := source
	result.Files = []workspacebundle.File{{Path: "src/Hero.java", Mode: 0644, Data: []byte("class Hero { int x; }\n")}}
	d, err := candidate.Build(source, result)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := candidate.Encode(d)
	if _, err := PrepareBound(m.Repository, m, "", source, raw); err != nil {
		t.Fatal("bound manifest refused with nothing installed", err)
	}
	// Prepare, which reads the installed manifest, refuses the same input.
	if _, err := Prepare(m.Repository, repositorytests.Recipe, "", source, raw); err == nil {
		t.Fatal("Prepare accepted a recipe no installed manifest selects")
	}
	if _, err := PrepareBound("example/other", m, "", source, raw); err == nil {
		t.Fatal("another repository's manifest accepted")
	}
}
