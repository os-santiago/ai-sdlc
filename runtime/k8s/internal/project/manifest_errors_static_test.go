package project

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The refusals ParseManifest returns reach the installer's output, so no
// validator may format a manifest string value into one (issue #1839). A
// runtime table cannot reach every branch (some are defence in depth behind
// an earlier check), so this test type-checks the package and requires, for
// every refusal it constructs:
//   - the field of invalid, outside, sizeErr and asField is built only from
//     constants, integers, other such fields and keyField (whose key the
//     caller has checked against a reviewed character set);
//   - the reason format of invalid is a constant, and each of its arguments
//     an integer, a constant, or a range variable over a reviewed list of
//     constants (an excluded directory);
//   - fmt.Errorf and errors.New take a constant format, and arguments that
//     are errors, integers, constants or selectionOption's fixed name;
//   - FieldError is built only in manifest_errors.go.
func TestRefusalsFormatNoManifestString(t *testing.T) {
	fset := token.NewFileSet()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}}
	config := types.Config{Importer: importer.ForCompiler(fset, "source", nil), Error: func(error) {}}
	pkg, _ := config.Check("project", fset, files, info)

	isConst := func(e ast.Expr) bool { return info.Types[e].Value != nil }
	isInt := func(e ast.Expr) bool {
		tv := info.Types[e]
		if tv.Type == nil {
			return false
		}
		basic, ok := tv.Type.Underlying().(*types.Basic)
		return ok && basic.Info()&types.IsInteger != 0
	}
	isString := func(e ast.Expr) bool {
		var tv types.Type
		if id, ok := e.(*ast.Ident); ok {
			if obj := info.Defs[id]; obj != nil {
				tv = obj.Type()
			} else if obj := info.Uses[id]; obj != nil {
				tv = obj.Type()
			}
		}
		basic, ok := tv.(*types.Basic)
		return ok && basic.Info()&types.IsString != 0
	}
	isErr := func(e ast.Expr) bool {
		tv := info.Types[e]
		return tv.Type != nil && types.Implements(tv.Type, types.Universe.Lookup("error").Type().Underlying().(*types.Interface))
	}
	callee := func(call *ast.CallExpr) types.Object {
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			return info.Uses[fun]
		case *ast.SelectorExpr:
			return info.Uses[fun.Sel]
		}
		return nil
	}
	named := func(call *ast.CallExpr, pkgPath, name string) bool {
		obj := callee(call)
		return obj != nil && obj.Name() == name && obj.Pkg() != nil && obj.Pkg().Path() == pkgPath
	}
	own := func(call *ast.CallExpr, name string) bool { return named(call, pkg.Path(), name) }

	// Range variables over a reviewed list: a package-level variable or a
	// literal list of string constants.
	reviewedRange := map[types.Object]bool{}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			r, ok := n.(*ast.RangeStmt)
			if !ok || r.Value == nil {
				return true
			}
			value, ok := r.Value.(*ast.Ident)
			if !ok {
				return true
			}
			reviewed := false
			switch x := r.X.(type) {
			case *ast.Ident:
				obj, isVar := info.Uses[x].(*types.Var)
				reviewed = isVar && obj.Parent() == pkg.Scope()
			case *ast.CompositeLit:
				reviewed = true
				for _, elt := range x.Elts {
					reviewed = reviewed && isConst(elt)
				}
			}
			if reviewed {
				reviewedRange[info.Defs[value]] = true
			}
			return true
		})
	}

	fieldNames := map[string]bool{"field": true, "entry": true, "prefix": true}
	var allowedField func(ast.Expr) bool
	allowedField = func(e ast.Expr) bool {
		if isConst(e) {
			return true
		}
		switch x := e.(type) {
		case *ast.ParenExpr:
			return allowedField(x.X)
		case *ast.Ident:
			return fieldNames[x.Name] && isString(x)
		case *ast.BinaryExpr:
			return x.Op == token.ADD && allowedField(x.X) && allowedField(x.Y)
		case *ast.CallExpr:
			if own(x, "keyField") {
				return allowedField(x.Args[0])
			}
			if named(x, "fmt", "Sprintf") && isConst(x.Args[0]) {
				for _, arg := range x.Args[1:] {
					if !isInt(arg) && !allowedField(arg) {
						return false
					}
				}
				return true
			}
		}
		return false
	}
	allowedReasonArg := func(e ast.Expr) bool {
		if isInt(e) || isConst(e) {
			return true
		}
		if id, ok := e.(*ast.Ident); ok {
			return reviewedRange[info.Uses[id]]
		}
		return false
	}

	// Functions whose parameter named field (or prefix) must receive an
	// allowed field at every call site.
	fieldParam := map[types.Object]int{}
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			i := 0
			for _, group := range fn.Type.Params.List {
				for _, name := range group.Names {
					if name.Name == "field" || name.Name == "prefix" {
						fieldParam[info.Defs[fn.Name]] = i
					}
					i++
				}
				if len(group.Names) == 0 {
					i++
				}
			}
		}
	}

	checked := 0
	for _, file := range files {
		name := fset.File(file.Pos()).Name()
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, lhs := range x.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && fieldNames[id.Name] && isString(lhs) && i < len(x.Rhs) && !allowedField(x.Rhs[i]) {
						t.Errorf("%s: %s is assigned a value that may hold manifest content", fset.Position(x.Pos()), id.Name)
					}
				}
			case *ast.ValueSpec:
				for i, id := range x.Names {
					if fieldNames[id.Name] && isString(id) && i < len(x.Values) && !allowedField(x.Values[i]) {
						t.Errorf("%s: %s is initialized with a value that may hold manifest content", fset.Position(x.Pos()), id.Name)
					}
				}
			case *ast.CompositeLit:
				if tv := info.Types[x]; tv.Type != nil && strings.HasSuffix(tv.Type.String(), ".FieldError") && name != "manifest_errors.go" {
					t.Errorf("%s: FieldError built outside manifest_errors.go", fset.Position(x.Pos()))
				}
			case *ast.CallExpr:
				if index, ok := fieldParam[callee(x)]; ok && index < len(x.Args) {
					checked++
					if !allowedField(x.Args[index]) {
						t.Errorf("%s: %s receives a field that may hold manifest content", fset.Position(x.Pos()), callee(x).Name())
					}
				}
				if own(x, "invalid") {
					if !isConst(x.Args[1]) {
						t.Errorf("%s: invalid's reason format is not a constant", fset.Position(x.Pos()))
					}
					for _, arg := range x.Args[2:] {
						if !allowedReasonArg(arg) {
							t.Errorf("%s: invalid formats an argument that may hold manifest content", fset.Position(arg.Pos()))
						}
					}
				}
				if named(x, "fmt", "Errorf") || named(x, "errors", "New") {
					if !isConst(x.Args[0]) {
						t.Errorf("%s: error message format is not a constant", fset.Position(x.Pos()))
					}
					for _, arg := range x.Args[1:] {
						inner, isCall := arg.(*ast.CallExpr)
						if !isErr(arg) && !isInt(arg) && !isConst(arg) && !(isCall && own(inner, "selectionOption")) {
							t.Errorf("%s: error message formats an argument that may hold manifest content", fset.Position(arg.Pos()))
						}
					}
				}
			}
			return true
		})
	}
	// The guard must have looked at the refusals (a type-check failure would
	// leave callee unresolved and the test vacuous).
	if checked < 150 {
		t.Fatalf("only %d field arguments checked; the type check did not resolve the package", checked)
	}
}
