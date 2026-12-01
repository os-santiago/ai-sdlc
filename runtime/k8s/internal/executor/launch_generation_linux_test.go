package executor

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
)

// Run starts a repair or external review child with RepairGenerationSeconds:
// the generation ends CaptureSeconds before the command expires, never at
// min(maxSeconds, remaining), which would leave no time to export a child
// whose expiry was cut. Other generations keep their profile.
func TestGenerationProfileCutsRepairChildrenBeforeCapture(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	p := profileFixture()
	p.MaxSeconds, p.MaxRepairs = 900, 1
	at := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	review := Assignment{Repair: repairAssignment()}
	external := Assignment{ExternalReview: &externalreview.Assignment{}}
	for _, c := range []struct {
		name    string
		a       Assignment
		expires int64
		seconds int
		ok      bool
	}{
		{"first attempt keeps its profile", Assignment{}, at(5 * time.Minute), 900, true},
		{"repair, far expiry", review, at(30 * time.Minute), 900, true},
		{"repair, cut expiry keeps the capture margin", review, at(10 * time.Minute), 600 - CaptureSeconds, true},
		{"external, cut expiry keeps the capture margin", external, at(10 * time.Minute), 600 - CaptureSeconds, true},
		{"repair, one second left after the margin", review, at(time.Duration(CaptureSeconds+1) * time.Second), 1, true},
		{"repair, no time after the margin", review, at(time.Duration(CaptureSeconds) * time.Second), 0, false},
	} {
		c.a.ExpiresAt = c.expires
		got, ok := generationProfile(c.a, p, now)
		if ok != c.ok || (ok && got.MaxSeconds != c.seconds) {
			t.Fatal(c.name, got.MaxSeconds, ok)
		}
		if ok && (got.MaxSteps != p.MaxSteps || got.Model != p.Model) {
			t.Fatal("profile changed beyond its time", c.name)
		}
	}
	// A repair the profile does not authorize is refused before any cut.
	unauthorized := p
	unauthorized.MaxRepairs = 0
	if _, ok := generationProfile(Assignment{Repair: repairAssignment(), ExpiresAt: at(30 * time.Minute)}, unauthorized, now); ok {
		t.Fatal("unauthorized repair started")
	}
}

// Run takes its generation profile only from generationProfile and never
// sets the generation time itself, so the repair cut cannot drift back to an
// inline min(maxSeconds, remaining).
func TestRunCutsTheGenerationOnlyThroughGenerationProfile(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "launch_linux.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var calls, assigns int
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Run" || fn.Recv != nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "generationProfile" {
					calls++
				}
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "RepairGenerationSeconds" {
					assigns++
				}
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "MaxSeconds" {
						assigns++
					}
				}
			}
			return true
		})
	}
	if calls != 1 || assigns != 0 {
		t.Fatal("Run's generation cut", calls, assigns)
	}
}
