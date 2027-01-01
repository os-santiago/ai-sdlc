package apifloor

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

var (
	updateFloor  = flag.Bool("update-api-floor", false, "regenerate floor.json from the oldest supported k8s.io/api (network)")
	floorVersion = flag.String("api-floor-version", "", "k8s.io/api version to regenerate floor.json from (default: the checked-in version)")
	floorImage   = flag.String("api-floor-kind-image", "", "digest-pinned kind node image of the same minor (default: the checked-in image)")
)

// The packages and root structs of the floor; apps/v1 refers to core/v1.
var floorPackages = []string{"core/v1", "apps/v1"}
var floorRoots = []string{"PodSpec", "DeploymentSpec"}

// TestFloorFile checks floor.json, or regenerates it with -update-api-floor.
// Offline, it checks the canonical form, the node image minor, and that every
// struct and field it names exists in the k8s.io/api of go.mod: that catches
// a typo, but not a hand-added field newer than the floor. With network
// access, AI_SDLC_FLOOR_REGENERATE_CHECK=1 also regenerates the file in memory and
// requires it to be byte-identical, which catches any hand edit.
func TestFloorFile(t *testing.T) {
	f := Load()
	if *updateFloor {
		version, image := f.Version, f.KindNodeImage
		if *floorVersion != "" {
			version = *floorVersion
		}
		if *floorImage != "" {
			image = *floorImage
		}
		generated, err := generate(version, image)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("floor.json", generated, 0o644); err != nil {
			t.Fatal(err)
		}
		floorJSON = generated
		if err := json.Unmarshal(generated, &f); err != nil {
			t.Fatal(err)
		}
	}
	if f.Module != "k8s.io/api" || !regexp.MustCompile(`^v0\.[0-9]+\.[0-9]+$`).MatchString(f.Version) {
		t.Fatalf("floor module %s %s", f.Module, f.Version)
	}
	// The node is the same Kubernetes minor as the types: k8s.io/api v0.N
	// is Kubernetes 1.N.
	minor := strings.Split(f.Version, ".")[1]
	if !regexp.MustCompile(`^kindest/node:v1\.` + minor + `\.[0-9]+@sha256:[0-9a-f]{64}$`).MatchString(f.KindNodeImage) {
		t.Fatalf("kind node image %s is not a digest-pinned Kubernetes 1.%s node", f.KindNodeImage, minor)
	}
	canonical, err := encode(f)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(canonical, floorJSON) {
		t.Fatal("floor.json is not in canonical form; regenerate it with go test ./internal/apifloor -run TestFloorFile -update-api-floor")
	}
	if os.Getenv("AI_SDLC_FLOOR_REGENERATE_CHECK") == "1" && !*updateFloor {
		generated, err := generate(f.Version, f.KindNodeImage)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(generated, floorJSON) {
			t.Fatalf("floor.json differs from k8s.io/api %s; regenerate it with go test ./internal/apifloor -run TestFloorFile -update-api-floor", f.Version)
		}
	}
	for _, root := range floorRoots {
		if len(f.Types[root]) == 0 {
			t.Fatalf("floor has no %s", root)
		}
	}
	current := map[string]reflect.Type{}
	collect(reflect.TypeOf(corev1.PodSpec{}), current)
	collect(reflect.TypeOf(appsv1.DeploymentSpec{}), current)
	for name, fields := range f.Types {
		typ, ok := current[name]
		if !ok {
			t.Errorf("floor struct %s is not reachable from PodSpec or DeploymentSpec in the k8s.io/api of go.mod", name)
			continue
		}
		have := jsonFields(typ)
		for field := range fields {
			if !have[field] {
				t.Errorf("floor field %s.%s is not in the k8s.io/api of go.mod", name, field)
			}
		}
	}
}

// collect records the k8s.io/api structs reachable from typ by Go name.
func collect(typ reflect.Type, seen map[string]reflect.Type) {
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Map {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct || !strings.HasPrefix(typ.PkgPath(), "k8s.io/api/") {
		return
	}
	if _, ok := seen[typ.Name()]; ok {
		return
	}
	seen[typ.Name()] = typ
	for i := 0; i < typ.NumField(); i++ {
		collect(typ.Field(i).Type, seen)
	}
}

func jsonFields(typ reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case name == "-":
		case name == "" && (f.Anonymous || strings.Contains(opts, "inline")):
			// An embedded struct is inlined, with json:",inline" or json:"".
			for k := range jsonFields(f.Type) {
				out[k] = true
			}
		case name != "":
			out[name] = true
		}
	}
	return out
}

func encode(f Floor) ([]byte, error) {
	// encoding/json sorts map keys, which makes the file deterministic.
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// generate downloads k8s.io/api at version into the module cache, outside
// this module so go.mod and go.sum stay unchanged, and parses its sources.
func generate(version, image string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "apifloor-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	cmd := exec.Command("go", "mod", "download", "-json", "k8s.io/api@"+version)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GO111MODULE=on")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go mod download k8s.io/api@%s: %w", version, err)
	}
	var module struct{ Dir, Version string }
	if err := json.Unmarshal(out, &module); err != nil || module.Dir == "" {
		return nil, fmt.Errorf("go mod download k8s.io/api@%s: no module directory", version)
	}
	types, err := parseTypes(module.Dir)
	if err != nil {
		return nil, err
	}
	return encode(Floor{Module: "k8s.io/api", Version: module.Version, KindNodeImage: image, Types: types})
}

type goPackage struct {
	types   map[string]*ast.TypeSpec
	imports map[string]map[string]string // file -> import name -> path
	files   map[*ast.TypeSpec]string
}

// parseTypes returns the JSON fields of the structs reachable from the roots.
func parseTypes(moduleDir string) (map[string]map[string]string, error) {
	packages := map[string]*goPackage{}
	for _, pkg := range floorPackages {
		p := &goPackage{types: map[string]*ast.TypeSpec{}, imports: map[string]map[string]string{}, files: map[*ast.TypeSpec]string{}}
		matches, err := filepath.Glob(filepath.Join(moduleDir, pkg, "*.go"))
		if err != nil {
			return nil, err
		}
		for _, file := range matches {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			p.imports[file] = map[string]string{}
			for _, spec := range parsed.Imports {
				path, _ := strconv.Unquote(spec.Path.Value)
				name := filepath.Base(path)
				if spec.Name != nil {
					name = spec.Name.Name
				}
				p.imports[file][name] = path
			}
			for _, decl := range parsed.Decls {
				if g, ok := decl.(*ast.GenDecl); ok && g.Tok == token.TYPE {
					for _, s := range g.Specs {
						ts := s.(*ast.TypeSpec)
						p.types[ts.Name.Name] = ts
						p.files[ts] = file
					}
				}
			}
		}
		packages[pkg] = p
	}
	g := &generator{packages: packages, out: map[string]map[string]string{}, owner: map[string]string{}}
	for _, root := range floorRoots {
		found := false
		for _, pkg := range floorPackages {
			if _, ok := packages[pkg].types[root]; ok {
				if _, err := g.structType(pkg, root); err != nil {
					return nil, err
				}
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("root %s not found", root)
		}
	}
	return g.out, nil
}

type generator struct {
	packages map[string]*goPackage
	out      map[string]map[string]string
	owner    map[string]string // struct name -> package, to refuse collisions
}

// structType records the named struct pkg.name and returns its name.
func (g *generator) structType(pkg, name string) (string, error) {
	if owner, ok := g.owner[name]; ok {
		if owner != pkg {
			return "", fmt.Errorf("struct %s is in both %s and %s", name, owner, pkg)
		}
		return name, nil
	}
	g.owner[name] = pkg
	fields := map[string]string{}
	g.out[name] = fields
	ts := g.packages[pkg].types[name]
	if err := g.fields(pkg, g.packages[pkg].files[ts], ts.Type.(*ast.StructType), fields); err != nil {
		return "", err
	}
	return name, nil
}

func (g *generator) fields(pkg, file string, st *ast.StructType, fields map[string]string) error {
	for _, f := range st.Fields.List {
		tag := ""
		if f.Tag != nil {
			raw, _ := strconv.Unquote(f.Tag.Value)
			tag = reflect.StructTag(raw).Get("json")
		}
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		if name == "" {
			// An embedded struct is inlined, with json:",inline" or json:"".
			if len(f.Names) > 0 && !strings.Contains(opts, "inline") {
				continue
			}
			// An inlined struct contributes its fields.
			ident, ok := f.Type.(*ast.Ident)
			if !ok {
				return fmt.Errorf("unsupported inline field in %s", pkg)
			}
			ts, ok := g.packages[pkg].types[ident.Name]
			if !ok {
				return fmt.Errorf("unknown inline type %s", ident.Name)
			}
			inner, ok := ts.Type.(*ast.StructType)
			if !ok {
				return fmt.Errorf("inline type %s is not a struct", ident.Name)
			}
			if err := g.fields(pkg, g.packages[pkg].files[ts], inner, fields); err != nil {
				return err
			}
			continue
		}
		typ, err := g.typeOf(pkg, file, f.Type)
		if err != nil {
			return err
		}
		fields[name] = typ
	}
	return nil
}

// typeOf encodes a field type: "" opaque, a struct name, "[]"+element, "map",
// or Untyped.
func (g *generator) typeOf(pkg, file string, expr ast.Expr) (string, error) {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return g.typeOf(pkg, file, e.X)
	case *ast.ArrayType:
		if id, ok := e.Elt.(*ast.Ident); ok && id.Name == "byte" {
			return "", nil
		}
		elem, err := g.typeOf(pkg, file, e.Elt)
		if elem == Untyped {
			return Untyped, err
		}
		return "[]" + elem, err
	case *ast.MapType:
		// A list or map of a type CEL cannot represent is dropped as a whole.
		value, err := g.typeOf(pkg, file, e.Value)
		if value == Untyped {
			return Untyped, err
		}
		return "map", err
	case *ast.Ident:
		ts, ok := g.packages[pkg].types[e.Name]
		if !ok {
			return "", nil // predeclared scalar
		}
		if _, ok := ts.Type.(*ast.StructType); ok {
			return g.structType(pkg, e.Name)
		}
		// A named non-struct type (type ResourceList map[...]...).
		return g.typeOf(pkg, g.packages[pkg].files[ts], ts.Type)
	case *ast.SelectorExpr:
		path := g.packages[pkg].imports[file][e.X.(*ast.Ident).Name]
		if other, ok := strings.CutPrefix(path, "k8s.io/api/"); ok {
			if _, ok := g.packages[other]; ok {
				return g.typeOf(other, "", &ast.Ident{Name: e.Sel.Name})
			}
		}
		if path == "k8s.io/apimachinery/pkg/api/resource" && e.Sel.Name == "Quantity" {
			// Its OpenAPI v3 schema is oneOf string or number, with no
			// type, which the API server's CEL types drop (unlike
			// IntOrString, marked x-kubernetes-int-or-string).
			return Untyped, nil
		}
		return "", nil // outside the floor's packages (meta/v1, intstr)
	}
	return "", fmt.Errorf("unsupported field type %T", expr)
}
