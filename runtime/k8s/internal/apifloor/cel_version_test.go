package apifloor

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// cel.dev/cel-go is the test-side oracle for admission policies (apifloor,
// buildworkload, podtransport, tektontasks) and must match the version
// vendored by the target Kubernetes minor release so test evaluation matches
// the API server's own CEL (#1791).
//
// When bumping k8s.io/* to a new minor v0.N (Kubernetes v1.N.0):
//  1. Look up cel.dev/cel-go in https://raw.githubusercontent.com/kubernetes/kubernetes/v1.N.0/go.mod
//  2. Run `go get cel.dev/cel-go@<version> && go mod tidy` in runtime/k8s
//  3. Update celPinK8sMinor and celPinVersion below.
const (
	celPinK8sMinor = "v0.38"
	celPinVersion  = "v0.33.4"
)

var (
	k8sAlignedModules = []string{"k8s.io/api", "k8s.io/apimachinery", "k8s.io/client-go"}
	k8sMinorPattern   = regexp.MustCompile(`^(v0\.[0-9]+)\.[0-9]+$`)
)

type parsedGoMod struct {
	requires map[string]string
	replaces map[string]bool
}

func parseGoMod(text string) (parsedGoMod, error) {
	mod := parsedGoMod{
		requires: map[string]string{},
		replaces: map[string]bool{},
	}
	var block string
	for lineNum, raw := range strings.Split(text, "\n") {
		line := raw
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if block != "" {
			if line == ")" {
				block = ""
				continue
			}
			if err := recordGoModDirective(&mod, block, line, lineNum+1); err != nil {
				return parsedGoMod{}, err
			}
			continue
		}
		fields := strings.Fields(line)
		switch fields[0] {
		case "require", "replace":
			if len(fields) == 2 && fields[1] == "(" {
				block = fields[0]
				continue
			}
			if len(fields) >= 2 && strings.HasPrefix(fields[1], "(") {
				return parsedGoMod{}, fmt.Errorf("line %d: malformed %s block %q", lineNum+1, fields[0], line)
			}
			rest := strings.TrimSpace(strings.TrimPrefix(line, fields[0]))
			if err := recordGoModDirective(&mod, fields[0], rest, lineNum+1); err != nil {
				return parsedGoMod{}, err
			}
		}
	}
	if block != "" {
		return parsedGoMod{}, fmt.Errorf("unterminated %s block", block)
	}
	return mod, nil
}

func recordGoModDirective(mod *parsedGoMod, kind, body string, lineNum int) error {
	fields := strings.Fields(body)
	if len(fields) < 2 {
		return fmt.Errorf("line %d: malformed %s entry %q", lineNum, kind, body)
	}
	path := strings.Trim(fields[0], `"`)
	switch kind {
	case "require":
		mod.requires[path] = fields[1]
	case "replace":
		mod.replaces[path] = true
	}
	return nil
}

func checkCELGoAlignment(goModText, wantK8sMinor, wantCELVersion string) error {
	mod, err := parseGoMod(goModText)
	if err != nil {
		return fmt.Errorf("parse go.mod: %w", err)
	}
	for _, k8sMod := range k8sAlignedModules {
		ver, ok := mod.requires[k8sMod]
		if !ok {
			return fmt.Errorf("runtime/k8s/go.mod does not require %s", k8sMod)
		}
		m := k8sMinorPattern.FindStringSubmatch(ver)
		if m == nil {
			return fmt.Errorf("%s version %q does not match v0.<minor>.<patch>", k8sMod, ver)
		}
		if m[1] != wantK8sMinor {
			k8sReleaseMinor := strings.TrimPrefix(m[1], "v0.")
			return fmt.Errorf(
				"%s is %s (minor %s), but the cel.dev/cel-go alignment pin is recorded for k8s.io minor %s; "+
					"check cel.dev/cel-go in kubernetes/kubernetes v1.%s.0 go.mod, update runtime/k8s/go.mod, and update celPinK8sMinor/celPinVersion",
				k8sMod, ver, m[1], wantK8sMinor, k8sReleaseMinor,
			)
		}
	}
	if mod.replaces["cel.dev/cel-go"] {
		return fmt.Errorf("runtime/k8s/go.mod must not use a replace directive for cel.dev/cel-go")
	}
	celVer, ok := mod.requires["cel.dev/cel-go"]
	if !ok {
		return fmt.Errorf("runtime/k8s/go.mod does not require cel.dev/cel-go")
	}
	if celVer != wantCELVersion {
		k8sReleaseMinor := strings.TrimPrefix(wantK8sMinor, "v0.")
		return fmt.Errorf(
			"cel.dev/cel-go is %s in runtime/k8s/go.mod, want %s (vendored by kubernetes v1.%s.0)",
			celVer, wantCELVersion, k8sReleaseMinor,
		)
	}
	return nil
}

type dependabotConfig struct {
	Updates []struct {
		PackageEcosystem string `yaml:"package-ecosystem"`
		Directory        string `yaml:"directory"`
		Ignore           []struct {
			DependencyName string   `yaml:"dependency-name"`
			UpdateTypes    []string `yaml:"update-types"`
			Versions       []string `yaml:"versions"`
		} `yaml:"ignore"`
	} `yaml:"updates"`
}

func checkDependabotIgnoresCELGo(yamlText string) error {
	var cfg dependabotConfig
	if err := yaml.Unmarshal([]byte(yamlText), &cfg); err != nil {
		return fmt.Errorf("parse .github/dependabot.yml: %w", err)
	}
	foundEntry := false
	for _, u := range cfg.Updates {
		if u.PackageEcosystem == "gomod" && u.Directory == "/runtime/k8s" {
			foundEntry = true
			for _, ig := range u.Ignore {
				if ig.DependencyName == "cel.dev/cel-go" && len(ig.UpdateTypes) == 0 && len(ig.Versions) == 0 {
					return nil
				}
			}
			return fmt.Errorf(".github/dependabot.yml gomod /runtime/k8s entry must ignore cel.dev/cel-go so Dependabot does not drift it ahead of the k8s.io minor's vendored version (#1791)")
		}
	}
	if !foundEntry {
		return fmt.Errorf(".github/dependabot.yml has no gomod entry for /runtime/k8s")
	}
	return nil
}

func TestCELGoVersionAlignedWithKubernetes(t *testing.T) {
	goModPath := filepath.Join("..", "..", "go.mod")
	data, err := os.ReadFile(goModPath)
	if err != nil {
		t.Fatalf("read %s: %v", goModPath, err)
	}
	if err := checkCELGoAlignment(string(data), celPinK8sMinor, celPinVersion); err != nil {
		t.Fatal(err)
	}

	dependabotPath := filepath.Join("..", "..", "..", "..", ".github", "dependabot.yml")
	depData, err := os.ReadFile(dependabotPath)
	if err != nil {
		t.Fatalf("read %s: %v", dependabotPath, err)
	}
	if err := checkDependabotIgnoresCELGo(string(depData)); err != nil {
		t.Fatal(err)
	}
}

func TestCheckCELGoAlignmentRules(t *testing.T) {
	valid := `module example.com/test

go 1.27.0

require (
	cel.dev/cel-go v0.33.4 // pinned to k8s v1.38.0
	k8s.io/api v0.38.0
	k8s.io/apimachinery v0.38.0
	k8s.io/client-go v0.38.0
)
`
	if err := checkCELGoAlignment(valid, "v0.38", "v0.33.4"); err != nil {
		t.Fatalf("valid go.mod rejected: %v", err)
	}

	singleLine := `module example.com/test
require cel.dev/cel-go v0.33.4
require k8s.io/api v0.38.2
require k8s.io/apimachinery v0.38.2
require k8s.io/client-go v0.38.2
`
	if err := checkCELGoAlignment(singleLine, "v0.38", "v0.33.4"); err != nil {
		t.Fatalf("single-line require go.mod rejected: %v", err)
	}

	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "cel-go behind vendored version",
			content: strings.Replace(valid, "cel.dev/cel-go v0.33.4", "cel.dev/cel-go v0.32.0", 1),
			wantErr: "cel.dev/cel-go is v0.32.0",
		},
		{
			name: "cel-go ahead of vendored version",
			content: strings.Replace(valid, "cel.dev/cel-go v0.33.4", "cel.dev/cel-go v0.34.0", 1),
			wantErr: "cel.dev/cel-go is v0.34.0",
		},
		{
			name: "k8s.io minor bumped without updating pin",
			content: strings.ReplaceAll(valid, "v0.38.0", "v0.39.0"),
			wantErr: "minor v0.39",
		},
		{
			name: "mismatched k8s.io minor",
			content: strings.Replace(valid, "k8s.io/client-go v0.38.0", "k8s.io/client-go v0.39.0", 1),
			wantErr: "k8s.io/client-go is v0.39.0",
		},
		{
			name: "missing cel-go",
			content: strings.Replace(valid, "\tcel.dev/cel-go v0.33.4 // pinned to k8s v1.38.0\n", "", 1),
			wantErr: "does not require cel.dev/cel-go",
		},
		{
			name: "replace directive on cel-go",
			content: valid + "\nreplace cel.dev/cel-go => ../local-cel\n",
			wantErr: "replace directive",
		},
		{
			name: "unterminated require block",
			content: "module example.com/test\nrequire (\n\tcel.dev/cel-go v0.33.4\n",
			wantErr: "unterminated require block",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkCELGoAlignment(tc.content, "v0.38", "v0.33.4")
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}

func TestCheckDependabotIgnoresCELGoRules(t *testing.T) {
	valid := `version: 2
updates:
  - package-ecosystem: gomod
    directory: /runtime/k8s
    ignore:
      - dependency-name: "cel.dev/cel-go"
`
	if err := checkDependabotIgnoresCELGo(valid); err != nil {
		t.Fatalf("valid dependabot.yml rejected: %v", err)
	}

	cases := []struct {
		name    string
		content string
		wantErr string
	}{
		{
			name: "missing ignore",
			content: `version: 2
updates:
  - package-ecosystem: gomod
    directory: /runtime/k8s
`,
			wantErr: "must ignore cel.dev/cel-go",
		},
		{
			name: "partial ignore with update-types",
			content: `version: 2
updates:
  - package-ecosystem: gomod
    directory: /runtime/k8s
    ignore:
      - dependency-name: "cel.dev/cel-go"
        update-types: ["version-update:semver-major"]
`,
			wantErr: "must ignore cel.dev/cel-go",
		},
		{
			name: "missing gomod runtime/k8s entry",
			content: `version: 2
updates:
  - package-ecosystem: github-actions
    directory: /
`,
			wantErr: "no gomod entry",
		},
		{
			name:    "invalid yaml",
			content: "updates: [\n",
			wantErr: "parse .github/dependabot.yml",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkDependabotIgnoresCELGo(tc.content)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}
