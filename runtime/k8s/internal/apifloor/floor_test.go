package apifloor

import (
	"slices"
	"strings"
	"testing"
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
	} {
		if got := Check(expression, pod); len(got) != 0 {
			t.Errorf("%s: %v", expression, got)
		}
	}
	if got := Check("object.spec.replicas == 1 && object.spec.template.spec.hostIPC && object.spec.template.metadata.labels.x == 'y'", deployment); len(got) != 0 {
		t.Fatal(got)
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
