package flowconsole

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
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
		for _, key := range []string{"fx.cat.refused", "fx.cat.stopped", "fx.cat.quarantined", "fx.cat.unclassified", "fx.cause.not-recorded", "fx.def.rates", "view.factory"} {
			if !strings.Contains(table, "'"+key+"':") {
				t.Error("missing string", key)
			}
		}
	}
	if !strings.Contains(page, `<script src="factory.js"></script>`) || !strings.Contains(page, `data-view="factory"`) || !strings.Contains(js, "'api/factory'") {
		t.Fatal("factory view not wired")
	}
	if strings.Count(page, "<script") != 4 || regexp.MustCompile(`\son[a-z]+=`).MatchString(page) {
		t.Fatal("inline script or handler in index.html")
	}
	if strings.Contains(js, "innerHTML") || strings.Contains(js, "insertAdjacentHTML") || strings.Contains(js, "eval(") {
		t.Fatal("factory.js inserts HTML")
	}
}
