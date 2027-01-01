package executor

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// surfaceCases are the generations that offer no shell-free tool surface and
// carry no context pack: no tools, a review, or tools with a toolchain.
func surfaceCases() map[string]func(*Assignment, *Profile) {
	return map[string]func(*Assignment, *Profile){
		"plain": func(*Assignment, *Profile) {},
		"offline": func(a *Assignment, _ *Profile) {
			a.Workspace = WorkspaceOfflineTests
			a.Verification = &Verification{Command: []string{"mvn", "-o", "test"}}
		},
		"toolchain": func(a *Assignment, _ *Profile) {
			a.Workspace = WorkspaceOfflineTests
			a.Toolchain = toolchainFixture()
		},
		"tools-without-profile": func(a *Assignment, _ *Profile) { a.Workspace = WorkspaceOfflineTests; a.Tools = quarkusTools() },
		"tools-toolchain": func(a *Assignment, p *Profile) {
			*p = liveToolProfile()
			a.Workspace = WorkspaceOfflineTests
			a.Toolchain = toolchainFixture()
			a.Tools = quarkusTools()
		},
		"review": func(_ *Assignment, p *Profile) { p.Version = ReviewProfileVersion },
	}
}

// withoutGitDeny is an SCC configuration without gitDenyPaths, the one
// deliberate change every generation's configuration (and so its workload's
// ConfigMap) received; it fails when a generation's configuration lacks them.
func withoutGitDeny(t *testing.T, raw string, generation bool) string {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	var config map[string]any
	if d.Decode(&config) != nil {
		t.Fatal("configuration")
	}
	permissions := config["permissions"].(map[string]any)
	var kept []any
	found := 0
	for _, path := range permissions["denyPaths"].([]any) {
		if slices.Contains(gitDenyPaths, path.(string)) {
			found++
			continue
		}
		kept = append(kept, path)
	}
	if found != len(gitDenyPaths)*map[bool]int{true: 1, false: 0}[generation] {
		t.Fatal("Git metadata deny paths", generation, found)
	}
	permissions["denyPaths"] = kept
	out, _ := json.Marshal(config)
	return string(out)
}

// surfaceDigests are the digests of the assignment, the launch prompt, the
// SCC configuration and the compiled workload of a case, with the Git
// metadata deny paths reverted (withoutGitDeny).
func surfaceDigests(t *testing.T, edit func(*Assignment, *Profile)) [4]string {
	t.Helper()
	now := time.UnixMilli(1_800_000_000_000)
	c, err := compileFixture(t, now, edit)
	if err != nil {
		t.Fatal(err)
	}
	a, err := ParseAssignment(c.assignment, workspacebundle.Digest(c.assignment), now)
	if err != nil {
		t.Fatal(err)
	}
	p, err := parseWorkloadProfile(c.profile, a.ProfileSHA256)
	if err != nil {
		t.Fatal(err)
	}
	generation := p.Version == ProfileVersion
	data := c.workload.ConfigMap["data"].(map[string]any)
	data["scc-config.json"] = withoutGitDeny(t, data["scc-config.json"].(string), generation)
	workload, _ := json.Marshal(c.workload)
	config := withoutGitDeny(t, string(SCCToolConfiguration(p, a.Toolchain, a.Tools)), generation)
	return [4]string{workspacebundle.Digest(c.assignment), workspacebundle.Digest([]byte(launchPrompt(a, "reviewed policy", p))),
		workspacebundle.Digest([]byte(config)), workspacebundle.Digest(workload)}
}

// The digests were computed by these fixtures on main (ab6f112) before the
// context pack and the restricted tool surface existed. Every generation
// without tools and a review keep their assignment, prompt, SCC configuration
// and workload byte for byte, apart from the Git metadata deny paths every
// generation's SCC configuration deliberately gained. A tool generation with a
// toolchain keeps its assignment and prompt; its configuration and workload
// deliberately changed with its restricted tool surface (ci-shell), which
// TestToolSurfaceIsRestrictedOnlyWithCITools checks. The review prompt
// deliberately changed with its read-step budget notice (issue #978,
// reviewBudgetGuidance); its assignment, configuration and workload did not.
// The tools-toolchain prompt deliberately changed with the note that a CI
// tool run only approximates verification (issue #980, CIToolAuthorityNote);
// its assignment did not. Every generation prompt (plain, offline, toolchain,
// tools-without-profile and tools-toolchain) deliberately changed with the
// acceptance-criteria coverage self-check (issue #999,
// AcceptanceCoverageCheck); their assignments, configurations and workloads
// did not, and the review prompt did not change. The tools-toolchain prompt
// deliberately changed again with the CI tool guidance naming the bounded
// test failure messages its results carry (issue #1019); its assignment did
// not. Every generation prompt deliberately changed with the coverage
// check's rule that only a test verification executes covers a criterion,
// and the review prompt with the matching ReviewExecutedCoverageRule (issue
// #1001); no assignment, configuration or workload changed, and the
// fixtures carry no test exclusions, so no test selection statement. Both
// rules then deliberately gained the same explicit exception for a test the
// issue asks for in an excluded class, reported as unverified. The review
// prompt deliberately changed with ReviewAbsenceRule, the rule to search or
// read the changed region before concluding that something is absent (issue
// #1026); its assignment, configuration and workload did not. The toolchain
// and tools-toolchain assignments and workloads deliberately changed with the
// fixture's pinned Go image moving to go1.27.5; nothing else did. The review
// prompt deliberately changed with ReviewLevelSubstitutionRule and
// ReviewCriterionConflictRule (issue #1022), the former scoped to level
// substitution only; its assignment, configuration and workload did not.
// The review prompt deliberately changed with ReviewFindingRule, the
// enumerated finding lines of a request for changes (issue #1504); its
// assignment, configuration and workload did not.
func TestSurfacesWithoutShellOmissionOrPackAreByteIdenticalToMain(t *testing.T) {
	golden := map[string][4]string{
		"plain":                 {"e71327394b141c496120a76836a4f3de9c4f7c412538eece1414b7e8e9c5c510", "d233a52b7e01c147f966c3efdff2e54357866ad4c90ded417408c25fa52499e4", "edff1ffbfd8554d8d59749e1461083db31c5b0adb1a7fb263493ff7c72aa5484", "bc3b52598234420c3f156b424cd315230959420f6a74d5a11a27aa58848d6694"},
		"offline":               {"81b7754999043cc0836e1b2e64d92b8665a6302614e8de63548c08cfaf1b63e8", "68a53b83f66f2494f81de87c47505682c7f170d651197fdb98d45f2b26363baa", "edff1ffbfd8554d8d59749e1461083db31c5b0adb1a7fb263493ff7c72aa5484", "77076271d4736080ad6c092356404a757093f0b0d64421c5cddc2b8f9d7a04b4"},
		"toolchain":             {"acf4f0bc839e47c6489edd5c4b30976e131726f015e64566735f82d763a6fa26", "d5aa96b14567dc0c51c4f7def17ee95c424c770fa7f421fc31a726a9c5a491f3", "b53539d6a2c56bb1d6ef53df713269b6ac6c782269e0a2ff7194e31c8a7b51b1", "650d1636be76134e9d790262a2265bc00b03e5619cf7dee7ce88737da7fba227"},
		"tools-without-profile": {"3f8130dac3ba8262208c435dbd71dc25e177936c87d9a6485b6dcaa7e3e1b07f", "b6b1cf117a00077ea3258729aa8e92bc31cf957fc67f948930ad4b2026660da4", "edff1ffbfd8554d8d59749e1461083db31c5b0adb1a7fb263493ff7c72aa5484", "6f316c014ae7d5d3064e13f4386584df7ac3298137026b1ba89f41e19760f420"},
		"tools-toolchain":       {"ea6f051b19cfba0c3c04f6eb0086dc248d72bc42b4514de3bc87a9ab870b62d3", "b9cead7d6a74b61491020523c586ebc423ea85e3318190862982b6f1bc873231", "120866fa3d08baf514eae39bab8fe839118c4163e38c7b73ed2104fcc1be05d8", "724eafb0319aca09825b3c3e3a0b051ecdd7afb4901a13f33e7ac1cc0c3cbf5b"},
		"review":                {"4600618a9c1908e1d235d35155c03ec69000ffc06079f68a316b17987fae04f5", "859d13c48924f3b0efe9b0bab3eaf300e29e229e61167beb696917db2262b032", "5fae1979aef30b854a9d372b17bd788e31c8e4a4b43545f4cdfc27c879e3b9ee", "8f5f773bc1c4f5151f54509e4a8909982d97909a5aff960cd362ac509bbcb3a5"},
	}
	cases := surfaceCases()
	if len(cases) != len(golden) {
		t.Fatal("every case needs its digests")
	}
	for name, edit := range cases {
		got, want := surfaceDigests(t, edit), golden[name]
		if name == "tools-toolchain" {
			got, want = [4]string{got[0], got[1]}, [4]string{want[0], want[1]}
		}
		if got != want {
			t.Errorf("%s changed: %q", name, got)
		}
	}
}
