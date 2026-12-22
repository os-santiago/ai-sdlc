package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/checkretry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
)

// Issue #1589 audit, finding 1: at the adapter boundary a listing that
// fails (here an unusable gate client, as a timeout does) or a policy that
// cannot be read returns an empty classification with ErrUnavailable: no
// completion time and no checks digest. The merge controller therefore
// never takes its windows from it (mergegate.Observation.FailedAt), and a
// classification read after a listing is bound to that listing's digest,
// also with an error.
func TestInfraAdapterCarriesNoTimeWithoutAListing(t *testing.T) {
	e := mergegate.Expected{Repository: "os-santiago/homedir", PullRequest: 42, HeadSHA: strings.Repeat("a", 40)}
	for name, policy := range map[string]func() (mergegate.Policy, error){
		"listing-failed":     func() (mergegate.Policy, error) { return mergegate.PilotPolicy(), nil },
		"policy-unavailable": func() (mergegate.Policy, error) { return mergegate.Policy{}, errors.New("unavailable") },
	} {
		g := gateInfraRetry{policy: policy}
		for scope, classify := range map[string]func(context.Context, mergegate.Expected) (checkretry.Classification, error){"required": g.Classify, "non-required": g.ClassifyNonRequired} {
			cls, err := classify(context.Background(), e)
			if !errors.Is(err, checkretry.ErrUnavailable) || !cls.CompletedAt.IsZero() || cls.ChecksSHA256 != "" || cls.Signature != "" {
				t.Fatal(name, scope, cls, err)
			}
		}
	}
	runs := []mergegate.FailedRun{{Context: "build", AppID: checkretry.ActionsAppID, ID: 7, CompletedAt: time.Now()}}
	if cls, err := classified(context.Background(), nil, e, runs, strings.Repeat("b", 64)); !errors.Is(err, checkretry.ErrUnavailable) || cls.ChecksSHA256 != strings.Repeat("b", 64) {
		t.Fatal("a failed classification is not bound to its listing", cls, err)
	}
}
