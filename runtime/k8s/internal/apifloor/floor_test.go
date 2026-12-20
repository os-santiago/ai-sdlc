package apifloor

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/cel-go/common"
	"github.com/google/cel-go/parser"
)

var pod = map[string]string{"object": "PodSpec", "oldObject": "PodSpec"}
var deployment = map[string]string{"object": "DeploymentSpec", "oldObject": "DeploymentSpec"}

func TestCheckRefusesTypedSelectorsOfNewerFields(t *testing.T) {
	for expression, want := range map[string]string{
		// Kubernetes 1.36+ PodSpec fields, as a policy must not read them.
		"!has(object.spec.schedulingGroup)":                   "object.spec.schedulingGroup",
		"object.spec.evictionResponders.size() == 0":          "object.spec.evictionResponders",
		"has(oldObject.spec.workloadRef)":                     "oldObject.spec.workloadRef",
		"object.spec.securityContext.notAField == 1":          "object.spec.securityContext.notAField",
		"object.spec.containers[0].notAField":                 "object.spec.containers[].notAField",
		"object.spec.initContainers[size(x) - 1].notAField":   "object.spec.initContainers[].notAField",
		"object.spec.containers.all(c, c.notAField)":          "c.notAField",
		"object.spec.volumes.exists(v, has(v.emptyDir.nope))": "v.emptyDir.nope",
		// The index itself is checked too.
		"object.spec.containers[object.spec.nope].name": "object.spec.nope",
		// Dropped by the API server's CEL types.
		"has(object.spec.overhead)":                              "object.spec.overhead",
		"object.spec.volumes[0].emptyDir.sizeLimit == '1Gi'":     "object.spec.volumes[].emptyDir.sizeLimit",
		"object.spec.containers.all(c, has(c.resources.limits))": "c.resources.limits",
		// filter keeps the element type (#1428 review).
		"object.spec.volumes.filter(v, true).map(v, v.notAField)":      "v.notAField",
		"object.spec.containers.filter(c, c.name == 'a')[0].notAField": "object.spec.containers.filter()[].notAField",
		// A grouping keeps the type (#1428 review).
		"has((object.spec).schedulingGroup)":           "(object.spec).schedulingGroup",
		"((object.spec.containers)[0]).notAField == 1": "((object.spec.containers)[]).notAField",
		// A nested comprehension keeps the outer variable.
		"object.spec.containers.all(c, c.ports.all(p, p.nope && c.nope2))": "c.nope2",
		// Optional field selection selects the same field (#1429).
		"has(object.spec.?schedulingGroup)":      "object.spec.schedulingGroup",
		"object.spec.containers.?notAField == 1": "object.spec.containers.notAField",
		"object.spec.containers[?0].notAField":   "object.spec.containers[].notAField",
		// A list has no fields (#1429).
		"object.spec.containers.notAField": "object.spec.containers.notAField",
		// A conditional whose arms share a type keeps it; one whose arms'
		// types differ cannot be proven and is refused (#1429).
		"(object.spec.hostNetwork ? object : oldObject).spec.schedulingGroup":   "(object ?: oldObject).spec.schedulingGroup",
		"(has(object.spec.hostIPC) ? object.spec : oldObject.spec).workloadRef": "(object.spec ?: oldObject.spec).workloadRef",
		"(object.spec.hostNetwork ? object : object.spec).x":                    "(object ?: object.spec)",
		// cel.bind's variable takes init's type (#1429).
		"cel.bind(s, object.spec, s.schedulingGroup)":                "s.schedulingGroup",
		"cel.bind(s, object.spec.containers, s.all(c, c.notAField))": "c.notAField",
		"cel.bind(s, object.spec, s).schedulingGroup":                "cel.bind:s.schedulingGroup",
		"cel.bind(s, object.spec.containers, s)[0].notAField":        "cel.bind:s[].notAField",
		// The two-variable comprehension binds index and element (#1429).
		"object.spec.containers.all(i, c, c.notAField)":    "c.notAField",
		"object.spec.containers.all(i, c, i.notAField)":    "i.notAField",
		"object.spec.containers.exists(i, c, has(c.nope))": "c.nope",
		// Macros chained after map keep its transform's type when it
		// resolves to one (#1429).
		"object.spec.containers.map(c, c).exists(c, c.notAField)": "c.notAField",
		"object.spec.containers.map(c, c).map(c, c.notAField)":    "c.notAField",
		"object.spec.containers.map(c, c)[0].notAField":           "object.spec.containers.map()[].notAField",
		"object.spec.containers.map(c, c.ports).all(p, p.nope)":   "p.nope",
		// An index into a message cannot be verified (#1429).
		"object['spec'].notAField":  "object[i]",
		"object.spec['containers']": "object.spec[i]",
		// Object construction verifies its fields; Object/OldObject alias
		// the roots (MutatingAdmissionPolicy apply configurations, #1429).
		"Object{spec: Object.spec{schedulingGroup: {podGroupName: 'x'}}}":                  "Object.spec{schedulingGroup}",
		"Object.spec{notAField: 1}":                                                        "Object.spec{notAField}",
		"Object.spec.containers{notAField: 'x'}":                                           "Object.spec.containers{notAField}",
		"OldObject{spec: OldObject.spec{volumes: [OldObject.spec.volumes{notAField: 1}]}}": "OldObject.spec.volumes{notAField}",
		// The three-argument map is (element, predicate, transform): its
		// predicate and transform read the element (#1518 audit).
		"object.spec.containers.map(c, c.nope, c.name)":              "c.nope",
		"object.spec.containers.map(c, true, c).all(d, d.notAField)": "d.notAField",
		// cel.bind results and map transforms resolve like groupings,
		// conditionals included (#1518 audit).
		"cel.bind(s, object.spec, true ? s : s).schedulingGroup":                   "cel.bind:s ?: s.schedulingGroup",
		"object.spec.containers.map(c, c.name == 'x' ? c : c).all(d, d.notAField)": "d.notAField",
		"cel.bind(s, object.spec, (s.hostNetwork ? s : s).schedulingGroup)":        "(s ?: s).schedulingGroup",
		// A construction has the constructed type; an optional field
		// initializer ?field names field (#1518 audit).
		"cel.bind(s, Object.spec{}, s.schedulingGroup)":       "s.schedulingGroup",
		"Object.spec{hostname: 'x'}.schedulingGroup":          "Object.spec{}.schedulingGroup",
		"Object.spec{?schedulingGroup: optional.of(1)}":       "Object.spec{schedulingGroup}",
		"Object.spec.containers{?notAField: optional.none()}": "Object.spec.containers{notAField}",
		// Unwrapping an optional keeps its type (#1518 audit).
		"object.spec.?containers.value()[0].notAField":     "object.spec.containers.value()[].notAField",
		"object.spec.?containers.orValue([])[0].notAField": "object.spec.containers.orValue()[].notAField",
		"object.spec.?os.value().notAField":                "object.spec.os.value().notAField",
	} {
		got := Check(expression, pod)
		if !slices.ContainsFunc(got, func(p string) bool { return strings.HasPrefix(p, want+":") }) {
			t.Errorf("%s: want a problem for %s, got %v", expression, want, got)
		}
	}
	got := Check("object.spec.template.spec.schedulingGroup == oldObject.spec.template.spec.containers[1].nope", deployment)
	if len(got) != 2 || !strings.HasPrefix(got[0], "object.spec.template.spec.schedulingGroup: PodSpec has no field schedulingGroup in k8s.io/api v0.") ||
		!strings.HasPrefix(got[1], "oldObject.spec.template.spec.containers[].nope: Container has no field nope") {
		t.Fatalf("deployment selectors: %v", got)
	}
}

func TestCheckAdmitsFloorFieldsAndUntypedReads(t *testing.T) {
	for _, expression := range []string{
		"!has(dyn(object.spec).schedulingGroup) && (!has(dyn(object.spec).evictionResponders) || dyn(object.spec).evictionResponders.size() == 0)",
		"object.spec.containers.all(c, c.name != '' && c.securityContext.runAsNonRoot && c.restartPolicyRules.size() == 0)",
		"object.spec.volumes.all(v, has(v.emptyDir) && has(dyn(v.emptyDir).sizeLimit) && dyn(v.emptyDir).sizeLimit == '16Mi')",
		"object.spec.nodeSelector.notAField == 'x' && object.spec.nodeSelector['y'] == 'z'",          // map keys
		"object.metadata.labels.anything && object.status.phase == 'Running' && variables.nope.nope", // not PodSpec
		"'object.spec.schedulingGroup' == \"object.spec.nope\" && r'object.spec.x\\' == '''object.spec.y'''",
		"object.spec.volumes.filter(v, has(v.emptyDir)).map(v, v.name).exists(n, n.nope)",                   // map results are untyped here
		"(object.spec.hostNetwork || false) && (1 + 2) > 0 && (dyn(object.spec)).schedulingGroup == 1",      // function results are untyped here
		"object.spec.hostnameOverride == oldObject.spec.hostnameOverride && object.spec.os.name == 'linux'", // 1.34 fields
		"object.spec.terminationGracePeriodSeconds <= 1.5e3 && object.spec.priority == 0u",
		// Optional selection of a floor field stays typed (#1429).
		"object.spec.?containers[?0].name == 'x' && object.spec.?hostname == 'n'",
		// A conditional whose arms share a type stays typed (#1429).
		"(object.spec.hostNetwork ? object : oldObject).spec.hostIPC && (object.spec.hostIPC ? object.spec : oldObject.spec).hostname == 'h'",
		// An arm of unverifiable type keeps the conditional unverifiable,
		// like dyn(...).
		"(object.spec.hostNetwork ? dyn(object.spec) : oldObject.spec).schedulingGroup == 1",
		// cel.bind of an unverifiable initializer binds an unverifiable
		// variable, like dyn(...); a map literal is not construction.
		"cel.bind(s, dyn(object.spec), s.schedulingGroup == 1) && 'x' in {'a': 1, 'b': 2}",
		// The two-variable form on a floor field, and a construction whose
		// fields are all verifiable (#1429).
		"object.spec.containers.all(i, c, i >= 0 && c.name != '') && object.spec.volumes.exists(i, v, i == 0 || has(v.emptyDir))",
		"Object{spec: Object.spec{containers: [Object.spec.containers{name: 'x', image: object.spec.hostname}]}}",
		"JSONPatch{op: 'add', path: '/spec/x', value: object.spec.hostname} && Object{metadata: {'a': 'b'}, spec: {}}",
		// map of unverifiable elements stays unverifiable.
		"object.spec.containers.map(c, c.name).exists(n, n == 'x') && object.spec.containers.map(c, dyn(c)).exists(n, n.x)",
		// The three-argument map binds only its element (#1518 audit).
		"object.spec.containers.map(c, true, c.name) == ['a'] && object.spec.containers.map(c, c.name != '', c).exists(d, d.name == 'x')",
		// Conditional bind results and map transforms of one type, optional
		// unwrapping and optional initializers of floor fields stay typed.
		"cel.bind(s, object.spec, true ? s : s).hostname == 'h' && object.spec.containers.map(c, c.name == 'x' ? c : c).all(d, d.name != '')",
		"cel.bind(s, Object.spec{}, s.hostname == '') && Object.spec{?hostname: optional.of('h')} != Object.spec{}",
		"object.spec.?containers.value()[0].name == 'x' && object.spec.?os.orValue(object.spec.os).name == 'linux' && object.spec.?os.hasValue()",
	} {
		if got := Check(expression, pod); len(got) != 0 {
			t.Errorf("%s: %v", expression, got)
		}
	}
	if got := Check("object.spec.replicas == 1 && object.spec.template.spec.hostIPC && object.spec.template.metadata.labels.x == 'y'", deployment); len(got) != 0 {
		t.Fatal(got)
	}
}

// A policy variable the caller knows the type of binds through a dotted
// roots key (variables.NAME, #1429).
func TestCheckFollowsBoundVariableTypes(t *testing.T) {
	roots := map[string]string{"object": "PodSpec", "oldObject": "PodSpec",
		"variables.old": "PodSpec", "variables.items": "[]Container", "variables.phase": ""}
	for expression, want := range map[string]string{
		"variables.old.schedulingGroup":       "variables.old.schedulingGroup",
		"variables.items.all(c, c.notAField)": "c.notAField",
		"variables.old['spec']":               "variables.old[i]",
		"variables.items{notAField: 1}":       "variables.items{notAField}",
	} {
		got := Check(expression, roots)
		if !slices.ContainsFunc(got, func(p string) bool { return strings.HasPrefix(p, want+":") }) {
			t.Errorf("%s: want a problem for %s, got %v", expression, want, got)
		}
	}
	for _, expression := range []string{
		"variables.old.hostname == 'x' && variables.items.exists(c, c.name == 'a')",
		"variables.phase.anything || variables.unknown.nope", // untyped or unbound
	} {
		if got := Check(expression, roots); len(got) != 0 {
			t.Errorf("%s: %v", expression, got)
		}
	}
}

func TestTyped(t *testing.T) {
	if !Typed("PodSpec", "hostnameOverride") || !Typed("Container", "restartPolicyRules") || !Typed("PodSpec", "resources") {
		t.Fatal("Kubernetes 1.34 PodSpec fields are not typed")
	}
	// Newer than 1.34, or retired before it.
	for _, field := range []string{"schedulingGroup", "evictionResponders", "workloadRef"} {
		if Typed("PodSpec", field) {
			t.Fatalf("PodSpec.%s is typed", field)
		}
	}
	// In the API, but dropped by the API server's CEL types (observed on
	// kind 1.34, 1.35 and 1.36 servers): a Quantity, or a map of them.
	for typ, field := range map[string]string{"PodSpec": "overhead", "EmptyDirVolumeSource": "sizeLimit", "ResourceRequirements": "limits", "PodResources": "requests", "ResourceFieldSelector": "divisor"} {
		if Typed(typ, field) {
			t.Errorf("%s.%s is typed", typ, field)
		}
	}
}

// CEL's lexer hides a line comment (// to the end of the line, outside a
// string literal), so it must not break type propagation nor be read as
// code (#1518 audit). Each refused expression has an admitted twin that
// reads a floor field instead.
func TestCheckSkipsLineComments(t *testing.T) {
	for _, tc := range []struct{ refused, want, admitted string }{
		{
			"cel.bind(s, object.spec, true ? // identity\n  s : s).schedulingGroup",
			"cel.bind:s ?: s.schedulingGroup",
			"cel.bind(s, object.spec, true ? // identity\n  s : s).hostname == 'h'",
		},
		{
			"object.spec.containers.map(c, c.name == 'x' ? // transform\n c : c).all(d, d.notAField)",
			"d.notAField",
			"object.spec.containers.map(c, c.name == 'x' ? // transform\n c : c).all(d, d.name != '')",
		},
		{
			"object.spec.?os.value( // unwrap\n).notAField",
			"object.spec.os.value().notAField",
			"object.spec.?os.value( // unwrap\n).name == 'linux'",
		},
		{
			"Object.spec{ // optional\n?schedulingGroup: optional.of(1)}",
			"Object.spec{schedulingGroup}",
			"Object.spec{ // optional\n?hostname: optional.of('h')} != Object.spec{}",
		},
		{
			"object.spec.containers.map(c, true, // transform\nc).all(d, d.notAField)",
			"d.notAField",
			"object.spec.containers.map(c, true, // transform\nc).all(d, d.name != '')",
		},
		{
			"cel.bind(s, Object.spec{} // construction\n, s.schedulingGroup)",
			"s.schedulingGroup",
			"cel.bind(s, Object.spec{} // construction\n, s.hostname == '')",
		},
		// A comment at the end of the source, with no newline.
		{
			"object.spec.schedulingGroup // trailing",
			"object.spec.schedulingGroup",
			"object.spec.hostNetwork // object.spec.schedulingGroup",
		},
		// // inside a string literal of any form is text, not a comment:
		// the selector after it is still read.
		{
			"'a//b' == 'x' && object.spec.schedulingGroup",
			"object.spec.schedulingGroup",
			"'a//b' == 'x' && object.spec.hostname == 'h'",
		},
		{
			"\"//\" == '''x // y''' && \"\"\"//\"\"\" == '' && object.spec.schedulingGroup",
			"object.spec.schedulingGroup",
			"\"//\" == '''x // y\nz''' && \"\"\"//\"\"\" == '' && object.spec.hostname == 'h'",
		},
		{
			"r'C:\\// x' == R\"//\" && b'//' == br'\\//' && object.spec.schedulingGroup",
			"object.spec.schedulingGroup",
			"r'C:\\// x' == R\"//\" && b'//' == BR'\\//' && object.spec.hostname == 'h'",
		},
		// An escaped quote does not end a non-raw literal.
		{
			"'it\\'s // here' == '' && object.spec.schedulingGroup",
			"object.spec.schedulingGroup",
			"'it\\'s // here' == '' && object.spec.hostname == 'h'",
		},
	} {
		got := Check(tc.refused, pod)
		if !slices.ContainsFunc(got, func(p string) bool { return strings.HasPrefix(p, tc.want+":") }) {
			t.Errorf("%q: want a problem for %s, got %v", tc.refused, tc.want, got)
		}
		if got := Check(tc.admitted, pod); len(got) != 0 {
			t.Errorf("%q: %v", tc.admitted, got)
		}
	}
	// A comment hides what follows it on its line, a selector included.
	if got := Check("object.spec.hostname == 'h' // && object.spec.schedulingGroup\n&& object.spec.hostNetwork", pod); len(got) != 0 {
		t.Errorf("commented selector: %v", got)
	}
}

// celParse fails the test when expression is not valid CEL, so a case
// proves the tokenizer, not a syntax error, is what admits or refuses it.
func celParse(t *testing.T, expression string, escapes bool) {
	t.Helper()
	p, err := parser.NewParser(parser.EnableOptionalSyntax(true), parser.EnableIdentEscapeSyntax(escapes))
	if err != nil {
		t.Fatal(err)
	}
	if _, iss := p.Parse(common.NewTextSource(expression)); len(iss.GetErrors()) != 0 {
		t.Fatalf("%q does not parse: %s", expression, iss.ToDisplayString())
	}
}

func checkPair(t *testing.T, refused, want, admitted string, escapes bool) {
	t.Helper()
	celParse(t, refused, escapes)
	celParse(t, admitted, escapes)
	got := Check(refused, pod)
	if !slices.ContainsFunc(got, func(p string) bool { return strings.HasPrefix(p, want+":") }) {
		t.Errorf("%q: want a problem for %s, got %v", refused, want, got)
	}
	if got := Check(admitted, pod); len(got) != 0 {
		t.Errorf("%q: %v", admitted, got)
	}
}

// The tokenizer hides exactly CEL.g4's WHITESPACE set (tab, space, CR, LF,
// form feed), with or without a comment before it (#1518 audit).
func TestCheckSkipsEveryCELWhitespace(t *testing.T) {
	for _, ws := range []string{"\t", " ", "\r", "\n", "\f", "\r\n", " \f\t"} {
		for _, form := range []string{
			"has(object.spec.%s%s)",
			"has(object.spec%s.%s)",
			"has(object.spec.// note\n%s%s)",
			"has(object.spec.// note\r\n%s%s)",
		} {
			before, after, _ := strings.Cut(form, "%s")
			pair := func(field string) string { return before + ws + strings.Replace(after, "%s", field, 1) }
			checkPair(t, pair("schedulingGroup"), "object.spec.schedulingGroup", pair("hostname"), false)
		}
	}
}

// COMMENT is '//' (~'\n')*: a lone CR does not end it, so what follows on
// the same LF-terminated line stays hidden (#1518 audit).
func TestCheckCommentEndsOnlyAtLineFeed(t *testing.T) {
	checkPair(t,
		"object.spec.hostname == 'h' // x\r\n&& has(object.spec.schedulingGroup)",
		"object.spec.schedulingGroup",
		"object.spec.hostname == 'h' // x\r&& has(object.spec.schedulingGroup)",
		false)
	checkPair(t,
		"// a\r// b\r\nhas(object.spec.schedulingGroup)",
		"object.spec.schedulingGroup",
		"// a\r has(object.spec.schedulingGroup)\nhas(object.spec.hostname)",
		false)
}

// A raw backslash right before the closing quote does not escape it in a
// raw literal of any prefix case, so the selector after it is still read
// (#1518 audit); dropping "br" from isStringPrefix fails these.
func TestCheckRawLiteralEndsAtBackslashQuote(t *testing.T) {
	for _, prefix := range []string{"br", "bR", "Br", "BR", "r", "R"} {
		for _, q := range []string{"'", "\""} {
			pair := func(field string) string {
				return prefix + q + "//\\" + q + " == " + prefix + q + "x" + q + " && has(object.spec." + field + ")"
			}
			checkPair(t, pair("schedulingGroup"), "object.spec.schedulingGroup", pair("hostname"), false)
		}
	}
}

// A backtick-escaped field (ESC_IDENTIFIER) is checked by its name, and
// "//" inside it is not a comment. Kubernetes does not enable the syntax
// today; the floor still reads it (#1518 audit).
func TestCheckEscapedIdentifier(t *testing.T) {
	checkPair(t, "has(object.spec.`schedulingGroup`)", "object.spec.schedulingGroup", "has(object.spec.`hostname`)", true)
	checkPair(t, "has(object.spec.?`schedulingGroup`)", "object.spec.schedulingGroup", "has(object.spec.?`hostname`)", true)
	checkPair(t,
		"object.spec.`x//y` == 1 && has(object.spec.schedulingGroup)",
		"object.spec.x//y",
		"object.spec.`hostname` == 'h' // `x//y`\n&& has(object.spec.hostIPC)",
		true)
	if got := Check("object.spec.`x//y` == 1 && has(object.spec.schedulingGroup)", pod); !slices.ContainsFunc(got, func(p string) bool {
		return strings.HasPrefix(p, "object.spec.schedulingGroup:")
	}) {
		t.Errorf("selector after an escaped identifier: %v", got)
	}
}
