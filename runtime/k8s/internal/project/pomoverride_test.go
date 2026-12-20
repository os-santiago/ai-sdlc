package project

import (
	"encoding/json"
	"math/rand"
	"os"
	"strings"
	"testing"
)

// The advised dependency override (issue #1531) on the real fork pom:
// io.opentelemetry:opentelemetry-bom 1.67.0 imported ahead of the Quarkus
// platform BOM.

const overrideBOM = "<dependency>\n                <groupId>io.opentelemetry</groupId>\n                <artifactId>opentelemetry-bom</artifactId>\n                <version>1.67.0</version>\n                <type>pom</type>\n                <scope>import</scope>\n            </dependency>\n            "

const platformImport = "<dependency>\n                <groupId>io.quarkus.platform</groupId>"

var overrideMarker = AdvisedOverride{Manifest: "pom.xml", GroupID: "io.opentelemetry", ArtifactID: "opentelemetry-bom", Version: "1.67.0"}

func forkPOM(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/otel-example-quarkus-pom.xml")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw), platformImport) != 1 {
		t.Fatal("fixture shape changed")
	}
	return string(raw)
}

// withOverride inserts entry before the platform BOM import.
func withOverride(base, entry string) string {
	return strings.Replace(base, platformImport, entry+platformImport, 1)
}

// TestParseAdvisedOverride runs the marker cases shared with the intake's
// reservation (tools/vuln_issues.py parse_advised_override, run by
// tools/test_vuln_override.py): a marker this parser refuses must never
// reserve a manifest and BOM there, and one it accepts must.
func TestParseAdvisedOverride(t *testing.T) {
	raw, err := os.ReadFile("testdata/advised-override-markers.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Label string `json:"label"`
			Body  string `json:"body"`
			Want  *struct {
				Manifest   string `json:"manifest"`
				GroupID    string `json:"groupId"`
				ArtifactID string `json:"artifactId"`
				Version    string `json:"version"`
			} `json:"want"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) < 30 {
		t.Fatal("too few shared marker cases:", len(fixture.Cases))
	}
	for _, c := range fixture.Cases {
		o, ok := ParseAdvisedOverride(c.Body)
		switch {
		case c.Want == nil && ok:
			t.Error(c.Label, "accepted:", o)
		case c.Want != nil && (!ok || o != AdvisedOverride{Manifest: c.Want.Manifest, GroupID: c.Want.GroupID, ArtifactID: c.Want.ArtifactID, Version: c.Want.Version}):
			t.Error(c.Label, "got", o, ok)
		}
	}
	if o, ok := ParseAdvisedOverride("Upgrade it.\n\n<!-- ai-sdlc-advised-override: pom.xml io.opentelemetry:opentelemetry-bom:1.67.0 -->\n"); !ok || o != overrideMarker {
		t.Fatal(o, ok)
	}
}

func TestAdvisedOverrideChangeAcceptsExactlyTheOverride(t *testing.T) {
	base := forkPOM(t)
	want := DependencyVersionChange{Path: "pom.xml", GroupID: "io.opentelemetry", ArtifactID: "opentelemetry-bom", Managed: true, BOM: true, Added: true, To: "1.67.0"}
	for label, candidate := range map[string]string{
		"as written in the issue": withOverride(base, overrideBOM),
		"one line":                withOverride(base, "<dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-bom</artifactId><version>1.67.0</version><type>pom</type><scope>import</scope></dependency>"),
		"other child order":       withOverride(base, "<dependency><scope>import</scope><type>pom</type><artifactId>opentelemetry-bom</artifactId><groupId>io.opentelemetry</groupId><version>1.67.0</version></dependency>"),
		"with a comment":          withOverride(base, "<!-- advised override -->\n"+overrideBOM),
		"one cdata value":         withOverride(base, strings.Replace(overrideBOM, "<version>1.67.0</version>", "<version><![CDATA[1.67.0]]></version>", 1)),
		"padded values":           withOverride(base, "<dependency><groupId> io.opentelemetry </groupId><artifactId>opentelemetry-bom</artifactId><version>\n1.67.0\n</version><type>pom</type><scope>import</scope></dependency>"),
	} {
		changes, ok := AdvisedOverrideChange("pom.xml", []byte(base), []byte(candidate), overrideMarker)
		if !ok || len(changes) != 1 || changes[0] != want || !ValidDependencyVersionChange(changes[0]) {
			t.Error(label, changes, ok)
		}
	}
}

func TestAdvisedOverrideChangeRefusesEverythingElse(t *testing.T) {
	base := forkPOM(t)
	good := withOverride(base, overrideBOM)
	repl := func(s, old, new string) string {
		if !strings.Contains(s, old) {
			t.Fatal("mutation does not apply:", old)
		}
		return strings.Replace(s, old, new, 1)
	}
	entry := func(old, new string) string { return withOverride(base, repl(overrideBOM, old, new)) }
	after := strings.Replace(base, "</dependencies>\n    </dependencyManagement>", overrideBOM+"</dependencies>\n    </dependencyManagement>", 1)
	for label, candidate := range map[string]string{
		"unchanged":            base,
		"after the platform":   after,
		"twice":                withOverride(base, overrideBOM+overrideBOM),
		"other group":          entry("<groupId>io.opentelemetry</groupId>", "<groupId>io.opentelemetry.x</groupId>"),
		"other artifact":       entry("opentelemetry-bom", "opentelemetry-bom-alpha"),
		"other version":        entry("1.67.0", "1.68.0"),
		"property version":     entry("1.67.0", "${otel.version}"),
		"no type":              entry("<type>pom</type>\n                ", ""),
		"type jar":             entry("<type>pom</type>", "<type>jar</type>"),
		"no scope":             entry("<scope>import</scope>\n            ", ""),
		"scope compile":        entry("<scope>import</scope>", "<scope>compile</scope>"),
		"classifier":           entry("<scope>import</scope>", "<scope>import</scope><classifier>x</classifier>"),
		"optional":             entry("<scope>import</scope>", "<scope>import</scope><optional>true</optional>"),
		"exclusions":           entry("<scope>import</scope>", "<scope>import</scope><exclusions><exclusion><groupId>*</groupId><artifactId>*</artifactId></exclusion></exclusions>"),
		"duplicate version":    entry("<scope>import</scope>", "<scope>import</scope><version>1.67.0</version>"),
		"attribute":            entry("<dependency>", `<dependency combine.self="override">`),
		"prefixed element":     entry("<groupId>io.opentelemetry</groupId>", `<x:groupId xmlns:x="http://maven.apache.org/POM/4.0.0">io.opentelemetry</x:groupId>`),
		"value split":          entry("<version>1.67.0</version>", "<version>1.67<!-- -->.0</version>"),
		"nested element":       entry("<version>1.67.0</version>", "<version><v>1.67.0</v></version>"),
		"not a dependency":     entry("<dependency>", "<dependencyx>"),
		"and a property":       repl(good, "<quarkus.version>3.32.1</quarkus.version>", "<quarkus.version>3.40.2.1</quarkus.version>"),
		"and a dependency":     repl(good, "<version>3.27.7</version>", "<version>3.27.8</version>"),
		"and a plugin":         repl(good, "<version>5.7.0.6970</version>", "<version>5.8.0</version>"),
		"and the platform":     repl(good, "<artifactId>quarkus-bom</artifactId>", "<artifactId>quarkus-universe-bom</artifactId>"),
		"and a managed entry":  repl(good, overrideBOM, overrideBOM+"<dependency><groupId>a</groupId><artifactId>b</artifactId><version>1</version></dependency>"),
		"and a project attr":   repl(good, "<project ", `<project foo="bar" `),
		"text in the list":     repl(good, overrideBOM, overrideBOM+"stray"),
		"second management":    repl(good, "<dependencies>\n        <!-- Quarkus Core -->", "<dependencyManagement/><dependencies>\n        <!-- Quarkus Core -->"),
		"not xml":              good + "<",
		"another manifest pom": strings.Replace(good, "<modelVersion>", "<parent><groupId>a</groupId><artifactId>b</artifactId><version>1</version></parent><modelVersion>", 1),
	} {
		if changes, ok := AdvisedOverrideChange("pom.xml", []byte(base), []byte(candidate), overrideMarker); ok {
			t.Error(label, changes)
		}
	}
	// The path and the marker must agree, and the marker must be valid.
	for label, c := range map[string]struct {
		file string
		o    AdvisedOverride
	}{
		"other file":       {"a/pom.xml", overrideMarker},
		"marker elsewhere": {"pom.xml", AdvisedOverride{Manifest: "a/pom.xml", GroupID: "io.opentelemetry", ArtifactID: "opentelemetry-bom", Version: "1.67.0"}},
		"bad version":      {"pom.xml", AdvisedOverride{Manifest: "pom.xml", GroupID: "io.opentelemetry", ArtifactID: "opentelemetry-bom", Version: "1.67.0-SNAPSHOT"}},
		"bad group":        {"pom.xml", AdvisedOverride{Manifest: "pom.xml", GroupID: "${g}", ArtifactID: "opentelemetry-bom", Version: "1.67.0"}},
	} {
		if _, ok := AdvisedOverrideChange(c.file, []byte(base), []byte(good), c.o); ok {
			t.Error(label)
		}
	}
}

func TestAdvisedOverrideChangeBaseShapes(t *testing.T) {
	const head = "<project><modelVersion>4.0.0</modelVersion>"
	imp := "<dependency><groupId>io.quarkus.platform</groupId><artifactId>quarkus-bom</artifactId><version>3.32.1</version><type>pom</type><scope>import</scope></dependency>"
	pin := "<dependency><groupId>a</groupId><artifactId>b</artifactId><version>1</version></dependency>"
	over := "<dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-bom</artifactId><version>1.67.0</version><type>pom</type><scope>import</scope></dependency>"
	old := "<dependency><groupId>io.opentelemetry</groupId><artifactId>opentelemetry-bom</artifactId><version>1.62.0</version><type>pom</type><scope>import</scope></dependency>"
	dm := func(entries ...string) string {
		return head + "<dependencyManagement><dependencies>" + strings.Join(entries, "") + "</dependencies></dependencyManagement></project>"
	}
	for label, c := range map[string]struct {
		base, candidate string
		want            bool
	}{
		"first":                    {dm(imp), dm(over, imp), true},
		"after a plain pin":        {dm(pin, imp), dm(pin, over, imp), true},
		"before a plain pin":       {dm(pin, imp), dm(over, pin, imp), true},
		"after an import":          {dm(imp, pin), dm(imp, over, pin), false},
		"between two imports":      {dm(imp, strings.Replace(imp, "quarkus-bom", "other-bom", 1)), dm(imp, over, strings.Replace(imp, "quarkus-bom", "other-bom", 1)), false},
		"no import in the base":    {dm(pin), dm(over, pin), false},
		"empty management":         {dm(), dm(over), false},
		"already listed":           {dm(old, imp), dm(over, old, imp), false},
		"unreadable scope":         {dm(strings.Replace(pin, "</version>", "</version><scope>${s}</scope>", 1), imp), dm(over, strings.Replace(pin, "</version>", "</version><scope>${s}</scope>", 1), imp), true},
		"split scope before":       {dm(strings.Replace(pin, "</version>", "</version><scope>imp<!-- -->ort</scope>", 1), imp), dm(strings.Replace(pin, "</version>", "</version><scope>imp<!-- -->ort</scope>", 1), over, imp), false},
		"interpolated coordinates": {dm(strings.Replace(pin, "<groupId>a", "<groupId>${g}", 1), imp), dm(over, strings.Replace(pin, "<groupId>a", "<groupId>${g}", 1), imp), true},
		"no management":            {head + "</project>", dm(over), false},
		// An interpolated scope may resolve to import (PlatformDependencies
		// resolves it), so the override may not come after it; an import
		// whose coordinates are interpolated may be the family BOM itself.
		"after an interpolated scope":        {dm(strings.Replace(pin, "</version>", "</version><scope>${bomScope}</scope>", 1), imp), dm(strings.Replace(pin, "</version>", "</version><scope>${bomScope}</scope>", 1), over, imp), false},
		"after an interpolated import scope": {dm(strings.Replace(imp, "<scope>import", "<scope>${bomScope}", 1), strings.Replace(imp, "quarkus-bom", "other-bom", 1)), dm(strings.Replace(imp, "<scope>import", "<scope>${bomScope}", 1), over, strings.Replace(imp, "quarkus-bom", "other-bom", 1)), false},
		"interpolated import coordinates":    {dm(strings.Replace(imp, "<artifactId>quarkus-bom", "<artifactId>${bom}", 1), imp), dm(over, strings.Replace(imp, "<artifactId>quarkus-bom", "<artifactId>${bom}", 1), imp), false},
		"interpolated scope and coordinates": {dm(strings.Replace(strings.Replace(pin, "</version>", "</version><scope>${s}</scope>", 1), "<groupId>a", "<groupId>${g}", 1), imp), dm(over, strings.Replace(strings.Replace(pin, "</version>", "</version><scope>${s}</scope>", 1), "<groupId>a", "<groupId>${g}", 1), imp), false},
		"two dependencies lists":             {head + "<dependencyManagement><dependencies>" + imp + "</dependencies><dependencies/></dependencyManagement></project>", head + "<dependencyManagement><dependencies>" + over + imp + "</dependencies><dependencies/></dependencyManagement></project>", false},
	} {
		changes, ok := AdvisedOverrideChange("pom.xml", []byte(c.base), []byte(c.candidate), overrideMarker)
		if ok != c.want {
			t.Error(label, changes, ok)
		}
	}
}

// Generated mutations of the accepted candidate (spacing, quoting, case,
// indentation, malformed bytes, element and value edits): an override is
// accepted only when the mutation leaves the XML tree the comparison reads
// unchanged (whitespace between elements, a comment). With no override named,
// nothing a candidate can write is accepted beyond the literal grammar,
// whose decisions are unchanged.
func TestAdvisedOverrideMutations(t *testing.T) {
	base := forkPOM(t)
	good := withOverride(base, overrideBOM)
	start := strings.Index(good, overrideBOM)
	end := start + len(overrideBOM)
	rng := rand.New(rand.NewSource(1531))
	alphabet := []string{" ", "\t", "\n", "'", "\"", "<", ">", "/", "&", "a", "Z", "1", ".", "$", "{", "}", "\x00", "\xff", "-->", "<!--", "<x/>", "&amp;"}
	accepted, refused, neutral := 0, 0, 0
	for i := 0; i < 4000; i++ {
		pos := start + rng.Intn(end-start)
		mutated := good
		switch rng.Intn(4) {
		case 0: // insert
			mutated = good[:pos] + alphabet[rng.Intn(len(alphabet))] + good[pos:]
		case 1: // delete one byte
			mutated = good[:pos] + good[pos+1:]
		case 2: // replace one byte
			mutated = good[:pos] + alphabet[rng.Intn(len(alphabet))] + good[pos+1:]
		case 3: // flip case of a letter
			b := []byte(good)
			c := b[pos]
			switch {
			case c >= 'a' && c <= 'z':
				b[pos] = c - 32
			case c >= 'A' && c <= 'Z':
				b[pos] = c + 32
			}
			mutated = string(b)
		}
		changes, ok := AdvisedOverrideChange("pom.xml", []byte(base), []byte(mutated), overrideMarker)
		if !ok {
			refused++
			continue
		}
		// An accepted mutation must read as the same tree as the exact
		// override: same parsed nodes.
		a, err1 := parsePOM([]byte(good))
		b, err2 := parsePOM([]byte(mutated))
		if err1 != nil || err2 != nil || !sameNode(a, b) || len(changes) != 1 || changes[0].To != "1.67.0" {
			t.Fatalf("false accept: %q", mutated[start-20:min(len(mutated), end+20)])
		}
		if mutated == good {
			neutral++
		}
		accepted++
		// The literal grammar never accepts an added entry.
		if _, ok := DependencyVersionChanges("pom.xml", []byte(base), []byte(mutated)); ok {
			t.Fatal("literal grammar accepted an added import")
		}
	}
	t.Logf("mutations: %d accepted (tree-identical, %d byte-identical), %d refused", accepted, neutral, refused)
	if accepted == 0 || refused == 0 {
		t.Fatal("degenerate corpus", accepted, refused)
	}
}

func TestValidDependencyVersionChangeAdded(t *testing.T) {
	good := DependencyVersionChange{Path: "pom.xml", GroupID: "io.opentelemetry", ArtifactID: "opentelemetry-bom", Managed: true, BOM: true, Added: true, To: "1.67.0"}
	if !ValidDependencyVersionChange(good) {
		t.Fatal("refused")
	}
	for label, mutate := range map[string]func(*DependencyVersionChange){
		"from":        func(d *DependencyVersionChange) { d.From = "1.62.0" },
		"no to":       func(d *DependencyVersionChange) { d.To = "" },
		"snapshot":    func(d *DependencyVersionChange) { d.To = "1.67.0-SNAPSHOT" },
		"not managed": func(d *DependencyVersionChange) { d.Managed = false },
		"not a bom":   func(d *DependencyVersionChange) { d.BOM = false },
		"property":    func(d *DependencyVersionChange) { d.Property = "otel.version" },
		"plugin":      func(d *DependencyVersionChange) { d.Plugin = true },
		"interpolated": func(d *DependencyVersionChange) {
			d.GroupID = "${g}"
		},
		"not a pom": func(d *DependencyVersionChange) { d.Path = "build.gradle" },
	} {
		d := good
		mutate(&d)
		if ValidDependencyVersionChange(d) {
			t.Error(label)
		}
	}
	// Without Added, an empty From stays invalid as before.
	plain := good
	plain.Added = false
	if ValidDependencyVersionChange(plain) {
		t.Fatal("an empty From without Added")
	}
}

// The overlay resolves the added BOM's POM and, from the candidate POM, its
// BOM imports in order: the override first, then the platform BOM.
func TestAdvisedOverrideOverlayInputs(t *testing.T) {
	candidate := withOverride(forkPOM(t), overrideBOM)
	changes, ok := AdvisedOverrideChange("pom.xml", []byte(forkPOM(t)), []byte(candidate), overrideMarker)
	if !ok || !OverlayNeedsPOM(changes) {
		t.Fatal("overlay", ok)
	}
	artifacts, ok := DependencyOverlayArtifacts(changes)
	if !ok || OverlayArtifactsParam(artifacts) != "io.opentelemetry:opentelemetry-bom:1.67.0:pom" {
		t.Fatal(artifacts, ok)
	}
	list, ok := PlatformDependencies([]byte(candidate))
	if !ok || !strings.HasPrefix(list, "bom:io.opentelemetry:opentelemetry-bom:1.67.0\nbom:io.quarkus.platform:quarkus-bom:3.32.1\n") {
		t.Fatal(list, ok)
	}
}

// TestPOMEnvelopeAgreesWithElementTree inserts text into the prolog and the
// epilog of the fork pom, and of the valid override candidate, and requires
// that parsePOM (and so AdvisedOverrideChange) never accepts a document that
// xml.etree.ElementTree refuses: RawToken decodes a CDATA section or a
// character reference outside the root to plain whitespace, which is not
// well-formed there. The verdicts are recorded in the fixture and re-checked
// against ElementTree by tools/test_vuln_override.py.
func TestPOMEnvelopeAgreesWithElementTree(t *testing.T) {
	raw, err := os.ReadFile("testdata/pom-prolog-epilog-mutations.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Label       string `json:"label"`
			Where       string `json:"where"`
			Insert      string `json:"insert"`
			ElementTree bool   `json:"elementTree"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	base := forkPOM(t)
	good := withOverride(base, overrideBOM)
	insert := func(doc, where, text string) string {
		if where == "prolog" {
			decl, rest, ok := strings.Cut(doc, "\n")
			if !ok || !strings.HasPrefix(decl, "<?xml ") {
				t.Fatal("fixture has no XML declaration line")
			}
			return decl + "\n" + text + rest
		}
		return doc + text
	}
	// Literal whitespace and comments are well-formed anywhere outside the root
	// and must stay accepted, or every POM with a trailing newline would refuse.
	mustAccept := map[string]bool{"whitespace": true, "nothing": true, "comment": true}
	seen := 0
	for _, c := range fixture.Cases {
		_, parseErr := parsePOM([]byte(insert(base, c.Where, c.Insert)))
		_, ok := AdvisedOverrideChange("pom.xml", []byte(base), []byte(insert(good, c.Where, c.Insert)), overrideMarker)
		if (parseErr == nil || ok) && !c.ElementTree {
			t.Errorf("%s: accepted (parse %v, override %v), ElementTree refuses it", c.Label, parseErr == nil, ok)
		}
		if _, kind, _ := strings.Cut(c.Label, ": "); mustAccept[kind] {
			seen++
			if parseErr != nil || !ok {
				t.Errorf("%s: refused (parse %v, override %v)", c.Label, parseErr, ok)
			}
		}
	}
	if seen != 6 {
		t.Fatal("benign cases missing from the fixture:", seen)
	}
}
