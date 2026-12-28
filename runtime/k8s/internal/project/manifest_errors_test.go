package project

import (
	"errors"
	"strings"
	"testing"
)

func refusal(t *testing.T, m Manifest) error {
	t.Helper()
	_, err := ParseManifest(m.Canonical())
	if err == nil {
		t.Fatal("manifest accepted")
	}
	return err
}

// Every refusal names the field and the rule it breaks (issue #1839): an
// operator corrects the manifest from the message alone.
func TestRefusalsNameTheFieldAndTheBound(t *testing.T) {
	cases := map[string]struct {
		mutate func(*Manifest)
		want   string
	}{
		"timeout above": {func(m *Manifest) { m.Verification.TimeoutSeconds = 1200 },
			"verification.timeoutSeconds 1200 is outside 30..600"},
		"timeout below": {func(m *Manifest) { m.Verification.TimeoutSeconds = 29 },
			"verification.timeoutSeconds 29 is outside 30..600"},
		"cpu": {func(m *Manifest) { m.Verification.CPU = "16" },
			"verification.cpu must be a CPU quantity 1..8 or 1m..9999m"},
		"memory": {func(m *Manifest) { m.Verification.Memory = "65Gi" },
			"verification.memory must be a quantity 1Mi..99999Mi or 1Gi..64Gi"},
		"repeat zero": {func(m *Manifest) { m.Verification.Repeat = 0 },
			"verification.repeat 0 is outside 1..3"},
		"repeat above": {func(m *Manifest) { m.Verification.Repeat = 4 },
			"verification.repeat 4 is outside 1..3"},
		"network": {func(m *Manifest) { m.Verification.Network = "host" },
			"verification.network must be none"},
		"test glob": {func(m *Manifest) { m.Verification.TestGlobs = []string{"**/*_test.go", "a/**/**/b"} },
			"verification.testGlobs[1] uses ** other than as a whole segment, or repeats it"},
		"analysis timeout": {func(m *Manifest) {
			m.Verification.Analysis = &Analysis{Commands: [][]string{{"go", "vet", "./..."}}, TimeoutSeconds: 301}
		}, "verification.analysis.timeoutSeconds 301 is outside 10..300"},
		"analysis total": {func(m *Manifest) {
			m.Verification.Analysis = &Analysis{Commands: [][]string{{"a"}, {"b"}, {"c"}}, TimeoutSeconds: 250}
		}, "verification.analysis runs 3 commands x 250 s = 750 s, above the 600 s total"},
		"command argument": {func(m *Manifest) { m.Verification.Command = []string{"go", "", "./..."} },
			"verification.command argument 1 is empty"},
		"publication files": {func(m *Manifest) { m.Publication.MaxChangedFiles = 201 },
			"publication.maxChangedFiles 201 is outside 1..200"},
		"publication file bytes": {func(m *Manifest) { m.Publication.MaxFileBytes = 70000 },
			"publication.maxFileBytes 70000 is outside 1..maxChangedBytes (65536)"},
		"merge approvals": {func(m *Manifest) { m.Merge.HumanApprovals = 7 },
			"merge.humanApprovals 7 is outside 0..6"},
		"service port": {func(m *Manifest) {
			s := postgresService()
			s.Port = 80
			m.Verification.Services = []Service{s}
		}, "verification.services[0].port 80 is outside 1024..65535"},
		"service duplicate port": {func(m *Manifest) {
			a, b := postgresService(), postgresService()
			b.Name = "db2"
			m.Verification.Services = []Service{a, b}
		}, "verification.services[1].port 5432 repeats an earlier service's port"},
		"toolchain root": {func(m *Manifest) {
			m.Generation = &Generation{Toolchain: &Toolchain{Root: "/tmp/go", Path: []string{"bin"}}}
		}, "generation.toolchain.root is or is under /tmp"},
		"recipe marker": {func(m *Manifest) { m.Recipes = []Recipe{{Name: "oracle/v1", Marker: "maybe"}} },
			"recipes[0].marker must be required or none"},
	}
	for name, c := range cases {
		m := generic()
		c.mutate(&m)
		err := refusal(t, m)
		var fieldErr *FieldError
		if !errors.Is(err, ErrManifest) || !errors.As(err, &fieldErr) {
			t.Errorf("%s: not a field-named ErrManifest: %v", name, err)
			continue
		}
		if err.Error() != "invalid project manifest: "+c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, err.Error(), "invalid project manifest: "+c.want)
		}
	}
}

func TestDeliveryAndTektonRefusalsNameTheField(t *testing.T) {
	m := withDelivery()
	m.Delivery.RolloutSeconds = 1801
	if err := refusal(t, m); err.Error() != "invalid project manifest: delivery.rolloutSeconds 1801 is outside 30..1800" {
		t.Fatal(err)
	}
	m = withDelivery()
	m.Delivery.Modules[1].Port = 70000
	if err := refusal(t, m); err.Error() != "invalid project manifest: delivery.modules[1].port 70000 is outside 1..65535" {
		t.Fatal(err)
	}
	m = withTekton()
	m.Tekton.Post = []TektonInvocation{{Pipeline: TektonMavenBuildTest, Target: "rest-villains", Check: "not-required"}}
	if err := refusal(t, m); err.Error() != "invalid project manifest: tekton.post[0].check must be one of merge.required's contexts" {
		t.Fatal(err)
	}
}

// A refusal never quotes a string value from the manifest: values may carry
// secrets, and the installer prints the reason.
func TestFieldErrorsNeverEchoStringValues(t *testing.T) {
	secret := "ghp_" + strings.Repeat("Z", 36)
	cases := map[string]func(*Manifest){
		"env value":     func(m *Manifest) { m.Verification.Env = map[string]string{"TOKEN": secret + "\x00"} },
		"env reserved":  func(m *Manifest) { m.Verification.Env = map[string]string{"HOME": secret} },
		"env name":      func(m *Manifest) { m.Verification.Env = map[string]string{"bad" + secret: "x"} },
		"command arg":   func(m *Manifest) { m.Verification.Command = []string{"go", secret + "\u202e"} },
		"image":         func(m *Manifest) { m.Verification.Image = "registry.example/" + secret + ":latest" },
		"cpu":           func(m *Manifest) { m.Verification.CPU = secret },
		"working dir":   func(m *Manifest) { m.Verification.WorkingDir = "../" + secret },
		"allow glob":    func(m *Manifest) { m.Publication.Allow = []string{"/" + secret} },
		"check context": func(m *Manifest) { m.Merge.Required = []Check{{Context: secret + "\n", AppID: 1}} },
		"service env": func(m *Manifest) {
			s := postgresService()
			s.Env = map[string]string{"POSTGRES_PASSWORD": "$" + secret}
			m.Verification.Services = []Service{s}
		},
		"service arg": func(m *Manifest) {
			s := postgresService()
			s.Args = []string{"--password=$" + secret}
			m.Verification.Services = []Service{s}
		},
		"long env name": func(m *Manifest) {
			m.Verification.Env = map[string]string{"A" + strings.Repeat("B", 63): "\x01"}
		},
	}
	for name, mutate := range cases {
		m := generic()
		mutate(&m)
		err := refusal(t, m)
		var fieldErr *FieldError
		if !errors.As(err, &fieldErr) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "ZZZZ") {
			t.Errorf("%s: %q", name, err)
		}
	}
}

// With several refused entries in a map, the one named does not depend on
// map iteration order.
func TestMapRefusalsAreDeterministic(t *testing.T) {
	m := generic()
	m.Verification.Env = map[string]string{"ZED": "\x01", "ALPHA": "\x01", "MIDDLE": "\x01", "BETA": "\x01"}
	want := "invalid project manifest: verification.env.ALPHA holds a control or format character"
	for range 32 {
		if err := refusal(t, m); err.Error() != want {
			t.Fatalf("got %q", err)
		}
	}
}

func TestKeyFieldBoundsTheNamedKey(t *testing.T) {
	if got := keyField("tekton.modules", "rest-villains"); got != "tekton.modules.rest-villains" {
		t.Fatal(got)
	}
	if got := keyField("tekton.modules", strings.Repeat("a", maxNamedKeyBytes+1)); got != "tekton.modules[a key of 65 bytes]" {
		t.Fatal(got)
	}
}

// The reviewed sentinels keep their identity through ParseManifest.
func TestSentinelRefusalsKeepTheirIdentity(t *testing.T) {
	m := withServices(postgresService())
	m.Verification.Repeat, m.Verification.TimeoutSeconds = 3, 600
	if _, err := ParseManifest(m.Canonical()); err != ErrServiceBudget {
		t.Fatal("service budget sentinel lost", err)
	}
}

// No refusal ParseManifest can return quotes manifest content: not a field
// error, and not the reviewed sentinels and their wrapped forms
// (ErrReactorSelection with its found option, the unreadable-command error,
// ErrGenerationEnv, ErrGenerationLength, ErrServiceBudget).
func TestNoParseRefusalEchoesManifestContent(t *testing.T) {
	secret := "ghp_" + strings.Repeat("Y", 36)
	commands := map[string][]string{
		"attached selection value": {"mvn", "-o", "--projects=" + secret, "test"},
		"single-dash attached":     {"mvn", "-o", "-pl=" + secret, "test"},
		"resume from value":        {"mvn", "-o", "--resume-from=:" + secret, "test"},
		"assignment word":          {"env", "MAVEN_ARGS=--projects=" + secret, "mvn", "-o", "test"},
		"expansion program":        {"${TOKEN:-" + secret + "}", "test"},
		"command substitution":     {"sh", "-c", "$(echo " + secret + ") test"},
		"backquote":                {"sh", "-c", "`" + secret + "` test"},
		"env split string":         {"env", "--split-string=mvn -o -pl " + secret},
		"env -S cluster":           {"env", "-iS" + secret},
		"xargs path":               {"/opt/" + secret + "/xargs", "mvn"},
	}
	for name, command := range commands {
		m := withDependencies()
		m.Verification.Command = command
		_, err := ParseManifest(m.Canonical())
		if !errors.Is(err, ErrReactorSelection) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "YYYY") {
			t.Errorf("%s: %v", name, err)
		}
		// The same word in an analysis command.
		m = withDependencies()
		m.Verification.Analysis = &Analysis{Commands: [][]string{command}, TimeoutSeconds: 60}
		_, err = ParseManifest(m.Canonical())
		if !errors.Is(err, ErrReactorSelection) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s (analysis): %v", name, err)
		}
	}
	m := withDependencies()
	m.Verification.Env = map[string]string{"MAVEN_ARGS": "-o --projects=" + secret}
	if _, err := ParseManifest(m.Canonical()); !errors.Is(err, ErrReactorSelection) || strings.Contains(err.Error(), secret) {
		t.Error("manifest MAVEN_ARGS:", err)
	}
	m = withToolchain()
	m.Verification.Env = map[string]string{"GOFLAGS": "-modfile=/scratch/" + secret}
	if _, err := ParseManifest(m.Canonical()); !errors.Is(err, ErrGenerationEnv) || strings.Contains(err.Error(), secret) {
		t.Error("generation env:", err)
	}
	m = withServices(postgresService())
	m.Verification.Services[0].Env["POSTGRES_PASSWORD"] = secret
	m.Verification.Repeat, m.Verification.TimeoutSeconds = 3, 600
	if _, err := ParseManifest(m.Canonical()); !errors.Is(err, ErrServiceBudget) || strings.Contains(err.Error(), secret) {
		t.Error("service budget:", err)
	}
}

func TestReactorRefusalsNameOnlyFixedWords(t *testing.T) {
	secret := "ghp_" + strings.Repeat("X", 36)
	for word, want := range map[string]string{"-pl": "-pl", "--pl=" + secret: "--pl", "--projects=" + secret: "--projects",
		"-rf=:" + secret: "-rf", "--resume-from": "--resume-from"} {
		if got := selectionOption(word); got != want {
			t.Errorf("selectionOption(%q) = %q, want %q", word, got, want)
		}
	}
	for word, want := range map[string]string{
		"$(" + secret + ")": "a command substitution", "`" + secret: "a command substitution", "$" + secret: "a shell expansion",
		"/opt/" + secret + "/xargs": "a program that adds arguments (xargs)", "/opt/" + secret + "/bash": "shells nested more than 4 deep (bash)",
		"-S" + secret: "an env -S (--split-string) option", secret: "an unreadable word"} {
		if got := unreadableKind(word); got != want {
			t.Errorf("unreadableKind(%q) = %q, want %q", word, got, want)
		}
	}
}

func TestReservedEnvNamesAndRecipeCountAreNamed(t *testing.T) {
	m := generic()
	m.Verification.Env = map[string]string{"LD_PRELOAD": "/opt/x.so"}
	if err := refusal(t, m); err.Error() != "invalid project manifest: verification.env.LD_PRELOAD is reserved (HOME, TMPDIR, CI, LC_ALL, TZ and LD_* cannot be set)" {
		t.Fatal(err)
	}
	m = generic()
	for i := range 9 {
		m.Recipes = append(m.Recipes, Recipe{Name: "oracle" + string(rune('a'+i)) + "/v1", Marker: "none"})
	}
	if err := refusal(t, m); err.Error() != "invalid project manifest: recipes has 9 entries; it needs 0..8" {
		t.Fatal(err)
	}
}
