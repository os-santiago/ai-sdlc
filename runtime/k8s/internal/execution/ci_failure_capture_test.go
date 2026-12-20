package execution_test

import (
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// A CI-failure repair round's child captures its repaired candidate when its
// generator declares the failed check addressed (issue #964): the journaled
// declaration names the round's CHECK_ item (migration 0087), exactly as an
// external review child's names its PRRT_ threads. Before 0087 the
// execution_candidates check admitted only PRRT_ IDs, the capture failed and
// the round expired as required-check-failed.
func TestCIFailureRoundCapturesADeclaredCheckItem(t *testing.T) {
	const check = "CHECK_0123456789abcdef01234567"
	items := []externalreview.Item{{Thread: check, Path: externalAllowedPath, Line: 3, Text: `Required check "build" concluded "failure" on the pull request head.`}}
	if externalreview.ItemsKind(items) != "check" {
		t.Fatal("fixture is not a check round")
	}
	own, e := externalreview.EncodeItems(items)
	if e != nil {
		t.Fatal(e)
	}
	for name, addressed := range map[string]string{"declared": `["` + check + `"]`, "not declared": `[]`} {
		t.Run(name, func(t *testing.T) {
			f := execution.NewRepairFixtureForTest(t, false)
			child := deriveExternalChildItems(t, f, 15*time.Minute, nil, items)
			if e := deliverExecution(t, f, child.command); e != nil {
				t.Fatal(e)
			}
			l, bundle, scope, pod := startExternalChild(t, f, child)
			if reason := externalModelCall(t, f, scope, pod, 1); reason != "reserved" {
				t.Fatal(reason)
			}
			bundle.Files = append(bundle.Files, workspacebundle.File{Path: externalAllowedPath, Mode: 0644, Data: []byte("export const repaired = true;\n")})
			exported := exportExternal(t, l, pod, bundle)
			if e := execution.CaptureDeclaredForTest(t, l, exported, &store.ExternalReviewDeclaration{Items: own, Addressed: addressed}); e != nil {
				t.Fatal("the check round's declaration was refused:", e)
			}
			var journaled string
			if e := f.Admin.Pool.QueryRow(`SELECT external_review_addressed FROM execution_candidates WHERE request_id=$1`, child.command.ID()).Scan(&journaled); e != nil || journaled != addressed {
				t.Fatal("declaration not journaled", journaled, e)
			}
		})
	}
}
