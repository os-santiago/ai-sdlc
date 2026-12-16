package executor

import (
	"os"
	"path/filepath"
	"slices"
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
