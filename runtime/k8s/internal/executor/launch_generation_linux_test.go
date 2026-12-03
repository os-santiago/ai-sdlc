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
// whose expiry was cut. Other generations keep their profile, apart from the
// step clamp to their call allocation.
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
		// A repair child's steps fit its signed remaining calls (#955);
		// an external review round keeps the profile's steps.
		steps := p.MaxSteps
		if c.a.Repair != nil {
			steps = StepsForCalls(p.MaxSteps, c.a.Repair.RemainingCalls)
		}
		if ok && (got.MaxSteps != steps || got.Model != p.Model) {
			t.Fatal("profile changed beyond its time and steps", c.name, got.MaxSteps)
		}
	}
	// A repair the profile does not authorize is refused before any cut.
	unauthorized := p
	unauthorized.MaxRepairs = 0
	if _, ok := generationProfile(Assignment{Repair: repairAssignment(), ExpiresAt: at(30 * time.Minute)}, unauthorized, now); ok {
		t.Fatal("unauthorized repair started")
	}
}

// Run takes its generation profile only from generationProfile, at the
// current time, into the profile it then uses (p, ok :=
// generationProfile(a, p, time.Now())), and never sets the generation time
// itself, so the repair cut cannot drift back to an inline
// min(maxSeconds, remaining), be discarded, or be computed at another instant.
func TestRunCutsTheGenerationOnlyThroughGenerationProfile(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "launch_linux.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ident := func(e ast.Expr, name string) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == name
	}
	now := func(e ast.Expr) bool {
		call, ok := e.(*ast.CallExpr)
		if !ok || len(call.Args) != 0 {
			return false
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		return ok && ident(sel.X, "time") && sel.Sel.Name == "Now"
	}
	var pinned, calls, forbidden int
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Run" || fn.Recv != nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if ident(n.Fun, "generationProfile") {
					calls++
				}
				if ident(n.Fun, "RepairGenerationSeconds") {
					forbidden++
				}
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "MaxSeconds" {
						forbidden++
					}
				}
				if len(n.Lhs) == 2 && len(n.Rhs) == 1 && ident(n.Lhs[0], "p") && ident(n.Lhs[1], "ok") {
					if call, ok := n.Rhs[0].(*ast.CallExpr); ok && ident(call.Fun, "generationProfile") && len(call.Args) == 3 &&
						ident(call.Args[0], "a") && ident(call.Args[1], "p") && now(call.Args[2]) {
						pinned++
					}
				}
			}
			return true
		})
	}
	if pinned != 1 || calls != 1 || forbidden != 0 {
		t.Fatal("Run's generation cut", pinned, calls, forbidden)
	}
}
