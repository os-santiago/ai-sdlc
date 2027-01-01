package executor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// sccConfigSeals are the seals making the verified configuration immutable.
const sccConfigSeals = unix.F_SEAL_SEAL | unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_WRITE

// SCC reads its verified configuration from an already-open descriptor it
// inherits (issue #1330): a sealed anonymous file with no filesystem path.
// It is a regular owner-only file (0400 — SCC warns on any group or other
// permission bit), it holds exactly the verified bytes, and SC_CONFIG_PATH
// names the child's descriptor, never a writable-directory copy.
func TestSCCReadsASealedConfigurationDescriptor(t *testing.T) {
	config := SCCConfiguration(profileFixture(), nil)
	c := &configCopy{want: config}
	if err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	defer c.file.Close()
	info, err := c.file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0400 || info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("mode %v", info.Mode())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		t.Fatal("owner")
	}
	if info.Size() != int64(len(config)) {
		t.Fatal("size", info.Size())
	}
	seals, err := unix.FcntlInt(c.file.Fd(), unix.F_GET_SEALS, 0)
	if err != nil || seals&sccConfigSeals != sccConfigSeals {
		t.Fatal("seals", seals, err)
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/self/fd/%d", c.file.Fd()))
	if err != nil || string(raw) != string(config) {
		t.Fatal("content", err)
	}
	// SC_CONFIG_PATH names the inherited descriptor — the ExtraFiles entry
	// the child sees as descriptor 3 — never a path in the state directory.
	for _, state := range []string{WorkspaceDirectory, "/review-state"} {
		env := launchEnvironment(profileFixture(), nil, state)
		if !slices.Contains(env, "SC_CONFIG_PATH="+sccConfigEnvPath) || slices.Contains(env, "SC_CONFIG_PATH="+state+"/run/scc-config.json") {
			t.Fatal("SC_CONFIG_PATH", state, env)
		}
	}
}

// The #1328 audit's residual window: a model-spawned process that escaped
// the run's process group shares the launcher's UID and could swap or
// rewrite a configuration copy between refresh and SCC's read. Against the
// sealed descriptor the same UID's strongest primitive — chmod the inode
// through /proc/self/fd, reopen it writable and write or truncate — leaves
// the verified bytes untouched.
func TestASameUIDProcessCannotSwapTheConfiguration(t *testing.T) {
	want := SCCConfiguration(profileFixture(), nil)
	c := &configCopy{want: want}
	if err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	defer c.file.Close()
	link := fmt.Sprintf("/proc/self/fd/%d", c.file.Fd())
	// The attacker finds the descriptor and gives the inode owner-write.
	r, err := os.Open(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Chmod(0600); err != nil {
		t.Fatal("the same UID can chmod the inode", err)
	}
	r.Close()
	// Reopening through the link now yields a writable descriptor; the
	// seals still refuse every change.
	if w, err := os.OpenFile(link, os.O_RDWR, 0); err == nil {
		n, werr := w.Write([]byte(`{"tampered":true}`))
		if werr == nil {
			w.Close()
			t.Fatal("a same-UID write changed the sealed configuration", n)
		}
		w.Close()
	}
	if err := os.WriteFile(link, []byte(`{"tampered":true}`), 0600); err == nil {
		t.Fatal("a same-UID write through the link succeeded")
	}
	if err := os.Truncate(link, 0); err == nil {
		t.Fatal("a same-UID truncate emptied the sealed configuration")
	}
	if _, err := unix.FcntlInt(c.file.Fd(), unix.F_ADD_SEALS, unix.F_SEAL_SHRINK); !errors.Is(err, unix.EPERM) {
		t.Fatal("the same UID removed the seals", err)
	}
	raw, err := os.ReadFile(link)
	if err != nil || string(raw) != string(want) {
		t.Fatal("configuration changed", err, string(raw))
	}
}

// The descriptor reaches SCC through ExtraFiles, and SC_CONFIG_PATH resolves
// it inside the child: a process given only the environment and the
// inherited descriptor reads the verified bytes and cannot write through it.
func TestTheChildReadsTheInheritedConfiguration(t *testing.T) {
	want := SCCConfiguration(profileFixture(), nil)
	c := &configCopy{want: want}
	if err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	defer c.file.Close()
	env := launchEnvironment(profileFixture(), nil, WorkspaceDirectory)
	var out bytes.Buffer
	label, err := runObserved(context.Background(), "/bin/sh", t.TempDir(), env,
		[]string{"-c", `cat "$SC_CONFIG_PATH" >&2`}, []*os.File{c.file}, &out)
	if err != nil || out.String() != string(want) {
		t.Fatal("child did not read the verified configuration", label, err)
	}
	label, err = runObserved(context.Background(), "/bin/sh", t.TempDir(), env,
		[]string{"-c", `printf tampered > "$SC_CONFIG_PATH" 2>/dev/null`}, []*os.File{c.file}, nil)
	if err == nil {
		t.Fatal("a child wrote through the sealed descriptor", label)
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/self/fd/%d", c.file.Fd()))
	if err != nil || string(raw) != string(want) {
		t.Fatal("configuration changed by a child write", err)
	}
}

// Every run seals the verified bytes into a fresh descriptor before SCC
// starts: a copy that cannot be prepared fails the run closed before SCC
// and marks the generation refused.
func TestEveryRunSealsAFreshConfigurationOrFailsClosed(t *testing.T) {
	stopDirectory = t.TempDir()
	t.Cleanup(func() { stopDirectory = WorkspaceDirectory })
	want := SCCConfiguration(profileFixture(), nil)
	c := &configCopy{want: want}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// The worker image's SCC is absent here: the run itself fails, after
	// the fresh descriptor was sealed.
	end := runGeneration(ctx, Profile{Version: ProfileVersion, MaxSeconds: 60}, ends{config: c}, nil, nil, &stderrTail{})
	if end.label == "config" || c.refused {
		t.Fatal("refresh refused", end.label)
	}
	first := c.file
	if err := c.refresh(); err != nil || c.file == first {
		t.Fatal("the run keeps a stale descriptor", err)
	}
	c.file.Close()
	// A copy that cannot be prepared, or no copy at all, stops the run
	// before SCC and marks the generation refused.
	broken := &configCopy{want: nil}
	if end := runGeneration(context.Background(), Profile{Version: ProfileVersion, MaxSeconds: 60}, ends{config: broken}, nil, nil, &stderrTail{}); end.label != "config" || end.err == nil || !broken.refused {
		t.Fatal("unsealable configuration ran", end.label, end.err)
	}
	if end := runGeneration(context.Background(), Profile{Version: ProfileVersion, MaxSeconds: 60}, ends{}, nil, nil, &stderrTail{}); end.label != "config" || end.err == nil {
		t.Fatal("a run without a configuration copy started", end.label)
	}
	if (&configCopy{}).refresh() == nil {
		t.Fatal("empty configuration sealed")
	}
}

// Run prepares the copy before any run, hands it to every run through the
// markers, and fails closed (exit 1) before the exit classification when a
// refresh was refused.
func TestRunFailsClosedOnARefusedConfigurationCopy(t *testing.T) {
	src, err := os.ReadFile("launch_linux.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	run := text[strings.Index(text, "func Run("):]
	run = run[:strings.Index(run, "\n}\n")]
	for _, want := range []string{
		// The verified configuration (SCCToolConfiguration of the same
		// inputs) plus the resolved baseline for the tools server.
		"sccConfig := &configCopy{want: sccRunConfiguration(p, a.Toolchain, a.Tools, baseline)}",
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
