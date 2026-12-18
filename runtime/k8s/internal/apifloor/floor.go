// Package apifloor is the PodSpec schema of the oldest Kubernetes API server
// the runtime supports, and a check that admission policy CEL reads only
// fields that schema has.
//
// The API server type-checks a ValidatingAdmissionPolicy against its own
// OpenAPI schema. A typed selector of a field the server does not know (one
// added by a newer Kubernetes, such as PodSpec.schedulingGroup in 1.36) is a
// type-checking warning there, which the CI gate
// (tools/verify_admission_type_checking.py) refuses. Such fields are read
// through dyn(...), which the type checker does not resolve.
//
// floor.json holds the JSON field names, with their types, of every struct
// reachable from core/v1.PodSpec and apps/v1.DeploymentSpec in the oldest
// supported k8s.io/api, and the kind node image of that Kubernetes minor. It
// is checked in, so the check needs no second k8s.io/api version in go.mod.
// Regenerate it (network access, module cache only; go.mod is unchanged) with
//
//	go test ./internal/apifloor -run TestFloorFile -update-api-floor [-api-floor-version v0.34.11]
package apifloor

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

//go:embed floor.json
var floorJSON []byte

// Floor is the checked-in schema of the oldest supported API.
type Floor struct {
	// Module and Version identify the k8s.io/api release the types come from.
	Module  string `json:"module"`
	Version string `json:"version"`
	// KindNodeImage is the digest-pinned kind node of the same Kubernetes
	// minor, the API server the CI gate type-checks the policies on.
	KindNodeImage string `json:"kindNodeImage"`
	// Types maps a struct name to its JSON fields and their types: "" for a
	// scalar or a type outside k8s.io/api (opaque here), a struct name, "[]"
	// plus an element type for a list, "map" for a map, and Untyped for a
	// field the API server's CEL types drop.
	Types map[string]map[string]string `json:"types"`
}

// Untyped is the type of a field the API server's CEL types do not have,
// although the API does: a resource.Quantity (sizeLimit, divisor), or a list
// or map of one (overhead, resources.limits). A typed selector of it is a
// type-checking warning on every server; it is read through dyn().
const Untyped = "!"

var floor = func() Floor {
	var f Floor
	if err := json.Unmarshal(floorJSON, &f); err != nil {
		panic(err)
	}
	return f
}()

// Load returns the checked-in floor.
func Load() Floor { return floor }

// Typed reports whether a typed selector of field of the struct typ
// type-checks on the oldest supported API server: the API has the field and
// its CEL types keep it.
func Typed(typ, field string) bool {
	t, ok := floor.Types[typ][field]
	return ok && t != Untyped
}

// Check returns every typed selector of expression whose field the oldest
// supported API does not have. roots maps a CEL variable (object, oldObject)
// to the struct its spec field is: "PodSpec" for a Pod policy,
// "DeploymentSpec" for a Deployment policy. Other fields of the roots
// (metadata, status) and other variables are not checked. Selectors are
// followed through fields, list indexes and the comprehension macros (all,
// exists, exists_one, filter, map), whose variable takes the element type;
// a selector after dyn(...), a map key or a function result is not checked,
// as the API server's type checker does not resolve it either.
func Check(expression string, roots map[string]string) []string {
	c := checker{tokens: tokenize(expression), roots: roots}
	c.scan(0, len(c.tokens), map[string]string{})
	sort.Strings(c.problems)
	return slices.Compact(c.problems)
}

type celToken struct {
	kind  byte // 'i' identifier, 's' string or number literal, else the punctuation itself
	value string
}

type checker struct {
	tokens   []celToken
	roots    map[string]string
	problems []string
}

func (c *checker) at(i int, kind byte) bool { return i < len(c.tokens) && c.tokens[i].kind == kind }

// closing returns the index of the bracket closing the one at open.
func (c *checker) closing(open int) int {
	depth := 0
	for i := open; i < len(c.tokens); i++ {
		switch c.tokens[i].kind {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(c.tokens)
}

// scan checks tokens [from, to) with comprehension variables scope.
func (c *checker) scan(from, to int, scope map[string]string) {
	for i := from; i < to; {
		if next, _, _, ok := c.chain(i, to, scope); ok {
			i = next
			continue
		}
		i++
	}
}

// chain checks the chain starting at i, if one does: a root or
// comprehension variable, or a grouping parenthesis, which keeps the type of
// the chain it holds ((object.spec).x selects object.spec.x). It returns
// where the chain ends and its type there ("" when no longer known).
func (c *checker) chain(i, to int, scope map[string]string) (int, string, string, bool) {
	t := c.tokens[i]
	if t.kind == 'i' && (i == 0 || c.tokens[i-1].kind != '.') {
		if typ, path, ok := c.start(t.value, scope); ok && !c.at(i+1, '(') {
			next, typ, path := c.follow(i+1, to, typ, path, scope)
			return next, typ, path, true
		}
	}
	if t.kind == '(' && !c.isCall(i) {
		end := c.closing(i)
		if next, typ, path, ok := c.chain(i+1, end, scope); ok && next == end && typ != "" {
			if end >= to {
				return end, "", path, true
			}
			next, typ, path := c.follow(end+1, to, typ, "("+path+")", scope)
			return next, typ, path, true
		}
		c.scan(i+1, end, scope)
		return end + 1, "", "", true
	}
	return i, "", "", false
}

// isCall reports whether the parenthesis at i opens a call's arguments.
func (c *checker) isCall(i int) bool { return i > 0 && c.tokens[i-1].kind == 'i' }

// start resolves a chain's first identifier to its type.
func (c *checker) start(name string, scope map[string]string) (string, string, bool) {
	if typ, ok := scope[name]; ok {
		return typ, name, true
	}
	if spec, ok := c.roots[name]; ok {
		return "object:" + spec, name, true
	}
	return "", "", false
}

// follow walks the selectors after a chain start at i, of type typ, and
// returns where the chain ends with its type there ("" when it is no longer
// known).
func (c *checker) follow(i, to int, typ, path string, scope map[string]string) (int, string, string) {
	for i < to {
		switch {
		case c.at(i, '[') && strings.HasPrefix(typ, "[]"):
			end := c.closing(i)
			c.scan(i+1, end, scope)
			typ, path, i = typ[2:], path+"[]", end+1
		case c.at(i, '.') && c.at(i+1, 'i') && c.at(i+2, '('):
			name, open := c.tokens[i+1].value, i+2
			end := c.closing(open)
			if strings.HasPrefix(typ, "[]") && isMacro(name) && c.at(open+1, 'i') && c.at(open+2, ',') {
				inner := make(map[string]string, len(scope)+1)
				for k, v := range scope {
					inner[k] = v
				}
				inner[c.tokens[open+1].value] = typ[2:]
				c.scan(open+3, end, inner)
				if name == "filter" {
					// filter keeps the typed elements; the chain goes on.
					path, i = path+".filter()", end+1
					continue
				}
			} else {
				c.scan(open+1, end, scope)
			}
			return end + 1, "", path
		case c.at(i, '.') && c.at(i+1, 'i'):
			field := c.tokens[i+1].value
			next, known := c.field(typ, field)
			if next == Untyped {
				c.problems = append(c.problems, fmt.Sprintf("%s.%s: %s.%s is a resource.Quantity (or a list or map of one), which the API server's CEL types drop", path, field, strings.TrimPrefix(typ, "object:"), field))
				return i + 2, "", path
			}
			if !known {
				c.problems = append(c.problems, fmt.Sprintf("%s.%s: %s has no field %s in %s %s", path, field, strings.TrimPrefix(typ, "object:"), field, floor.Module, floor.Version))
				return i + 2, "", path
			}
			if next == "" {
				return i + 2, "", path
			}
			typ, path, i = next, path+"."+field, i+2
		default:
			return i, typ, path
		}
	}
	return i, typ, path
}

// field returns the type of typ.field; known is false only for a struct of
// the floor that lacks the field. An opaque type ("") ends the chain.
func (c *checker) field(typ, field string) (next string, known bool) {
	if spec, ok := strings.CutPrefix(typ, "object:"); ok {
		if field == "spec" {
			return spec, true
		}
		return "", true
	}
	fields, ok := floor.Types[typ]
	if !ok {
		return "", true
	}
	next, known = fields[field]
	if next == "map" {
		next = ""
	}
	return next, known
}

func isMacro(name string) bool {
	switch name {
	case "all", "exists", "exists_one", "filter", "map":
		return true
	}
	return false
}

// tokenize splits CEL source into identifiers, literals and punctuation;
// string literals (quoted, triple-quoted, raw) are single tokens, so text
// inside them is never taken for a selector.
func tokenize(s string) []celToken {
	var out []celToken
	for i := 0; i < len(s); {
		ch := s[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			i++
		case isIdentStart(ch):
			j := i + 1
			for j < len(s) && (isIdentStart(s[j]) || isDigit(s[j])) {
				j++
			}
			if j < len(s) && (s[j] == '\'' || s[j] == '"') && strings.Contains("rRbB", s[i:j]) && j-i <= 2 {
				i = skipString(s, j, strings.ContainsAny(s[i:j], "rR"))
				out = append(out, celToken{'s', ""})
				continue
			}
			out = append(out, celToken{'i', s[i:j]})
			i = j
		case isDigit(ch):
			j := i + 1
			for j < len(s) && (isDigit(s[j]) || isIdentStart(s[j]) || (s[j] == '.' && j+1 < len(s) && isDigit(s[j+1]))) {
				j++
			}
			out = append(out, celToken{'s', ""})
			i = j
		case ch == '\'' || ch == '"':
			i = skipString(s, i, false)
			out = append(out, celToken{'s', ""})
		default:
			out = append(out, celToken{ch, string(ch)})
			i++
		}
	}
	return out
}

// skipString returns the index after the string literal starting at i.
func skipString(s string, i int, raw bool) int {
	quote := s[i : i+1]
	if strings.HasPrefix(s[i:], strings.Repeat(quote, 3)) {
		quote = strings.Repeat(quote, 3)
	}
	for j := i + len(quote); j < len(s); j++ {
		if !raw && s[j] == '\\' {
			j++
			continue
		}
		if strings.HasPrefix(s[j:], quote) {
			return j + len(quote)
		}
	}
	return len(s)
}

func isIdentStart(ch byte) bool {
	return ch == '_' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
}

func isDigit(ch byte) bool { return ch >= '0' && ch <= '9' }
