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
// supported API does not have, and every construct a field could hide behind
// unverified (fail closed: an index into a message, object construction of a
// typed value, a conditional whose arms' types differ). roots maps a CEL
// variable (object, oldObject) to the struct its spec field is: "PodSpec" for
// a Pod policy, "DeploymentSpec" for a Deployment policy; the
// MutatingAdmissionPolicy construction types Object and OldObject alias
// object and oldObject, and a dotted key such as "variables.ready" binds a
// named variable to a floor type ("PodSpec", "[]Container" or a scalar "").
// Other fields of the roots (metadata, status) and other variables are not
// checked. Selectors are followed through fields, optional selections (.?f,
// [?i]), list indexes, groupings and conditionals whose arms share a type,
// cel.bind variables and the comprehension macros (all, exists, exists_one,
// filter, map), whose variables take the element type — the index variable
// of a two-variable form (all(i, c, ...)) is an int, the three-argument map
// is (element, predicate, transform), and map keeps the transform's type when
// it resolves to one — as do a cel.bind result, an object construction and
// an optional's value() or orValue(). A selector after dyn(...), a map key or
// another function result is not checked, as the API server's type checker
// does not resolve it either.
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

// chain checks the chain starting at i, if one does: a root, a comprehension
// or bound variable, a grouping parenthesis, which keeps the type of the
// chain it holds ((object.spec).x selects object.spec.x), or a cel.bind call.
// It returns where the chain ends and its type there ("" when no longer
// known).
func (c *checker) chain(i, to int, scope map[string]string) (int, string, string, bool) {
	t := c.tokens[i]
	if t.kind == 'i' && (i == 0 || c.tokens[i-1].kind != '.') {
		// cel.bind(name, init, result) is a macro, not a selector: its
		// variable takes the type init resolves to in result.
		if t.value == "cel" && c.at(i+1, '.') && c.at(i+2, 'i') && c.tokens[i+2].value == "bind" && c.at(i+3, '(') {
			return c.bind(i, to, scope)
		}
		typ, path, ok := c.start(t.value, scope)
		if !ok && c.at(i+1, '.') && c.at(i+2, 'i') && !c.at(i+3, '(') {
			// A namespaced variable bound to a floor type by the caller
			// (variables.NAME in roots).
			if bound, ok := c.roots[t.value+"."+c.tokens[i+2].value]; ok {
				next, typ, path := c.follow(i+3, to, bound, t.value+"."+c.tokens[i+2].value, scope)
				return next, typ, path, true
			}
		}
		if ok && !c.at(i+1, '(') {
			next, typ, path := c.follow(i+1, to, typ, path, scope)
			return next, typ, path, true
		}
	}
	if t.kind == '(' && !c.isCall(i) {
		end := c.closing(i)
		if typ, path, ok := c.group(i+1, end, scope); ok && typ != "" {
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

// bind checks the cel.bind(name, init, result) starting at i: init's chains
// are checked, and result's with name bound to init's type. The call's type
// is the type result resolves to as a group (a chain or a conditional), so a
// chain may follow it.
func (c *checker) bind(i, to int, scope map[string]string) (int, string, string, bool) {
	open := i + 3
	end := c.closing(open)
	parts := c.args(open+1, end)
	if len(parts) != 3 || parts[0][0]+1 != parts[0][1] || c.tokens[parts[0][0]].kind != 'i' {
		c.scan(open+1, end, scope)
		return end + 1, "", "", true
	}
	name := c.tokens[parts[0][0]].value
	typ := ""
	if init, _, ok := c.group(parts[1][0], parts[1][1], scope); ok {
		typ = init
	} else {
		c.scan(parts[1][0], parts[1][1], scope)
	}
	inner := make(map[string]string, len(scope)+1)
	for k, v := range scope {
		inner[k] = v
	}
	inner[name] = typ
	rtyp, rpath, ok := c.group(parts[2][0], parts[2][1], inner)
	if !ok {
		c.scan(parts[2][0], parts[2][1], inner)
		return end + 1, "", "", true
	}
	if rtyp == "" {
		return end + 1, "", "", true
	}
	next, rtyp, rpath := c.follow(end+1, to, rtyp, "cel.bind:"+rpath, scope)
	return next, rtyp, rpath, true
}

// group resolves the type of the expression in tokens [from, to): a chain
// consuming it whole, or a conditional cond ? arm : arm whose arms resolve to
// the same type (nested conditionals too). An arm of unverifiable type
// (dyn(...), a call result) keeps the conditional unverifiable, like
// dyn(...); arms of different types cannot be proven and are refused.
func (c *checker) group(from, to int, scope map[string]string) (string, string, bool) {
	if next, typ, path, ok := c.chain(from, to, scope); ok && next == to {
		return typ, path, true
	}
	if q, colon, ok := c.ternary(from, to); ok {
		c.scan(from, q, scope)
		t1, p1, ok1 := c.group(q+1, colon, scope)
		t2, p2, ok2 := c.group(colon+1, to, scope)
		if !ok1 || !ok2 {
			return "", "", false
		}
		if t1 != "" && t1 == t2 {
			return t1, p1 + " ?: " + p2, true
		}
		if t1 != "" && t2 != "" {
			c.problems = append(c.problems, fmt.Sprintf("(%s ?: %s): the conditional's types %s and %s differ", p1, p2, t1, t2))
		}
		return "", "", true
	}
	return "", "", false
}

// ternary locates a conditional cond ? arm : arm in tokens [from, to),
// returning the ? index and the index of its :; .? optional selectors and
// bracketed parts do not count, and nested conditionals nest right.
func (c *checker) ternary(from, to int) (int, int, bool) {
	depth, q, nested := 0, -1, 0
	for i := from; i < to; i++ {
		switch c.tokens[i].kind {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case '?':
			if depth == 0 && (i == from || c.tokens[i-1].kind != '.') {
				if q < 0 {
					q = i
				} else {
					nested++
				}
			}
		case ':':
			if depth == 0 && q >= 0 {
				if nested > 0 {
					nested--
				} else {
					return q, i, true
				}
			}
		}
	}
	return -1, -1, false
}

// args splits tokens [from, to) at top-level commas (call arguments or the
// fields of an object construction).
func (c *checker) args(from, to int) [][2]int {
	var out [][2]int
	depth, start := 0, from
	for i := from; i < to; i++ {
		switch c.tokens[i].kind {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, [2]int{start, i})
				start = i + 1
			}
		}
	}
	return append(out, [2]int{start, to})
}

// isCall reports whether the parenthesis at i opens a call's arguments.
func (c *checker) isCall(i int) bool { return i > 0 && c.tokens[i-1].kind == 'i' }

// start resolves a chain's first identifier to its type. Object and
// OldObject, the MutatingAdmissionPolicy construction types, alias the
// object and oldObject roots.
func (c *checker) start(name string, scope map[string]string) (string, string, bool) {
	if typ, ok := scope[name]; ok {
		return typ, name, true
	}
	root := name
	switch name {
	case "Object":
		root = "object"
	case "OldObject":
		root = "oldObject"
	}
	if spec, ok := c.roots[root]; ok {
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
		case c.at(i, '[') && typ != "":
			// object['spec']: an index into a message names a field the
			// checker cannot verify — refuse rather than skip it.
			end := c.closing(i)
			c.scan(i+1, end, scope)
			c.problems = append(c.problems, fmt.Sprintf("%s[i]: an index into %s names a field the checker cannot verify", path, strings.TrimPrefix(typ, "object:")))
			return end + 1, "", path
		case c.at(i, '{') && typ != "":
			// Object construction Type{field: value} on a typed chain: its
			// fields are verified; values are scanned. The construction has
			// the constructed type (a list type's element), so a chain may
			// follow it.
			end := c.closing(i)
			c.construction(i+1, end, typ, path, scope)
			typ, path, i = strings.TrimPrefix(typ, "[]"), path+"{}", end+1
		case c.at(i, '.'):
			j := i + 1
			optional := c.at(j, '?')
			if optional {
				j++ // optional field selection .?field selects field
			}
			if !optional && c.at(j, 'i') && c.at(j+1, '(') {
				return c.call(j, to, typ, path, scope)
			}
			if c.at(j, 'i') {
				field := c.tokens[j].value
				next, known := c.field(typ, field)
				if next == Untyped {
					c.problems = append(c.problems, fmt.Sprintf("%s.%s: %s.%s is a resource.Quantity (or a list or map of one), which the API server's CEL types drop", path, field, strings.TrimPrefix(typ, "object:"), field))
					return j + 1, "", path
				}
				if !known {
					c.problems = append(c.problems, fmt.Sprintf("%s.%s: %s has no field %s in %s %s", path, field, strings.TrimPrefix(typ, "object:"), field, floor.Module, floor.Version))
					return j + 1, "", path
				}
				if next == "" {
					return j + 1, "", path
				}
				typ, path, i = next, path+"."+field, j+1
				continue
			}
			return i, typ, path
		default:
			return i, typ, path
		}
	}
	return i, typ, path
}

// call checks the .name(args) selector starting at the identifier nameAt: a
// comprehension macro on a list binds its variables and may keep a type
// (filter keeps the elements, map keeps the transform's, resolved as a
// group); value() and orValue() unwrap an optional selection and keep its
// type; any other call result is unverifiable and ends the chain.
func (c *checker) call(nameAt, to int, typ, path string, scope map[string]string) (int, string, string) {
	name, open := c.tokens[nameAt].value, nameAt+1
	end := c.closing(open)
	if typ != "" && (name == "value" && end == open+1 || name == "orValue") {
		// Unwrapping an optional (.?field, [?index]) keeps its type: the
		// checker follows an optional selection as the field it selects.
		c.scan(open+1, end, scope)
		return c.follow(end+1, to, typ, path+"."+name+"()", scope)
	}
	if strings.HasPrefix(typ, "[]") && isMacro(name) && c.at(open+1, 'i') && c.at(open+2, ',') {
		inner := make(map[string]string, len(scope)+2)
		for k, v := range scope {
			inner[k] = v
		}
		args := open + 3
		if parts := c.args(open+1, end); len(parts) == 3 && name != "map" && parts[1][0]+1 == parts[1][1] && c.at(parts[1][0], 'i') {
			// The two-variable form of all, exists and exists_one binds
			// index or key (an int on a list) and element. map's three
			// arguments are element, predicate and transform.
			inner[c.tokens[open+1].value] = "int"
			inner[c.tokens[open+3].value] = typ[2:]
			args = open + 5
		} else {
			inner[c.tokens[open+1].value] = typ[2:]
		}
		c.scan(args, end, inner)
		switch name {
		case "filter":
			// filter keeps the typed elements; the chain goes on.
			return c.follow(end+1, to, typ, path+".filter()", scope)
		case "map":
			// map's elements have the transform's type when it resolves.
			typ = "[]"
			if parts := c.args(args, end); len(parts) > 0 {
				last := parts[len(parts)-1]
				if etyp, _, ok := c.group(last[0], last[1], inner); ok && etyp != "" {
					typ += etyp
				}
			}
			return c.follow(end+1, to, typ, path+".map()", scope)
		}
	} else {
		c.scan(open+1, end, scope)
	}
	return end + 1, "", path
}

// construction checks the fields of a Type{field: value} construction of a
// typed chain at tokens [from, to): each top-level name must be a field of
// the type (the element type for a list construction), the optional form
// ?field included; values are scanned.
func (c *checker) construction(from, to int, typ, path string, scope map[string]string) {
	typ = strings.TrimPrefix(typ, "[]")
	for _, part := range c.args(from, to) {
		if c.at(part[0], '?') && part[0] < part[1] {
			part[0]++ // an optional initializer ?field: value sets field
		}
		if part[0]+1 < part[1] && c.tokens[part[0]].kind == 'i' && c.at(part[0]+1, ':') {
			field := c.tokens[part[0]].value
			if next, known := c.field(typ, field); next == Untyped {
				c.problems = append(c.problems, fmt.Sprintf("%s{%s}: %s.%s is a resource.Quantity (or a list or map of one), which the API server's CEL types drop", path, field, strings.TrimPrefix(typ, "object:"), field))
			} else if !known {
				c.problems = append(c.problems, fmt.Sprintf("%s{%s}: %s has no field %s in %s %s", path, field, strings.TrimPrefix(typ, "object:"), field, floor.Module, floor.Version))
			}
			c.scan(part[0]+1, part[1], scope)
			continue
		}
		c.scan(part[0], part[1], scope)
	}
}

// field returns the type of typ.field; known is false only for a struct of
// the floor that lacks the field — or for a list or a scalar, which have no
// fields at all. An opaque type ("") ends the chain.
func (c *checker) field(typ, field string) (next string, known bool) {
	if spec, ok := strings.CutPrefix(typ, "object:"); ok {
		if field == "spec" {
			return spec, true
		}
		return "", true
	}
	if strings.HasPrefix(typ, "[]") {
		// A list's macros and index access are handled by the caller.
		return "", false
	}
	switch typ {
	case "int", "uint", "double", "string", "bool", "bytes", "duration", "timestamp":
		return "", false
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
// string literals (quoted, triple-quoted, raw, bytes) are single tokens, so
// text inside them is never taken for a selector, and line comments (// to
// the end of the line, outside a literal) are dropped. Whitespace and
// comments follow CEL.g4's WHITESPACE and COMMENT rules exactly: tab,
// space, CR, LF and form feed separate tokens, and only LF ends a comment
// (a lone CR does not). A backtick-escaped field name (ESC_IDENTIFIER) is
// an identifier token named by its content, so it is checked like any
// other field even though its text may contain "//".
func tokenize(s string) []celToken {
	var out []celToken
	for i := 0; i < len(s); {
		ch := s[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f':
			i++
		case ch == '`' && strings.IndexByte(s[i+1:], '`') >= 0:
			end := i + 1 + strings.IndexByte(s[i+1:], '`')
			out = append(out, celToken{'i', s[i+1 : end]})
			i = end + 1
		case isIdentStart(ch):
			j := i + 1
			for j < len(s) && (isIdentStart(s[j]) || isDigit(s[j])) {
				j++
			}
			if j < len(s) && (s[j] == '\'' || s[j] == '"') && isStringPrefix(s[i:j]) {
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
		case ch == '/' && i+1 < len(s) && s[i+1] == '/':
			// A line comment runs to the end of the line; CEL's lexer
			// hides it, so it separates tokens like whitespace.
			if end := strings.IndexByte(s[i:], '\n'); end >= 0 {
				i += end
			} else {
				i = len(s)
			}
		default:
			out = append(out, celToken{ch, string(ch)})
			i++
		}
	}
	return out
}

// isStringPrefix reports whether p prefixes a string literal: r (raw), b
// (bytes) or b then r, in either case (CEL.g4 STRING and BYTES).
func isStringPrefix(p string) bool {
	switch strings.ToLower(p) {
	case "r", "b", "br":
		return true
	}
	return false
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
