package execution_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/execution"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergeflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergewriter"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/publicationflow"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/verification"
)

type mergeGatesFunc func(context.Context, mergegate.Expected, mergegate.Policy) (mergegate.Observation, error)

func (f mergeGatesFunc) Collect(c context.Context, e mergegate.Expected, p mergegate.Policy) (mergegate.Observation, error) {
	return f(c, e, p)
}

type mergeWriterFunc func(context.Context, mergegate.Expected, int, mergewriter.Fence) (mergewriter.Receipt, error)

func (f mergeWriterFunc) Merge(c context.Context, e mergegate.Expected, n int, g mergewriter.Fence) (mergewriter.Receipt, error) {
	return f(c, e, n, g)
}
func TestMergeControllerActualJournalAndSyntheticForge(t *testing.T) {
	for _, scenario := range []string{"success", "checks-pending", "review-threads", "changed-checks", "changed-profile", "revoked", "lost-write", "wrong-tree", "wrong-head", "issue-revoked", "wrong-profile", "expired-publication"} {
		t.Run(scenario, func(t *testing.T) {
			var lifetime []time.Duration
			if scenario == "expired-publication" {
				lifetime = []time.Duration{6 * time.Second}
			}
			f := execution.NewPublishedMergeTestFixture(t, lifetime...)
			ctx := context.Background()
			if scenario == "issue-revoked" {
				if _, e := f.Admin.Pool.Exec(`UPDATE work_items SET status='blocked'`); e != nil {
					t.Fatal(e)
				}
			}
			if scenario == "wrong-profile" {
				f.Profile = strings.Repeat("f", 64)
			}
			if scenario == "expired-publication" {
				fact, e := f.DB.ReadPublishedRecord(ctx, f.PublicationID)
				if e != nil {
					t.Fatal(e)
				}
				time.Sleep(time.Until(fact.AuthorityExpiresAt.Add(20 * time.Millisecond)))
			}
			writes, observations := 0, 0
			r := mergeflow.Runtime{DB: f.DB, Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil }, Review: func() (publicationflow.ReviewPolicy, error) {
				return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
			}, Identity: func() (authority.Identity, error) { return f.Identity, nil }, GatePolicy: func(string) (mergegate.Policy, error) { return mergegate.PilotPolicy(), nil }}
			r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
				observations++
				if scenario == "changed-profile" {
					f.Profile = strings.Repeat("f", 64)
				}
				o := mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: strings.Repeat("b", 64), ReviewsSHA256: strings.Repeat("c", 64), Ready: true, Reasons: []string{}, ObservedAt: time.Now()}
				if scenario == "checks-pending" {
					o.Ready = false
					o.Reasons = []string{"checks-not-passed"}
				}
				if scenario == "review-threads" {
					o.Ready = false
					o.Reasons = []string{"native-merge-not-ready", "review-threads-unresolved"}
					o.UnresolvedThreads = 1
				}
				if scenario == "changed-checks" && observations > 1 {
					o.ChecksSHA256 = strings.Repeat("d", 64)
				}
				return o, nil
			})
			r.Writer = mergeWriterFunc(func(ctx context.Context, e mergegate.Expected, issue int, fence mergewriter.Fence) (mergewriter.Receipt, error) {
				if issue != 3 {
					t.Error("wrong issue")
				}
				if fence(ctx, strings.Repeat("f", 64)) != nil {
					return mergewriter.Receipt{}, errors.New("presend denied")
				}
				writes++
				if scenario == "lost-write" {
					return mergewriter.Receipt{}, errors.New("lost response")
				}
				if scenario == "revoked" {
					f.Policy.Freeze = true
				}
				if fence(ctx, strings.Repeat("f", 64)) != nil {
					return mergewriter.Receipt{}, errors.New("postsend denied")
				}
				receipt := mergewriter.Receipt{Version: "ai-sdlc.merge-receipt/v1", CommitSHA: strings.Repeat("d", 40), HeadSHA: e.HeadSHA, BaseSHA: e.BaseSHA, TreeSHA: e.TreeSHA, PullRequest: e.PullRequest}
				if scenario == "wrong-head" {
					receipt.HeadSHA = strings.Repeat("f", 40)
				}
				if scenario == "wrong-tree" {
					receipt.TreeSHA = strings.Repeat("e", 40)
				}
				return receipt, nil
			})
			var waits []mergeflow.Wait
			r.Waiting = func(w mergeflow.Wait) { waits = append(waits, w) }
			state, e := r.PollOnce(ctx)
			if (scenario == "checks-pending" || scenario == "review-threads") != (len(waits) == 1) {
				t.Fatal("wait report", scenario, waits)
			}
			if scenario == "success" || scenario == "expired-publication" {
				if e != nil || state != "merge-complete" || writes != 1 {
					t.Fatal(state, e, writes)
				}
				var id string
				if f.Admin.Pool.QueryRow(`SELECT merge_id FROM merged_records`).Scan(&id) != nil {
					t.Fatal("missing merge fact")
				}
				if _, e = f.DB.ReadMergedRecord(ctx, id); e != nil {
					t.Fatal(e)
				}
			} else if scenario == "issue-revoked" || scenario == "wrong-profile" {
				if e != nil || state != "" || writes != 0 || observations != 0 {
					t.Fatal("obsolete fact acquired authority", state, e, writes, observations)
				}
			} else if scenario == "checks-pending" {
				if e != nil || state != "merge-waiting-for-checks" || writes != 0 {
					t.Fatal(state, e, writes)
				}
				var n int
				if f.Admin.Pool.QueryRow(`SELECT count(*) FROM merge_requests`).Scan(&n) != nil || n != 0 {
					t.Fatal("CI wait acquired authority")
				}
			} else if scenario == "review-threads" {
				// The only blocker is a review thread: the state names it, not CI.
				if e != nil || state != "merge-waiting-for-review-threads" || writes != 0 {
					t.Fatal(state, e, writes)
				}
				w := waits[0]
				if w.State != state || w.PullRequest < 1 || strings.Join(w.Reasons, ",") != "review-threads-unresolved,native-merge-not-ready" || w.UnresolvedThreads != 1 {
					t.Fatal("wait report", w)
				}
				var n int
				if f.Admin.Pool.QueryRow(`SELECT count(*) FROM merge_requests`).Scan(&n) != nil || n != 0 {
					t.Fatal("review wait acquired authority")
				}
			} else {
				if e == nil {
					t.Fatal("unsafe merge accepted")
				}
				var n int
				if f.Admin.Pool.QueryRow(`SELECT count(*) FROM merged_records`).Scan(&n) != nil || n != 0 {
					t.Fatal("unsafe terminal fact")
				}
			}
			if (scenario == "changed-checks" || scenario == "changed-profile" || scenario == "issue-revoked" || scenario == "wrong-profile") && writes != 0 {
				t.Fatal("rejected authority caused a write")
			}
			before := writes
			_, _ = r.PollOnce(ctx)
			if writes != before {
				t.Fatal("merge replayed")
			}
		})
	}
}

func TestInstalledMergePrivilegesAndAuthoritySelection(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	if id, e := f.DB.NextMergePublication(ctx, mergeSelection(f)); e != nil || id != f.PublicationID {
		t.Fatal("installed selection", id, e)
	}
	changed := f.Policy
	changed.Freeze = true
	changedSelection := mergeSelection(f)
	changedSelection.AuthorityRevision = changed.Revision()
	if id, e := f.DB.NextMergePublication(ctx, changedSelection); e != nil || id != "" {
		t.Fatal("old policy publication remained selectable", id, e)
	}
	for _, query := range []string{
		`UPDATE merge_requests SET payload='changed' WHERE false`,
		`UPDATE merge_requests SET expires_at=clock_timestamp() WHERE false`,
		`UPDATE merge_effects SET request_digest='changed' WHERE false`,
		`UPDATE merged_records SET proof='changed' WHERE false`,
		`DELETE FROM merged_records WHERE false`,
		`INSERT INTO merged_records(merged_at) SELECT clock_timestamp() WHERE false`,
	} {
		if _, e := f.DB.Pool.Exec(query); e == nil {
			t.Fatal("forbidden merge mutation", query)
		}
	}
	passwords := map[string]string{}
	for _, role := range []string{"intake", "admission-controller", "orchestrator", "worker", "verifier", "release-manager", "relay", "deployer", "build-controller"} {
		passwords[role] = strings.ReplaceAll(role, "-", "_") + strings.Repeat("q", 40)
	}
	if e := f.Admin.ProvisionRolesForCapabilities(ctx, passwords, "verification", true, true); e != nil {
		t.Fatal(e)
	}
	for _, query := range []string{`SELECT * FROM merge_requests`, `UPDATE merge_requests SET state='failed' WHERE false`, `INSERT INTO merge_effects(request_id,token,request_digest) SELECT 'a','b','c' WHERE false`} {
		if _, e := f.DB.Pool.Exec(query); e == nil {
			t.Fatal("merge permission survived disable", query)
		}
	}
	if e := f.Admin.ProvisionRolesForMerge(ctx, passwords, "verification", true, true, true); e != nil {
		t.Fatal(e)
	}
	if id, e := f.DB.NextMergePublication(ctx, mergeSelection(f)); e != nil || id != f.PublicationID {
		t.Fatal("fact lost during reactivation", e)
	}
}

func mergeSelection(f execution.PublishedMergeTestFixture) store.MergeSelection {
	return store.MergeSelection{AuthorityRevision: f.Policy.Revision(), IntakeConfiguration: f.Intake.Digest(), ExecutionProfile: f.Profile, ReviewProfile: f.ReviewProfile, ReviewConfiguration: f.ReviewConfiguration,
		RecipeRevision: verification.CurrentRecipeRevision(f.Policy.Repository)}
}

// A publication whose verification command was signed under an earlier
// recipe revision (for example before an upgrade added the candidate secret
// scan) can never pass the published-proof check. Selection skips it, so it
// cannot block later publications on every tick, and nothing is mutated.
func TestMergeSelectionSkipsAnEarlierRecipeRevision(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	selection := mergeSelection(f)
	if selection.RecipeRevision == "" {
		t.Fatal("fixture repository has no recipe")
	}
	if id, e := f.DB.NextMergePublication(ctx, selection); e != nil || id != f.PublicationID {
		t.Fatal("current fact", id, e)
	}
	// The stored command was signed under the current revision: an upgraded
	// runtime with another current revision sees it as obsolete.
	upgraded := selection
	upgraded.RecipeRevision = strings.Repeat("e", 64)
	if id, e := f.DB.NextMergePublication(ctx, upgraded); e != nil || id != "" {
		t.Fatal("earlier recipe revision remained selectable", id, e)
	}
	// The same, from the stored side: a fact whose signed command names an
	// earlier revision is skipped by the current runtime.
	if _, e := f.Admin.Pool.Exec(`UPDATE verification_requests SET payload=convert_to(jsonb_set(convert_from(payload,'UTF8')::jsonb,'{recipeRevision}',to_jsonb($1::text))::text,'UTF8')
 WHERE id=(SELECT verification_id FROM publication_requests WHERE id=$2)`, strings.Repeat("d", 64), f.PublicationID); e != nil {
		t.Fatal(e)
	}
	if id, e := f.DB.NextMergePublication(ctx, selection); e != nil || id != "" {
		t.Fatal("fact signed under an earlier revision selected", id, e)
	}
	var facts, attempts int
	if f.Admin.Pool.QueryRow(`SELECT count(*) FROM published_records`).Scan(&facts) != nil || facts != 1 ||
		f.Admin.Pool.QueryRow(`SELECT count(*) FROM merge_requests`).Scan(&attempts) != nil || attempts != 0 {
		t.Fatal("selection changed historical facts or created authority", facts, attempts)
	}
	if _, e := f.DB.NextMergePublication(ctx, store.MergeSelection{AuthorityRevision: selection.AuthorityRevision, IntakeConfiguration: selection.IntakeConfiguration,
		ExecutionProfile: selection.ExecutionProfile, ReviewProfile: selection.ReviewProfile, ReviewConfiguration: selection.ReviewConfiguration}); e == nil {
		t.Fatal("a selection without a recipe revision was accepted")
	}
}

func TestMergeSelectionSkipsChangedConfigurationAndIssue(t *testing.T) {
	for _, change := range []string{"intake", "execution-profile", "review-profile", "review-configuration", "recipe-revision", "generation", "work-state"} {
		t.Run(change, func(t *testing.T) {
			f := execution.NewPublishedMergeTestFixture(t)
			ctx := context.Background()
			selection := mergeSelection(f)
			if id, e := f.DB.NextMergePublication(ctx, selection); e != nil || id != f.PublicationID {
				t.Fatal("current fact", id, e)
			}
			stale := strings.Repeat("f", 64)
			switch change {
			case "intake":
				selection.IntakeConfiguration = stale
			case "execution-profile":
				selection.ExecutionProfile = stale
			case "review-profile":
				selection.ReviewProfile = stale
			case "review-configuration":
				selection.ReviewConfiguration = stale
			case "recipe-revision":
				selection.RecipeRevision = stale
			case "generation":
				if _, e := f.Admin.Pool.Exec(`UPDATE intake_heads SET generation=generation+1`); e != nil {
					t.Fatal(e)
				}
			case "work-state":
				if _, e := f.Admin.Pool.Exec(`UPDATE work_items SET status='blocked'`); e != nil {
					t.Fatal(e)
				}
			}
			if id, e := f.DB.NextMergePublication(ctx, selection); e != nil || id != "" {
				t.Fatal("obsolete fact remained selectable", id, e)
			}
			var facts, attempts int
			if f.Admin.Pool.QueryRow(`SELECT count(*) FROM published_records`).Scan(&facts) != nil || facts != 1 {
				t.Fatal("historical fact lost")
			}
			if f.Admin.Pool.QueryRow(`SELECT count(*) FROM merge_requests`).Scan(&attempts) != nil || attempts != 0 {
				t.Fatal("selection created authority")
			}
		})
	}
}

// A manifest repository's pull request says "Closes #N", so GitHub closes the
// issue as part of the merge and the intake records the closure as a new
// generation. Before the merge request is sent that observation still stops
// the run; after it may have been sent it must neither misreport the merge as
// uncertain nor leave an incomplete effect that refuses every later claim.
func TestMergeClosingItsIssueFinishesOnlyAfterTheSend(t *testing.T) {
	for _, scenario := range []string{"before-send", "during-presend-gate", "after-send", "before-acknowledge", "before-finish"} {
		t.Run(scenario, func(t *testing.T) {
			f := execution.NewPublishedMergeTestFixture(t)
			ctx := context.Background()
			closed := false
			closeIssue := func() {
				if !closed {
					closed = true
					f.RecordClosedIssueGeneration(t)
				}
			}
			writes, observations := 0, 0
			r := mergeflow.Runtime{DB: f.DB, Policy: func() (authority.Policy, intake.Config, string, error) {
				if scenario == "before-finish" && !closed {
					var acknowledged bool
					if e := f.Admin.Pool.QueryRow(`SELECT EXISTS(SELECT 1 FROM merge_effects WHERE completed_at IS NOT NULL)`).Scan(&acknowledged); e != nil {
						t.Error(e)
					}
					if acknowledged {
						closeIssue()
					}
				}
				return f.Policy, f.Intake, f.Profile, nil
			}, Review: func() (publicationflow.ReviewPolicy, error) {
				return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
			}, Identity: func() (authority.Identity, error) { return f.Identity, nil }, GatePolicy: func(string) (mergegate.Policy, error) { return mergegate.PilotPolicy(), nil }}
			r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
				observations++
				if scenario == "during-presend-gate" && observations == 2 {
					closeIssue()
				}
				return mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: strings.Repeat("b", 64), ReviewsSHA256: strings.Repeat("c", 64), Ready: true, Reasons: []string{}, ObservedAt: time.Now()}, nil
			})
			r.Writer = mergeWriterFunc(func(ctx context.Context, e mergegate.Expected, _ int, fence mergewriter.Fence) (mergewriter.Receipt, error) {
				if scenario == "before-send" {
					closeIssue()
				}
				if fence(ctx, strings.Repeat("f", 64)) != nil {
					return mergewriter.Receipt{}, errors.New("presend denied")
				}
				writes++
				if scenario == "after-send" {
					closeIssue()
				}
				if fence(ctx, strings.Repeat("f", 64)) != nil {
					return mergewriter.Receipt{}, errors.New("postsend denied")
				}
				if scenario == "before-acknowledge" {
					closeIssue()
				}
				return mergewriter.Receipt{Version: "ai-sdlc.merge-receipt/v1", CommitSHA: strings.Repeat("d", 40), HeadSHA: e.HeadSHA, BaseSHA: e.BaseSHA, TreeSHA: e.TreeSHA, PullRequest: e.PullRequest}, nil
			})
			state, e := r.PollOnce(ctx)
			if !closed {
				t.Fatal("the closure was never recorded")
			}
			count := func(query string) int {
				t.Helper()
				var n int
				if err := f.Admin.Pool.QueryRow(query).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if scenario == "before-send" || scenario == "during-presend-gate" {
				if e == nil || state != "merge-stopped" || writes != 0 {
					t.Fatal("a closed issue was merged", state, e, writes)
				}
				if count(`SELECT count(*) FROM merged_records`) != 0 || count(`SELECT count(*) FROM merge_requests WHERE state='failed'`) != 1 || count(`SELECT count(*) FROM merge_effects WHERE completed_at IS NULL AND not_sent_at IS NULL`) != 0 {
					t.Fatal("pre-send stop left an unsafe journal")
				}
			} else {
				if e != nil || state != "merge-complete" || writes != 1 {
					t.Fatal("the merge closing its issue was not recorded", state, e, writes)
				}
				var id string
				if f.Admin.Pool.QueryRow(`SELECT merge_id FROM merged_records`).Scan(&id) != nil {
					t.Fatal("missing merge fact")
				}
				if _, e = f.DB.ReadMergedRecord(ctx, id); e != nil {
					t.Fatal(e)
				}
				if count(`SELECT count(*) FROM merge_requests WHERE state='merged'`) != 1 || count(`SELECT count(*) FROM merge_effects WHERE completed_at IS NOT NULL`) != 1 {
					t.Fatal("merge not terminal")
				}
			}
			// ClaimMerge refuses while any request is claimed or any failed request
			// holds an effect with no receipt and no not-sent seal.
			if count(`SELECT count(*) FROM merge_requests WHERE state='claimed'`) != 0 {
				t.Fatal("claim left open")
			}
			blocked, e := store.NewMergeJournal(f.DB, func() (authority.Policy, error) { return f.Policy, nil }).MergeBlocked(ctx)
			if e != nil || blocked {
				t.Fatal("later merges blocked", blocked, e)
			}
			before := writes
			if state, e = r.PollOnce(ctx); e != nil || state != "" || writes != before {
				t.Fatal("the next merge poll was refused or replayed", state, e, writes)
			}
		})
	}
}

// A closed pull request is parked, not an unavailable gate: it stops nothing,
// is not selected again until the park ends, and is then observed once more.
// The rotation still selects the only candidate when it was merely observed.
func TestMergeRotationParksAClosedPullRequest(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	now := time.Now()
	rotation := mergeflow.NewRotation(func() time.Time { return now })
	closed, observations := true, 0
	r := mergeflow.Runtime{DB: f.DB, Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil }, Review: func() (publicationflow.ReviewPolicy, error) {
		return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
	}, Identity: func() (authority.Identity, error) { return f.Identity, nil }, GatePolicy: func(string) (mergegate.Policy, error) { return mergegate.PilotPolicy(), nil }, Rotation: rotation}
	r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		observations++
		if closed {
			return mergegate.Observation{}, mergegate.ErrClosed
		}
		return mergegate.Observation{Expected: e, Ready: false, Reasons: []string{"checks-not-passed"}, ObservedAt: time.Now()}, nil
	})
	r.Writer = mergeWriterFunc(func(context.Context, mergegate.Expected, int, mergewriter.Fence) (mergewriter.Receipt, error) {
		t.Fatal("closed pull request reached the writer")
		return mergewriter.Receipt{}, nil
	})
	if state, e := r.PollOnce(ctx); e != nil || state != "merge-pull-request-closed" || observations != 1 {
		t.Fatal(state, e, observations)
	}
	if state, e := r.PollOnce(ctx); e != nil || state != "" || observations != 1 {
		t.Fatal("parked publication selected", state, e, observations)
	}
	now = now.Add(mergeflow.ParkFirst + time.Second)
	closed = false
	// Reopened: observed again, and as the only candidate it stays selectable
	// on every poll even though it was just observed.
	for i := 2; i <= 3; i++ {
		if state, e := r.PollOnce(ctx); e != nil || state != "merge-waiting-for-checks" || observations != i {
			t.Fatal("reopened publication", state, e, observations)
		}
	}
	var n int
	if f.Admin.Pool.QueryRow(`SELECT count(*) FROM merge_requests`).Scan(&n) != nil || n != 0 {
		t.Fatal("a closed pull request acquired authority")
	}
}

// The store refuses a rotation it cannot bound or that names anything but
// publication IDs, and excludes parked publications.
func TestMergeRotationSelectionIsBounded(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	selection := mergeSelection(f)
	// The cursor wraps around: the publication just selected is selected
	// again when it is the only one, and an unknown cursor is ignored.
	if id, e := f.DB.NextRotatedMergePublication(ctx, selection, store.MergeRotation{After: f.PublicationID}); e != nil || id != f.PublicationID {
		t.Fatal("cursor did not wrap around", id, e)
	}
	if id, e := f.DB.NextRotatedMergePublication(ctx, selection, store.MergeRotation{After: "publication-" + strings.Repeat("f", 64)}); e != nil || id != f.PublicationID {
		t.Fatal("unknown cursor not ignored", id, e)
	}
	if id, e := f.DB.NextRotatedMergePublication(ctx, selection, store.MergeRotation{Parked: []string{f.PublicationID}}); e != nil || id != "" {
		t.Fatal("parked publication selected", id, e)
	}
	for _, bad := range []store.MergeRotation{
		{After: "publication-x'); DROP TABLE merge_requests; --"},
		{Parked: []string{"{" + f.PublicationID + "}"}},
		{Parked: manyPublicationIDs(store.MaxMergeRotation + 1)},
	} {
		if _, e := f.DB.NextRotatedMergePublication(ctx, selection, bad); e == nil {
			t.Fatal("unbounded rotation accepted", bad.After, bad.Parked)
		}
	}
}

// A pre-send gate re-observation that finds a review thread replaces the
// publication's recorded wait: the queue-time observation was ready, but the
// wait metrics count the thread the run stopped on.
func TestMergeRotationRecordsThePreSendWait(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	rotation := mergeflow.NewRotation(nil)
	observations := 0
	r := mergeflow.Runtime{DB: f.DB, Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil }, Review: func() (publicationflow.ReviewPolicy, error) {
		return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
	}, Identity: func() (authority.Identity, error) { return f.Identity, nil }, GatePolicy: func(string) (mergegate.Policy, error) { return mergegate.PilotPolicy(), nil }, Rotation: rotation}
	r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		observations++
		o := mergegate.Observation{Expected: e, PolicySHA256: strings.Repeat("a", 64), ChecksSHA256: strings.Repeat("b", 64), ReviewsSHA256: strings.Repeat("c", 64), Ready: true, Reasons: []string{}, ObservedAt: time.Now()}
		if observations > 1 {
			o.Ready, o.Reasons, o.UnresolvedThreads, o.ReviewsSHA256 = false, []string{"native-merge-not-ready", "review-threads-unresolved"}, 1, strings.Repeat("d", 64)
		}
		return o, nil
	})
	r.Writer = mergeWriterFunc(func(ctx context.Context, e mergegate.Expected, _ int, fence mergewriter.Fence) (mergewriter.Receipt, error) {
		if fence(ctx, strings.Repeat("f", 64)) != nil {
			return mergewriter.Receipt{}, errors.New("presend denied")
		}
		t.Fatal("a thread that appeared before the send reached the forge")
		return mergewriter.Receipt{}, nil
	})
	state, e := r.PollOnce(ctx)
	if state != "merge-stopped" || mergeflow.DiagnosticStage(e) != "gate-review-threads-unresolved" || observations != 2 {
		t.Fatal(state, e, observations)
	}
	w := rotation.Waits()
	if w.Reasons["review-threads-unresolved"] != 1 || w.UnresolvedThreads != 1 {
		t.Fatal("pre-send wait not recorded", w)
	}
}

func manyPublicationIDs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("publication-%064x", i+1)
	}
	return out
}

// The rotation's recorded wait follows each gate observation of the selected
// publication: a wait is recorded, a poll whose gate could not be observed
// keeps it, and a pull request merged outside the controller clears it and is
// parked, so the next poll does not observe it.
func TestMergeRotationKeepsWaitsAndParksMergedOutside(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	now := time.Now()
	rotation := mergeflow.NewRotation(func() time.Time { return now })
	step, observations := "wait", 0
	r := mergeflow.Runtime{DB: f.DB, Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil }, Review: func() (publicationflow.ReviewPolicy, error) {
		return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
	}, Identity: func() (authority.Identity, error) { return f.Identity, nil }, GatePolicy: func(string) (mergegate.Policy, error) { return mergegate.PilotPolicy(), nil }, Rotation: rotation}
	r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		observations++
		switch step {
		case "unavailable":
			return mergegate.Observation{}, mergegate.ErrGate
		case "merged-outside":
			return mergegate.Observation{}, mergegate.ErrMergedOutside
		}
		return mergegate.Observation{Expected: e, Reasons: []string{"native-merge-not-ready", "review-threads-unresolved"}, UnresolvedThreads: 2, ObservedAt: time.Now()}, nil
	})
	r.Writer = mergeWriterFunc(func(context.Context, mergegate.Expected, int, mergewriter.Fence) (mergewriter.Receipt, error) {
		t.Fatal("no gate here was ready")
		return mergewriter.Receipt{}, nil
	})
	if state, e := r.PollOnce(ctx); e != nil || state != "merge-waiting-for-review-threads" {
		t.Fatal(state, e)
	}
	if w := rotation.Waits(); w.Reasons["review-threads-unresolved"] != 1 || w.UnresolvedThreads != 2 {
		t.Fatal("wait not recorded", w)
	}
	step = "unavailable"
	if state, e := r.PollOnce(ctx); e == nil || state != "merge-observation-unavailable" {
		t.Fatal(state, e)
	}
	if w := rotation.Waits(); w.UnresolvedThreads != 2 {
		t.Fatal("an unobserved gate cleared the wait", w)
	}
	step = "merged-outside"
	if state, e := r.PollOnce(ctx); e != nil || state != "merge-pull-request-merged-outside" {
		t.Fatal(state, e)
	}
	if w := rotation.Waits(); w.UnresolvedThreads != 0 || w.Parked[mergeflow.ParkMergedOutside] != 1 {
		t.Fatal("merged-outside not parked or wait kept", w)
	}
	before := observations
	if state, e := r.PollOnce(ctx); e != nil || state != "" || observations != before {
		t.Fatal("parked publication observed", state, e, observations)
	}
}

// The controller passes the rotation's cursor to selection: the first poll
// has none, the next names the publication the first selected.
func TestMergeControllerPassesTheCursor(t *testing.T) {
	f := execution.NewPublishedMergeTestFixture(t)
	ctx := context.Background()
	var seen []store.MergeRotation
	r := mergeflow.Runtime{DB: f.DB, Policy: func() (authority.Policy, intake.Config, string, error) { return f.Policy, f.Intake, f.Profile, nil }, Review: func() (publicationflow.ReviewPolicy, error) {
		return publicationflow.ReviewPolicy{Profile: f.ReviewProfile, Configuration: f.ReviewConfiguration}, nil
	}, Identity: func() (authority.Identity, error) { return f.Identity, nil }, GatePolicy: func(string) (mergegate.Policy, error) { return mergegate.PilotPolicy(), nil }, Rotation: mergeflow.NewRotation(nil)}
	r.Selector = func(ctx context.Context, s store.MergeSelection, rotation store.MergeRotation) (string, error) {
		seen = append(seen, rotation)
		return f.DB.NextRotatedMergePublication(ctx, s, rotation)
	}
	r.Gates = mergeGatesFunc(func(_ context.Context, e mergegate.Expected, _ mergegate.Policy) (mergegate.Observation, error) {
		return mergegate.Observation{Expected: e, Reasons: []string{"checks-not-passed"}, ObservedAt: time.Now()}, nil
	})
	r.Writer = mergeWriterFunc(func(context.Context, mergegate.Expected, int, mergewriter.Fence) (mergewriter.Receipt, error) {
		t.Fatal("no gate here was ready")
		return mergewriter.Receipt{}, nil
	})
	for range 2 {
		if state, e := r.PollOnce(ctx); e != nil || state != "merge-waiting-for-checks" {
			t.Fatal(state, e)
		}
	}
	if len(seen) != 2 || seen[0].After != "" || seen[1].After != f.PublicationID {
		t.Fatal("cursor not passed", seen)
	}
}
