package repositorytests

import (
	"testing"
)

// The candidate run that produces a failure summary (summarize) mounts
// nothing secret: no Secret or projected volume (so no service account token,
// which automountServiceAccountToken false also withholds), no envFrom, no
// service links and no host namespaces. Its volumes are empty directories,
// the immutable settings ConfigMap (manifest data, whose secret-named env
// values the summary filter drops), the pod's own UID through the downward
// API and, only with dependencies, the read-only sealed cache. The only
// environment variable is the transfer sidecar's POD_UID.
// docs/operations/verification-repair.md records this as the security
// evidence for feeding the summary back to a repair.
func TestSummarizingPodMountsNothingSecret(t *testing.T) {
	p := testPod()
	p.Run, p.Summarize = RunCandidate, true
	p.Verification.Result.JUnitPath = "report.xml"
	w, err := CompilePod(p)
	if err != nil {
		t.Fatal(err)
	}
	spec := w.Pod["spec"].(map[string]any)
	if spec["automountServiceAccountToken"] != false || spec["enableServiceLinks"] != false || spec["hostNetwork"] != false || spec["hostPID"] != false || spec["hostIPC"] != false {
		t.Fatal("pod spec", spec)
	}
	if _, ok := spec["serviceAccountName"]; ok {
		t.Fatal("service account named")
	}
	allowed := map[string]bool{"emptyDir": true, "configMap": true, "downwardAPI": true, "persistentVolumeClaim": true}
	for _, v := range spec["volumes"].([]any) {
		volume := v.(map[string]any)
		for key := range volume {
			if key != "name" && !allowed[key] {
				t.Fatal("volume source", key, volume)
			}
		}
		if d, ok := volume["downwardAPI"].(map[string]any); ok {
			for _, item := range d["items"].([]any) {
				if item.(map[string]any)["fieldRef"].(map[string]any)["fieldPath"] != "metadata.uid" {
					t.Fatal("downward API exposes more than the pod UID", item)
				}
			}
		}
	}
	containers := append(append([]any{}, spec["initContainers"].([]any)...), spec["containers"].([]any)...)
	for _, c := range containers {
		container := c.(map[string]any)
		if _, ok := container["envFrom"]; ok {
			t.Fatal("envFrom", container["name"])
		}
		for _, e := range asList(container["env"]) {
			env := e.(map[string]any)
			if env["name"] != "POD_UID" || container["name"] != "transfer" {
				t.Fatal("environment", container["name"], env)
			}
			if from, ok := env["valueFrom"].(map[string]any); ok {
				if _, secret := from["secretKeyRef"]; secret {
					t.Fatal("secret env", env)
				}
			}
		}
	}
}

func asList(v any) []any {
	list, _ := v.([]any)
	return list
}
