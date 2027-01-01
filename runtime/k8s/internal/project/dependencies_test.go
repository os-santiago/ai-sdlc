package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func withDependencies() Manifest {
	m := generic()
	m.Verification.Image = "docker.io/library/maven@sha256:" + strings.Repeat("b", 64)
	m.Verification.Command = []string{"mvn", "-B", "-o", "-Dmaven.repo.local=/tmp/m2", "-Dmaven.repo.local.tail=/deps", "test"}
	m.Verification.TestGlobs = []string{"**/src/test/**"}
	m.Verification.Dependencies = &Dependencies{CachePath: "/deps", KeyGlobs: []string{"**/pom.xml", ".mvn/**", "mvnw"}}
	return m
}

func TestDependenciesRoundTripAndChangeOnlyOptedInDigests(t *testing.T) {
	m := withDependencies()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseManifest(m.Canonical())
	if err != nil || parsed.Digest() != m.Digest() {
		t.Fatal("round trip", err)
	}
	if !strings.Contains(string(m.Canonical()), `"dependencies":{"cachePath":"/deps","keyGlobs":["**/pom.xml",".mvn/**","mvnw"]}`) {
		t.Fatal("dependencies must be bound into the canonical form", string(m.Canonical()))
	}
	if strings.Contains(string(generic().Canonical()), "dependencies") {
		t.Fatal("absent dependencies section is encoded")
	}
	for _, bad := range []string{
		strings.Replace(string(m.Canonical()), `"cachePath"`, `"extra":1,"cachePath"`, 1),
		strings.Replace(string(m.Canonical()), `"cachePath":"/deps"`, `"cachePath":"/deps","cachePath":"/opt"`, 1),
		strings.Replace(string(m.Canonical()), `"keyGlobs":["**/pom.xml",".mvn/**","mvnw"]`, `"keyGlobs":null`, 1),
		strings.Replace(string(m.Canonical()), `"cachePath":"/deps"`, `"cachePath":"/deps","prefetch":[["mvn"]]`, 1),
	} {
		if _, err := ParseManifest([]byte(bad)); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func TestInvalidDependenciesSectionsAreRefused(t *testing.T) {
	globs := make([]string, MaxDependencyKeyGlobs+1)
	for i := range globs {
		globs[i] = "m" + strings.Repeat("x", i) + "/pom.xml"
	}
	for name, change := range map[string]func(*Dependencies){
		"relative cache":  func(d *Dependencies) { d.CachePath = "deps" },
		"no cache":        func(d *Dependencies) { d.CachePath = "" },
		"root cache":      func(d *Dependencies) { d.CachePath = "/" },
		"workspace cache": func(d *Dependencies) { d.CachePath = "/workspaces/deps" },
		"scratch cache":   func(d *Dependencies) { d.CachePath = "/tmp" },
		"runner cache":    func(d *Dependencies) { d.CachePath = "/runner/m2" },
		"settings cache":  func(d *Dependencies) { d.CachePath = "/etc/ai-sdlc/tests" },
		"identity cache":  func(d *Dependencies) { d.CachePath = "/var/run/ai-sdlc/pod" },
		"binary cache":    func(d *Dependencies) { d.CachePath = "/usr/bin" },
		"library cache":   func(d *Dependencies) { d.CachePath = "/usr/lib/jvm" },
		"usr cache":       func(d *Dependencies) { d.CachePath = "/usr" },
		"var cache":       func(d *Dependencies) { d.CachePath = "/var" },
		"traversal cache": func(d *Dependencies) { d.CachePath = "/deps/../tmp" },
		"trailing slash":  func(d *Dependencies) { d.CachePath = "/deps/" },
		"deep cache":      func(d *Dependencies) { d.CachePath = strings.Repeat("/d", 17) },
		"no key globs":    func(d *Dependencies) { d.KeyGlobs = nil },
		"many key globs":  func(d *Dependencies) { d.KeyGlobs = globs },
		"duplicate glob":  func(d *Dependencies) { d.KeyGlobs = []string{"pom.xml", "pom.xml"} },
		"traversal glob":  func(d *Dependencies) { d.KeyGlobs = []string{"../pom.xml"} },
		"git glob":        func(d *Dependencies) { d.KeyGlobs = []string{".git/config"} },
		"class glob":      func(d *Dependencies) { d.KeyGlobs = []string{"[a-z]/pom.xml"} },
		"empty glob":      func(d *Dependencies) { d.KeyGlobs = []string{""} },
	} {
		m := withDependencies()
		change(m.Verification.Dependencies)
		if m.Validate() == nil || m.Verification.Validate() == nil {
			t.Fatal("accepted", name)
		}
	}
	m := withDependencies()
	m.Verification.Dependencies.CachePath = "/opt/ai-sdlc/maven-cache"
	m.Verification.Dependencies.KeyGlobs = globs[:MaxDependencyKeyGlobs]
	if err := m.Validate(); err != nil {
		t.Fatal("refused the largest valid section", err)
	}
}

func TestDependencyFilesAreHarness(t *testing.T) {
	v := *withDependencies().Verification
	for _, file := range []string{"pom.xml", "rest-villains/pom.xml", ".mvn/wrapper/maven-wrapper.properties", "mvnw"} {
		if !v.MatchesDependencies(file) || !v.MatchesHarness(file) {
			t.Fatal("dependency file is not harness", file)
		}
	}
	for _, file := range []string{"rest-villains/src/main/java/A.java", "mvnw.cmd", "../pom.xml"} {
		if v.MatchesDependencies(file) || v.MatchesHarness(file) {
			t.Fatal("not a dependency file", file)
		}
	}
	if generic().Verification.MatchesDependencies("pom.xml") {
		t.Fatal("a manifest without dependencies has dependency files")
	}
}

// The key is a documented text format; tools/test_dependency_cache_install.py
// checks the same vector, so the operator's prefetch and the verifier name
// the same cache.
func TestDependencyKeyIsStableAndCoversItsInputs(t *testing.T) {
	v := *withDependencies().Verification
	files := []DependencyFile{
		{Path: "rest-villains/pom.xml", Data: []byte("<project>villains</project>\n")},
		{Path: "pom.xml", Data: []byte("<project>root</project>\n")},
		{Path: ".mvn/wrapper/maven-wrapper.properties", Data: []byte("distributionType=only-script\n")},
		{Path: "rest-villains/src/main/java/A.java", Data: []byte("class A {}\n")},
	}
	key, ok := v.DependencyKey(files)
	const want = "dc42c7e381a6295819ee1e442d42f621130901df35f6b4930b5598a5d28accea"
	if !ok || key != want {
		t.Fatal("dependency key changed:", key)
	}
	reordered := []DependencyFile{files[3], files[1], files[0], files[2]}
	if again, _ := v.DependencyKey(reordered); again != key {
		t.Fatal("key depends on file order")
	}
	source := append([]DependencyFile{}, files...)
	source[3].Data = []byte("class A { int x; }\n")
	if again, _ := v.DependencyKey(source); again != key {
		t.Fatal("a source file changed the key")
	}
	for name, change := range map[string]func(*Verification, []DependencyFile) []DependencyFile{
		"pom": func(_ *Verification, f []DependencyFile) []DependencyFile {
			f[0].Data = []byte("<project>v2</project>\n")
			return f
		},
		"new pom": func(_ *Verification, f []DependencyFile) []DependencyFile {
			return append(f, DependencyFile{"rest-heroes/pom.xml", nil})
		},
		"image": func(v *Verification, f []DependencyFile) []DependencyFile {
			v.Image = strings.Replace(v.Image, "b", "c", 1)
			return f
		},
		"globs": func(v *Verification, f []DependencyFile) []DependencyFile {
			v.Dependencies.KeyGlobs = []string{"**/pom.xml"}
			return f
		},
		"cache path": func(v *Verification, f []DependencyFile) []DependencyFile {
			v.Dependencies.CachePath = "/m2"
			return f
		},
	} {
		changed := *withDependencies().Verification
		deps := *changed.Dependencies
		changed.Dependencies = &deps
		if got, ok := changed.DependencyKey(change(&changed, append([]DependencyFile{}, files...))); !ok || got == key {
			t.Fatal("key ignores", name)
		}
	}
	if _, ok := v.DependencyKey(append(files, files[0])); ok {
		t.Fatal("duplicate path accepted")
	}
	if _, ok := v.DependencyKey([]DependencyFile{{Path: "../pom.xml"}}); ok {
		t.Fatal("unclean path accepted")
	}
	if _, ok := generic().Verification.DependencyKey(files); ok {
		t.Fatal("a key without a dependencies section")
	}
	if DependencyClaimName(key) != "deps-"+key || !ValidDependencyClaimName(DependencyClaimName(key)) ||
		DependencyClaimName("x") != "" || ValidDependencyClaimName("deps-x") {
		t.Fatal("claim name")
	}
}

// The Maven example is the reference for verification.dependencies: it must
// parse, mount its cache where its offline command reads it, and classify
// its dependency files as harness.
func TestMavenExampleManifestParses(t *testing.T) {
	raw, err := os.ReadFile("../../../../examples/quarkus-super-heroes-rest-villains.project.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatal(err)
	}
	d := m.Verification.Dependencies
	if d == nil || !slices.Contains(m.Verification.Command, "-Dmaven.repo.local.tail="+d.CachePath) || !slices.Contains(m.Verification.Command, "-o") ||
		!m.Verification.MatchesHarness("rest-villains/pom.xml") || !m.Verification.MatchesHarness(".mvn/wrapper/maven-wrapper.properties") ||
		m.Publication.Allows("rest-villains/pom.xml") || !m.Verification.MatchesTest("rest-villains/src/test/java/A.java") {
		t.Fatalf("unexpected Maven example manifest: %+v", m)
	}
}

// The maven-dependencies Task fills the cache per module, from the module
// directory. A reactor selection from the root reads every module's model,
// so a manifest that combines the two is refused with a message that names
// the per-module form; the same command without a cache is unaffected.
func TestReactorSelectionWithAPerModuleCacheIsRefused(t *testing.T) {
	maven := []string{"mvn", "-B", "-o", "-Dmaven.repo.local=/tmp/m2", "-Dmaven.repo.local.tail=/deps"}
	for name, command := range map[string][]string{
		"short option":        append(append([]string{}, maven...), "-pl", "rest-villains", "test"),
		"long option":         append(append([]string{}, maven...), "--projects", "a,b", "test"),
		"long option equals":  append(append([]string{}, maven...), "--projects=a,b", "test"),
		"wrapper":             {"./mvnw", "-o", "-pl", "a", "test"},
		"wrapper path":        {"/workspaces/repository/mvnw", "-o", "--projects", "a", "test"},
		"daemon":              {"mvnd", "-o", "-pl", "a", "test"},
		"shell script":        {"sh", "-c", "mvn -o -pl a,b test"},
		"shell sequence":      {"/bin/bash", "-c", "set -e; cd x && ./mvnw -o -f a/pom.xml test; mvn -o -pl b test"},
		"quoted in script":    {"sh", "-c", "exec 'mvn' \"-pl\" a test"},
		"env prefix":          {"env", "MAVEN_OPTS=-Xmx1g", "mvn", "-o", "-pl", "a", "test"},
		"env MAVEN_ARGS":      {"env", "MAVEN_ARGS=--projects=a", "mvn", "-o", "test"},
		"script MAVEN_ARGS":   {"sh", "-c", "MAVEN_ARGS=-pl\\ a mvn -o test"},
		"quoted concat":       {"/bin/bash", "-c", "mvn -o --pro'jects'=a test"},
		"double concat":       {"sh", "-c", `mvn -o --pro"jects"=a test`},
		"escaped":             {"sh", "-c", `mvn -o -\pl a test`},
		"single-dash long":    {"mvn", "-o", "-projects", "a", "test"},
		"single-dash equals":  {"mvn", "-o", "-projects=a", "test"},
		"resume short":        {"mvn", "-o", "-rf", ":a", "test"},
		"resume long":         {"mvn", "-o", "--resume-from", "a", "test"},
		"resume long equals":  {"mvn", "-o", "--resume-from=a", "test"},
		"resume single dash":  {"mvn", "-o", "-resume-from=a", "test"},
		"env resume":          {"env", "MAVEN_ARGS=-rf :a", "mvn", "-o", "test"},
		"quoted separator":    {"sh", "-c", "mvn -o '-Dlabel=a;b' -pl a test"},
		"escaped separator":   {"sh", "-c", `mvn -o -Dlabel=a\;b -pl a test`},
		"literal argv pipe":   {"mvn", "-Dpattern=a|b", "--projects=rest-villains", "test"},
		"second command":      {"sh", "-c", "mvn -o -f a/pom.xml test; mvn -o -pl b test"},
		"combined shell flag": {"bash", "-ec", "mvn -o -pl a test"},
		"env then shell":      {"env", "FOO=1", "sh", "-c", "mvn -o -pl a test"},
		"timeout duration":    {"timeout", "600", "mvn", "-o", "-pl", "a", "test"},
		"dash c not a shell":  {"mvn", "-o", "-c", "x|y", "-pl", "a", "test"},
		"env options":         {"env", "-i", "MAVEN_ARGS=-pl a", "mvn", "-o", "test"},
		"double-dash pl":      {"mvn", "-o", "--pl", "a", "test"},
		"double-dash pl eq":   {"mvn", "-o", "--pl=a", "test"},
		"double-dash rf":      {"mvn", "-o", "--rf", ":a", "test"},
		"double-dash rf eq":   {"mvn", "-o", "--rf=:a", "test"},
	} {
		m := withDependencies()
		m.Verification.Command = command
		err := m.Validate()
		if !errors.Is(err, ErrReactorSelection) || !errors.Is(err, ErrManifest) {
			t.Fatalf("%s: got %v", name, err)
		}
		if _, err := ParseManifest(m.Canonical()); !errors.Is(err, ErrReactorSelection) {
			t.Fatalf("%s: ParseManifest got %v", name, err)
		}
		m.Verification.Dependencies = nil
		if err := m.Validate(); err != nil {
			t.Fatalf("%s without a cache: %v", name, err)
		}
	}
	m := withDependencies()
	m.Verification.Command = []string{"sh", "-c", "rm -rf target && mvn -o -rf :b test"}
	if err := m.Validate(); !errors.Is(err, ErrReactorSelection) || !strings.Contains(err.Error(), `(found "-rf")`) ||
		!strings.Contains(err.Error(), "-f <module>/pom.xml") {
		t.Fatal("the refusal must name the option and the per-module form:", err)
	}
	m.Verification.Command = []string{"mvn", "--pl", "a"}
	if err := m.Validate(); !strings.Contains(err.Error(), `(found "--pl")`) {
		t.Fatal(err)
	}
	// Analysis commands run offline against the same cache.
	m = withDependencies()
	m.Verification.Analysis = &Analysis{Commands: [][]string{{"mvn", "-o", "-pl", "b", "verify"}}, TimeoutSeconds: 60}
	if err := m.Validate(); !errors.Is(err, ErrReactorSelection) {
		t.Fatal("a selection in an analysis command was accepted:", err)
	}
	// MAVEN_ARGS is prepended by Maven 3.9, so a selection there counts.
	m = withDependencies()
	m.Verification.Env = map[string]string{"MAVEN_ARGS": "-B -pl rest-villains"}
	if !errors.Is(m.Validate(), ErrReactorSelection) {
		t.Fatal("a selection in MAVEN_ARGS was accepted")
	}
}

func TestPerModuleAndNonMavenCommandsWithACacheAreAccepted(t *testing.T) {
	for name, command := range map[string][]string{
		"module pom":         {"mvn", "-B", "-o", "-Dmaven.repo.local.tail=/deps", "-f", "rest-villains/pom.xml", "test"},
		"whole reactor":      {"mvn", "-o", "test"},
		"per-module script":  {"sh", "-c", "mvn -o -f rest-villains/pom.xml test && mvn -o -f rest-heroes/pom.xml test"},
		"profile option":     {"mvn", "-o", "-P", "ci", "-ntp", "test"},
		"selection, no mvn":  {"npm", "test", "--", "-pl"},
		"maven word in path": {"/opt/mvn-tools/run", "-pl"},
		"property value":     {"mvn", "-o", "-Dprojects.list=-plain", "test"},
		"quoted module pom":  {"sh", "-c", "mvn -o -f 'a/pom.xml' test"},
		"other env args":     {"env", "MAVEN_ARGS=-B", "MAVEN_OPTS=-Xmx1g", "mvn", "-f", "a/pom.xml", "test"},
		"rm -rf before mvn":  {"sh", "-c", "rm -rf target && mvn -o -f a/pom.xml test"},
		"maven as argument":  {"sh", "-c", "printf '%s' mvn -pl; mvn -o -f a/pom.xml test"},
		"echo mvn":           {"sh", "-c", "echo mvn -pl a && mvn -o -f a/pom.xml test"},
		"script arguments":   {"sh", "-c", "mvn -o -f \"$1\" test", "sh", "-pl"},
		// Options of the program that starts Maven are not Maven's.
		"launcher options":   {"timeout", "--pl", "600", "mvn", "-o", "-f", "a/pom.xml", "test"},
		"cp -rf after mvn":   {"sh", "-c", "mvn -o -f a/pom.xml test; cp -rf a b"},
		"other tools":        {"sh", "-c", "date --rfc-3339=s | tee x && docker --platform linux/amd64 x; mvn -o test"},
		"plugin-like option": {"mvn", "-o", "--plugin-x", "-platform", "-rfc", "test"},
		"projects property":  {"mvn", "-o", "-Dprojects=a", "-Dresume-from=x", "test"},
		"projects in value":  {"mvn", "-o", "-f", "projects/pom.xml", "test"},
	} {
		m := withDependencies()
		m.Verification.Command = command
		if err := m.Validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	m := withDependencies()
	m.Verification.Env = map[string]string{"MAVEN_ARGS": "-pl a"}
	m.Verification.Command = []string{"npm", "test"}
	if err := m.Validate(); err != nil {
		t.Fatal("MAVEN_ARGS without a Maven command:", err)
	}
}

// A newline ends a shell command. Manifest commands cannot hold one (control
// characters are refused), but the tokenizer must still split on it, like
// the installer's.
func TestShellCommandsSplitOnNewlines(t *testing.T) {
	got := shellCommands("mvn -o -f a/pom.xml test\necho -pl done\nmvn -o -pl b test")
	if fmt.Sprint(got) != "[[mvn -o -f a/pom.xml test] [echo -pl done] [mvn -o -pl b test]]" {
		t.Fatal(got)
	}
	if got := shellCommands("mvn -o \\\n-pl b"); fmt.Sprint(got) != "[[mvn -o -pl b]]" {
		t.Fatal("an escaped newline continues the command:", got)
	}
}

// Issue #882: the shell forms the first parity guard missed. Compound
// commands, wrapper options that take a value (getopt clusters, unique long
// prefixes), redirections, shell option clusters, MAVEN_ARGS set by an
// earlier command, nested shells and eval are read; a program the check
// cannot read (an expansion, a command substitution, env -S, xargs, shells
// nested too deep) is refused rather than guessed. The vectors are shared
// with the installer's tests (tools/test_dependency_cache_install.py).
// Without a cache, all of them are accepted.
func TestReactorSelectionVectorsSharedWithTheInstaller(t *testing.T) {
	raw, err := os.ReadFile("testdata/reactor-selection-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		Name, Result, Found string
		Command             []string
	}
	if err := json.Unmarshal(raw, &vectors); err != nil || len(vectors) < 100 {
		t.Fatal("vectors", err, len(vectors))
	}
	for _, c := range vectors {
		m := withDependencies()
		m.Verification.Command = c.Command
		err := m.Validate()
		switch c.Result {
		case "selection":
			if !errors.Is(err, ErrReactorSelection) || !errors.Is(err, ErrManifest) || strings.Contains(err.Error(), "check cannot read") ||
				(c.Found != "" && !strings.Contains(err.Error(), fmt.Sprintf("(found %q)", c.Found))) {
				t.Fatalf("%s: got %v", c.Name, err)
			}
		case "unreadable":
			// The word is manifest content and is never quoted (issue #1839).
			if !errors.Is(err, ErrReactorSelection) || !errors.Is(err, ErrManifest) || !strings.Contains(err.Error(), "(found ") ||
				(c.Found != "" && strings.Contains(err.Error(), fmt.Sprintf("%q", c.Found))) ||
				!strings.Contains(err.Error(), "check cannot read") || strings.Contains(err.Error(), "selects Maven reactor projects") {
				t.Fatalf("%s: got %v", c.Name, err)
			}
		case "accepted":
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			continue
		default:
			t.Fatal("unknown result", c.Name)
		}
		if _, err := ParseManifest(m.Canonical()); !errors.Is(err, ErrReactorSelection) {
			t.Fatalf("%s: ParseManifest got %v", c.Name, err)
		}
		m.Verification.Dependencies = nil
		if err := m.Validate(); err != nil {
			t.Fatalf("%s without a cache: %v", c.Name, err)
		}
	}
}

// The nesting bound: one level less is still read, and analysis commands are
// read the same way.
func TestShellNestingBoundAndAnalysisCommands(t *testing.T) {
	m := withDependencies()
	shallow := "mvn -o -f a/pom.xml test"
	for i := 0; i < maxShellDepth-1; i++ {
		shallow = "sh -c " + strconv.Quote(shallow)
	}
	m.Verification.Command = []string{"sh", "-c", shallow}
	if err := m.Validate(); err != nil {
		t.Fatal("nesting within the bound:", err)
	}
	m.Verification.Command = []string{"sh", "-c", strings.Replace(shallow, "-f a/pom.xml", "-pl a", 1)}
	if err := m.Validate(); !errors.Is(err, ErrReactorSelection) || strings.Contains(err.Error(), "check cannot read") {
		t.Fatal("a selection within the bound:", err)
	}
	m.Verification.Command = []string{"sh", "-c", "sh -c " + strconv.Quote(shallow)}
	if err := m.Validate(); !strings.Contains(err.Error(), "check cannot read") {
		t.Fatal("nesting past the bound:", err)
	}
	m = withDependencies()
	m.Verification.Analysis = &Analysis{Commands: [][]string{{"sh", "-c", "$LINT"}}, TimeoutSeconds: 60}
	if err := m.Validate(); !errors.Is(err, ErrReactorSelection) {
		t.Fatal("an unreadable analysis command was accepted:", err)
	}
}

// Random words drawn from the parser's own vocabulary never make it panic
// (the installer's test does the same for its parser).
func TestReactorSelectionParserNeverPanics(t *testing.T) {
	vocabulary := []string{"sh", "bash", "-c", "-ec", "-euo", "pipefail", "--", "-", "+e", "-o", "--rcfile", "eval", "env", "-S", "-iu", "--spl",
		"--unse", "nice", "-n", "timeout", "600", "-s", "--sig=KILL", "time", "--f", "stdbuf", "-oL", "xargs", "exec", "-a", "mvn", "./mvnw", "-pl",
		"--projects=a", "-rf", "a", "MAVEN_ARGS=-pl a", "MAVEN_ARGS+=x", "x=1", "if", "then", "fi", "do", "{", "!", ">", ">log", "2>&1", "&>f",
		"$M", "`", "$(", "'", "\"", "\\", ";", "&", "|", "#", "\n", "(", ")", "-f", "a/pom.xml", "test"}
	random := rand.New(rand.NewPCG(904, 882))
	for i := 0; i < 20000; i++ {
		argv := make([]string, 1+random.IntN(8))
		for j := range argv {
			argv[j] = vocabulary[random.IntN(len(vocabulary))]
		}
		if random.IntN(2) == 0 {
			script := make([]string, random.IntN(10))
			for j := range script {
				script[j] = vocabulary[random.IntN(len(vocabulary))]
			}
			argv = append([]string{"sh", "-c", strings.Join(script, " ")}, argv...)
		}
		selectsReactorProjects(Verification{Command: argv})
	}
}

// A comment runs to the end of its line, and only a # that starts a word
// opens one.
func TestShellCommandsSkipComments(t *testing.T) {
	got := shellCommands("# uses `date`\nmvn -o -pl a test # x; mvn -o -pl b\necho a#b")
	if fmt.Sprint(got) != "[[mvn -o -pl a test] [echo a#b]]" {
		t.Fatal(got)
	}
	if got := shellCommands(`echo '#' "#" \# x`); fmt.Sprint(got) != "[[echo # # # x]]" {
		t.Fatal("a quoted or escaped # is a word:", got)
	}
}
