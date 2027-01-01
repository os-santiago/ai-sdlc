package project

import (
	"os"
	"path/filepath"
	"testing"
)

// The proposals of `./install.sh init-manifest` (tools/install_init_manifest.py,
// epic #1113 Q5) for its fixture repositories must be manifests this
// validator accepts as written: the generator's golden outputs are parsed
// here, strictly, and keep the merge floor and the offline network.
func TestInitManifestGoldenProposalsParse(t *testing.T) {
	paths, err := filepath.Glob("testdata/initmanifest/*.project.json")
	if err != nil || len(paths) < 10 {
		t.Fatalf("golden proposals missing: %v %v", paths, err)
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			m, err := ParseManifest(raw)
			if err != nil {
				t.Fatalf("proposal refused: %v", err)
			}
			if m.Verification == nil || m.Verification.Network != "none" || !m.Verification.Result.ExitCode ||
				!m.Merge.StrictChecks || !m.Merge.ResolveThreads || m.Merge.HumanApprovals != 0 {
				t.Fatalf("proposal weakens a default: %+v", m)
			}
			if len(m.Verification.HarnessGlobs) == 0 {
				t.Fatal("proposal without harness globs")
			}
		})
	}
}
