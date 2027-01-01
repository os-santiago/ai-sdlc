package flowconsole

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
)

// The embedded UI knows every contract stage and work class: each stage has
// a hue and an initial in app.js and a translated name in both languages,
// the two languages define the same keys, and the work filter offers
// exactly the contract's classes.
func TestUIKnowsEveryStageAndWorkClass(t *testing.T) {
	read := func(name string) string {
		raw, err := uiFS.ReadFile("ui/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	app, i18n, page := read("app.js"), read("i18n.js"), read("index.html")
	key := regexp.MustCompile(`'([a-z][A-Za-z0-9.-]*)':`)
	es := strings.Index(i18n, "\n  es: {")
	if es < 0 {
		t.Fatal("no Spanish table")
	}
	keys := func(s string) []string {
		var out []string
		for _, m := range key.FindAllStringSubmatch(s, -1) {
			out = append(out, m[1])
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	en, sp := keys(i18n[:es]), keys(i18n[es:])
	if !slices.Equal(en, sp) {
		t.Fatal("English and Spanish keys differ")
	}
	stages := regexp.MustCompile(`const STAGES = \[([^\]]*)\]`).FindStringSubmatch(app)
	if stages == nil {
		t.Fatal("no STAGES in app.js")
	}
	var listed []string
	for _, s := range strings.Split(stages[1], ",") {
		listed = append(listed, strings.Trim(strings.TrimSpace(s), "'"))
	}
	if !slices.Equal(listed, flowevent.Stages) {
		t.Fatal("app.js stages differ from the contract", listed)
	}
	for _, stage := range flowevent.Stages {
		quoted := stage + ":"
		if strings.Contains(stage, "-") {
			quoted = "'" + stage + "':"
		}
		if strings.Count(app, quoted) < 3 { // initial, dark and light hue
			t.Error("stage without hue or initial", stage)
		}
		if !slices.Contains(en, "stage."+stage) {
			t.Error("stage without a name", stage)
		}
	}
	for _, work := range []string{flowevent.WorkGenerative, flowevent.WorkAutomated} {
		if !strings.Contains(page, `data-work="`+work+`"`) || !slices.Contains(en, "work."+work) || !slices.Contains(en, "w."+work) {
			t.Error("work class missing from the UI", work)
		}
	}
}

// The factory view's delivery funnel knows the server's stages and stop
// classes, in order, and names each class, stage and phase in both
// languages.
func TestUIFunnelKnowsEveryClass(t *testing.T) {
	read := func(name string) string {
		raw, err := uiFS.ReadFile("ui/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	js, i18n, page := read("factory.js"), read("i18n.js"), read("index.html")
	list := func(name string) []string {
		m := regexp.MustCompile(`const ` + name + ` = \[([^\]]*)\]`).FindStringSubmatch(js)
		if m == nil {
			t.Fatal("no", name, "in factory.js")
		}
		var out []string
		for _, s := range strings.Split(m[1], ",") {
			out = append(out, strings.Trim(strings.TrimSpace(s), "'"))
		}
		return out
	}
	var classes []string
	for _, c := range FunnelClasses {
		classes = append(classes, c.Class)
	}
	if got := list("FUNNEL_CLASSES"); !slices.Equal(got, classes) {
		t.Fatal("factory.js funnel classes differ from the server", got)
	}
	if got := list("FUNNEL_STAGES"); !slices.Equal(got, FunnelStages) {
		t.Fatal("factory.js funnel stages differ from the server", got)
	}
	es := strings.Index(i18n, "\n  es: {")
	for _, table := range []string{i18n[:es], i18n[es:]} {
		keys := []string{"fx.dfn", "fx.dfn.headline", "fx.def.funnel", "fx.dfn.p." + PhaseEarly, "fx.dfn.p." + PhaseLate, "fx.dfn.p." + PhaseEither}
		for _, c := range classes {
			keys = append(keys, "fx.dfn.c."+c)
		}
		for _, s := range FunnelStages {
			keys = append(keys, "fx.dfn.s."+s)
		}
		for _, key := range keys {
			if !strings.Contains(table, "'"+key+"':") {
				t.Error("missing string", key)
			}
		}
	}
	if !strings.Contains(page, `id="fx-dfn-stops"`) || !strings.Contains(js, "renderFunnel(doc)") {
		t.Fatal("funnel not wired")
	}
}

// The factory view knows every station of the server, names each in both
// languages, and stays CSP-safe: one more same-origin script file, no inline
// script or handler and no HTML insertion.
func TestUIFactoryViewKnowsEveryStation(t *testing.T) {
	read := func(name string) string {
		raw, err := uiFS.ReadFile("ui/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	js, i18n, page := read("factory.js"), read("i18n.js"), read("index.html")
	m := regexp.MustCompile(`const STATIONS = \[([^\]]*)\]`).FindStringSubmatch(js)
	if m == nil {
		t.Fatal("no STATIONS in factory.js")
	}
	var listed []string
	for _, s := range strings.Split(m[1], ",") {
		listed = append(listed, strings.Trim(strings.TrimSpace(s), "'"))
	}
	if !slices.Equal(listed, Stations) {
		t.Fatal("factory.js stations differ from the server", listed)
	}
	es := strings.Index(i18n, "\n  es: {")
	for _, table := range []string{i18n[:es], i18n[es:]} {
		for _, s := range Stations {
			if !strings.Contains(table, "'fx.st."+s+"':") {
				t.Error("station without a name", s)
			}
		}
		for _, key := range []string{"fx.cat.refused", "fx.cat.stopped", "fx.cat.quarantined", "fx.cat.unclassified", "fx.cause.not-recorded", "fx.def.rates", "fx.def.dora", "fx.dora.title", "fx.dora.mttr.unrestored", "view.factory"} {
			if !strings.Contains(table, "'"+key+"':") {
				t.Error("missing string", key)
			}
		}
	}
	if !strings.Contains(page, `<script src="factory.js"></script>`) || !strings.Contains(page, `data-view="factory"`) || !strings.Contains(js, "'api/factory'") ||
		!strings.Contains(page, `id="fx-dora"`) || !strings.Contains(js, "doraTiles(d.dora, t)") {
		t.Fatal("factory view not wired")
	}
	if strings.Count(page, "<script") != 5 || regexp.MustCompile(`\son[a-z]+=`).MatchString(page) {
		t.Fatal("inline script or handler in index.html")
	}
	if strings.Contains(js, "innerHTML") || strings.Contains(js, "insertAdjacentHTML") || strings.Contains(js, "eval(") {
		t.Fatal("factory.js inserts HTML")
	}
}

func TestPatternFlyFactoryKnowsEveryStationAndMilestone(t *testing.T) {
	raw, err := os.ReadFile("web/src/utils/factory.ts")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	list := func(name string) []string {
		m := regexp.MustCompile(`export const ` + name + ` = \[([^\]]*)\]`).FindStringSubmatch(src)
		if m == nil {
			t.Fatal("no", name, "in factory.ts")
		}
		var out []string
		for _, item := range strings.Split(m[1], ",") {
			out = append(out, strings.Trim(strings.TrimSpace(item), "'"))
		}
		return out
	}
	if !slices.Equal(list("STATIONS"), Stations) {
		t.Fatal("PatternFly factory stations differ from the server", list("STATIONS"))
	}
	if !slices.Equal(list("MILESTONES"), Milestones) {
		t.Fatal("PatternFly factory milestones differ from the server", list("MILESTONES"))
	}
	states := []string{MilestoneReached, MilestoneCurrent, MilestoneBlocked, MilestoneFailed, MilestoneStopped, MilestonePending, MilestoneNotConfigured}
	if !slices.Equal(list("STATES"), states) {
		t.Fatal("PatternFly factory states differ from the server", list("STATES"))
	}
}

// The progress bars and the per-flow view know every milestone and state of
// the server, name each in both languages, are wired into the timeline, the
// factory rows and the #/flow/ route, and stay CSP-safe: same-origin script
// files only, no HTML insertion and no time-based percentage.
func TestUIProgressKnowsEveryMilestone(t *testing.T) {
	read := func(name string) string {
		raw, err := uiFS.ReadFile("ui/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	js, app, factory, i18n, page := read("progress.js"), read("app.js"), read("factory.js"), read("i18n.js"), read("index.html")
	list := func(name string) []string {
		m := regexp.MustCompile(`const ` + name + ` = \[([^\]]*)\]`).FindStringSubmatch(js)
		if m == nil {
			t.Fatal("no", name, "in progress.js")
		}
		var out []string
		for _, s := range strings.Split(m[1], ",") {
			out = append(out, strings.Trim(strings.TrimSpace(s), "'"))
		}
		return out
	}
	if !slices.Equal(list("MILESTONES"), Milestones) {
		t.Fatal("progress.js milestones differ from the server", list("MILESTONES"))
	}
	states := []string{MilestoneReached, MilestoneCurrent, MilestoneBlocked, MilestoneFailed, MilestoneStopped, MilestonePending, MilestoneNotConfigured}
	if !slices.Equal(list("STATES"), states) {
		t.Fatal("progress.js states differ from the server", list("STATES"))
	}
	es := strings.Index(i18n, "\n  es: {")
	for _, table := range []string{i18n[:es], i18n[es:]} {
		for _, m := range Milestones {
			if !strings.Contains(table, "'pg.m."+m+"':") {
				t.Error("milestone without a name", m)
			}
		}
		for _, s := range states {
			if !strings.Contains(table, "'pg.state."+s+"':") {
				t.Error("state without a name", s)
			}
		}
		for _, key := range []string{"pg.current", "pg.stopped", "pg.blocked", "pg.done", "pg.repair", "pg.attempt", "flow.issue", "flow.pulls", "flow.production"} {
			if !strings.Contains(table, "'"+key+"':") {
				t.Error("missing string", key)
			}
		}
	}
	if !strings.Contains(page, `<script src="progress.js"></script>`) || strings.Index(page, `<script src="progress.js">`) > strings.Index(page, `<script src="app.js">`) ||
		!strings.Contains(page, `id="flowview"`) || !strings.Contains(page, `id="fv-stepper"`) {
		t.Fatal("progress not wired into index.html")
	}
	if !strings.Contains(app, "PROGRESS.bar(row") || !strings.Contains(app, "'hashchange'") || !strings.Contains(app, "'api/factory?lane='") ||
		!strings.Contains(app, "refreshProgress()") || !strings.Contains(factory, "P.bar(bar") {
		t.Fatal("progress bars or the flow route not wired")
	}
	for name, src := range map[string]string{"progress.js": js, "app.js": app, "factory.js": factory} {
		if strings.Contains(src, "innerHTML") || strings.Contains(src, "insertAdjacentHTML") || strings.Contains(src, "eval(") || strings.Contains(src, "document.write") {
			t.Fatal(name, "inserts HTML")
		}
	}
	// The page accepts a production URL only in the console's grammar.
	if !strings.Contains(js, "const PRODUCTION = /"+strings.ReplaceAll(ProductionURLPattern, "/", `\/`)+"/;") {
		t.Fatal("progress.js production URL grammar differs from the console's")
	}
	// "k of N", never a percentage of elapsed time.
	if strings.Contains(js, "%") && regexp.MustCompile(`\* ?100|'%'`).MatchString(js) {
		t.Fatal("progress.js computes a percentage")
	}
}

// The web console's flow detail shows a review's findings from the same
// closed sets as reviewresult, in the same order, and names each category
// and severity in both languages (issue #1504).
func TestWebFlowDetailKnowsEveryReviewFinding(t *testing.T) {
	raw, err := os.ReadFile("web/src/components/factory/FlowList.tsx")
	if err != nil {
		t.Fatal(err)
	}
	list := func(name string) []string {
		m := regexp.MustCompile(`const ` + name + ` = \[([^\]]*)\]`).FindStringSubmatch(string(raw))
		if m == nil {
			t.Fatal("no", name, "in FlowList.tsx")
		}
		var out []string
		for _, s := range strings.Split(m[1], ",") {
			out = append(out, strings.Trim(strings.TrimSpace(s), "'"))
		}
		return out
	}
	if got := list("FINDING_CATEGORIES"); !slices.Equal(got, reviewresult.FindingCategories) {
		t.Fatal("FlowList.tsx finding categories differ from reviewresult", got)
	}
	if got := list("FINDING_SEVERITIES"); !slices.Equal(got, reviewresult.FindingSeverities) {
		t.Fatal("FlowList.tsx finding severities differ from reviewresult", got)
	}
	file, err := uiFS.ReadFile("ui/i18n.js")
	if err != nil {
		t.Fatal(err)
	}
	i18n := string(file)
	es := strings.Index(i18n, "\n  es: {")
	for _, table := range []string{i18n[:es], i18n[es:]} {
		keys := []string{"fx.d.findings", "fx.rf.criteria", "fx.rf.nocriteria", "fx.rf.more"}
		for _, c := range reviewresult.FindingCategories {
			keys = append(keys, "fx.rf.cat."+c)
		}
		for _, s := range reviewresult.FindingSeverities {
			keys = append(keys, "fx.rf.sev."+s)
		}
		for _, key := range keys {
			if !strings.Contains(table, "'"+key+"':") {
				t.Error("missing string", key)
			}
		}
	}
}

// The engine efficiency panel (issue #1672) reads the server's panel
// version and names exactly the server's revision groups, in both
// languages, and is wired into the factory view.
func TestUIEngineEfficiencyPanelFollowsTheServer(t *testing.T) {
	read := func(name string) string {
		raw, err := uiFS.ReadFile("ui/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	js, i18n, page := read("factory.js"), read("i18n.js"), read("index.html")
	if !strings.Contains(js, "const ENGINE_EFFICIENCY = '"+EngineEfficiencyVersion+"';") {
		t.Fatal("factory.js reads another engine efficiency version")
	}
	groups := regexp.MustCompile(`const ENGINE_GROUPS = \[([^\]]*)\]`).FindStringSubmatch(js)
	if groups == nil {
		t.Fatal("no ENGINE_GROUPS in factory.js")
	}
	var listed []string
	for _, s := range strings.Split(groups[1], ",") {
		listed = append(listed, strings.Trim(strings.TrimSpace(s), "'"))
	}
	server := []string{EngineRevisionMixed, EngineRevisionUnknown, EngineRevisionNone, EngineRevisionOther}
	if !slices.Equal(listed, server) {
		t.Fatal("factory.js revision groups differ from the server", listed)
	}
	es := strings.Index(i18n, "\n  es: {")
	for _, table := range []string{i18n[:es], i18n[es:]} {
		for _, g := range server {
			if !strings.Contains(table, "'fx.eng.rev."+g+"':") {
				t.Error("missing string fx.eng.rev." + g)
			}
		}
	}
	if !strings.Contains(page, `id="fx-eng-revisions"`) || !strings.Contains(page, `data-i18n="fx.def.engine"`) || !strings.Contains(js, "renderEngine(doc)") {
		t.Fatal("engine panel not wired")
	}
}
