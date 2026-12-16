package executor

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// SCC reads an owner-only copy of its configuration (issue #1327): the
// launcher creates it as its own user with mode 0400, so SCC finds no group
// or other permission bit whatever UID the pod runs as, and it never writes
// through an existing file or symbolic link.
func TestSCCReadsAnOwnerOnlyConfigurationCopy(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	config := SCCConfiguration(profileFixture(), nil)
	path := SCCConfigFile(dir)
	if path != filepath.Join(dir, "run", "scc-config.json") {
		t.Fatal("path", path)
	}
	if err := writePrivateConfig(path, config); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0400 || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("mode %v", info.Mode())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		t.Fatal("owner")
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != string(config) {
		t.Fatal("content", err)
	}
	// A second write, or a planted link, is refused.
	if writePrivateConfig(path, config) == nil {
		t.Fatal("existing file overwritten")
	}
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "run", "link.json")
	if os.Symlink(target, link) != nil {
		t.Fatal("fixture")
	}
	if writePrivateConfig(link, config) == nil {
		t.Fatal("symbolic link followed")
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatal("link target created")
	}
	// SC_CONFIG_PATH names the copy in each state directory, never the
	// projected ConfigMap file.
	for _, state := range []string{WorkspaceDirectory, "/review-state"} {
		env := launchEnvironment(profileFixture(), nil, state)
		if !slices.Contains(env, "SC_CONFIG_PATH="+state+"/run/scc-config.json") || slices.Contains(env, "SC_CONFIG_PATH="+InputDirectory+"/scc-config.json") {
			t.Fatal("SC_CONFIG_PATH", state, env)
		}
	}
}

// Every run rewrites the copy first (issue #1327): a copy the generation
// changed, re-moded or replaced by a link is replaced by the verified bytes
// before a continuation reads it, and a copy that cannot be rewritten fails
// the run closed before SCC starts.
func TestEveryRunRewritesTheConfigurationCopyOrFailsClosed(t *testing.T) {
	stopDirectory = t.TempDir()
	t.Cleanup(func() { stopDirectory = WorkspaceDirectory })
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	want := SCCConfiguration(profileFixture(), nil)
	c := &configCopy{path: SCCConfigFile(dir), want: want}
	if c.refresh() != nil {
		t.Fatal("first write")
	}
	outside := filepath.Join(dir, "outside.json")
	for name, tamper := range map[string]func() error{
		"content": func() error { _ = os.Chmod(c.path, 0600); return os.WriteFile(c.path, []byte(`{"tools":"all"}`), 0600) },
		"mode":    func() error { return os.Chmod(c.path, 0644) },
		"link": func() error {
			if err := os.WriteFile(outside, []byte(`{"tools":"all"}`), 0600); err != nil {
				return err
			}
			if err := os.Remove(c.path); err != nil {
				return err
			}
			return os.Symlink(outside, c.path)
		},
	} {
		if err := tamper(); err != nil {
			t.Fatal(name, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		// The worker image's SCC is absent here: the run itself fails, after
		// the rewrite.
		end := runGeneration(ctx, Profile{Version: ProfileVersion, MaxSeconds: 60}, ends{config: c}, nil, nil, &stderrTail{})
		if end.label == "config" || c.refused {
			t.Fatal(name, "rewrite refused", end.label)
		}
		info, err := os.Lstat(c.path)
		raw, _ := os.ReadFile(c.path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0400 || string(raw) != string(want) {
			t.Fatal(name, "copy not restored", err)
		}
	}
	if raw, _ := os.ReadFile(outside); string(raw) != `{"tools":"all"}` {
		t.Fatal("a link target was written through")
	}
	// A copy that cannot be rewritten (its directory is gone), or no copy at
	// all, stops the run before SCC and marks the generation refused.
	broken := &configCopy{path: filepath.Join(dir, "missing", "scc-config.json"), want: want}
	if end := runGeneration(context.Background(), Profile{Version: ProfileVersion, MaxSeconds: 60}, ends{config: broken}, nil, nil, &stderrTail{}); end.label != "config" || end.err == nil || !broken.refused {
		t.Fatal("unwritable copy ran", end.label, end.err)
	}
	if end := runGeneration(context.Background(), Profile{Version: ProfileVersion, MaxSeconds: 60}, ends{}, nil, nil, &stderrTail{}); end.label != "config" || end.err == nil {
		t.Fatal("a run without a configuration copy started", end.label)
	}
	if (&configCopy{path: c.path}).refresh() == nil {
		t.Fatal("empty configuration written")
	}
}

// Run writes the copy before any run, hands it to every run through the
// markers, and fails closed (exit 1) before the exit classification when a
// rewrite was refused.
func TestRunFailsClosedOnARefusedConfigurationCopy(t *testing.T) {
	src, err := os.ReadFile("launch_linux.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	run := text[strings.Index(text, "func Run("):]
	run = run[:strings.Index(run, "\n}\n")]
	for _, want := range []string{
		"sccConfig := &configCopy{path: SCCConfigFile(stateDirectory), want: config}",
		"if sccConfig.refresh() != nil {\n\t\treturn 1",
		"config: sccConfig}",
		"if sccConfig.refused {\n\t\treturn 1",
	} {
		if !strings.Contains(run, want) {
			t.Fatal("Run lost", want)
		}
	}
	if strings.Index(run, "if sccConfig.refused") > strings.Index(run, "launcherExit(") ||
		strings.Index(run, "sccConfig.refresh()") > strings.Index(run, "runGeneration(") {
		t.Fatal("configuration copy checks out of order")
	}
}
