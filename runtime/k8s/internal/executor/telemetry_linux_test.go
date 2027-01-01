package executor

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
)

// engineLine is the run summary v2 sc-agent-cli #643 recorded from a real
// run (exit 0), as the enginetelemetry tests use it.
func engineLine(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../enginetelemetry/testdata/valid-line.json")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(string(raw), "\n")
}

// fakeSCC is a stand-in SCC: it checks how the launcher handed it the
// descriptors, then runs body. It exits 97 when the hand-over is wrong:
//   - its arguments end with --telemetry-fd 4;
//   - descriptor 3 is the sealed configuration and reads back;
//   - descriptor 4 is a pipe opened write-only (O_ACCMODE 1 in fdinfo);
//   - it holds no other descriptor of that pipe (no read end, no copy).
//     Descriptors the test process itself inherited without close-on-exec
//     (a CI runner's) may be present, so only the pipe's are checked.
const fakeSCC = `
set -u
eval "last=\${$#}"; n=$(($# - 1)); eval "prev=\${$n}"
[ "$prev" = --telemetry-fd ] && [ "$last" = 4 ] || exit 97
[ "$(cat /proc/self/fd/3)" = "$WANT_CONFIG" ] || exit 97
case "$(readlink /proc/self/fd/4)" in pipe:*) ;; *) exit 97 ;; esac
flags=$(sed -n 's/^flags:[[:space:]]*//p' /proc/self/fdinfo/4)
[ $((0$flags & 3)) -eq 1 ] || exit 97
pipe=$(readlink /proc/self/fd/4)
for fd in /proc/self/fd/*; do
	[ "${fd##*/}" = 4 ] && continue
	[ "$(readlink "$fd" 2>/dev/null)" = "$pipe" ] && exit 97
done
`

func runFake(t *testing.T, ctx context.Context, body string, record *enginetelemetry.Record) (string, error) {
	t.Helper()
	want := SCCConfiguration(profileFixture(), nil)
	c := &configCopy{want: want}
	if err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	defer c.file.Close()
	env := []string{"PATH=/usr/bin:/bin", "WANT_CONFIG=" + string(want), "LINE=" + engineLine(t)}
	runs := &telemetryRuns{}
	label, err := runTelemetered(ctx, "/bin/sh", t.TempDir(), env, []string{"-c", fakeSCC + body, "scc", "chat", "-yq"}, c.file, nil, runs)
	for _, run := range runs.record().Runs {
		record.Add(run)
	}
	return label, err
}

// The executor hands SCC a write-only pipe on descriptor 4 next to the
// configuration on 3, names it with --telemetry-fd, reads it concurrently
// and records each run's self-report as judged against its own observation.
// No outcome ever changes: every run returns exactly the label and error it
// would return without telemetry.
func TestTheExecutorRecordsTheEngineSelfReportOfEveryRun(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		label  string
		status enginetelemetry.Status
		reason string
	}{
		{"valid line", `printf '%s\n' "$LINE" >&4; exit 0`, "exit:0", enginetelemetry.StatusValid, ""},
		{"exit code mismatch", `printf '%s\n' "$LINE" >&4; exit 3`, "exit:3", enginetelemetry.StatusTampered, enginetelemetry.ReasonExitMismatch},
		{"two lines", `printf '%s\n%s\n' "$LINE" "$LINE" >&4; exit 0`, "exit:0", enginetelemetry.StatusTampered, enginetelemetry.ReasonMultiple},
		{"partial line", `printf '%s' "$LINE" >&4; exit 0`, "exit:0", enginetelemetry.StatusTampered, enginetelemetry.ReasonPartial},
		{"invalid line", `printf '{"schemaVersion":2}\n' >&4; exit 0`, "exit:0", enginetelemetry.StatusTampered, enginetelemetry.ReasonInvalid},
		{"no line", `exit 10`, "exit:10", enginetelemetry.StatusUnavailable, enginetelemetry.ReasonNoLine},
		{"killed by a signal", `printf '%s\n' "$LINE" >&4; kill -9 $$`, "signal:SIGKILL", enginetelemetry.StatusTampered, enginetelemetry.ReasonExitMismatch},
		{"wrong hand-over is visible", `exit 97`, "exit:97", enginetelemetry.StatusUnavailable, enginetelemetry.ReasonNoLine},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record := &enginetelemetry.Record{}
			label, _ := runFake(t, context.Background(), tc.body, record)
			if label != tc.label {
				t.Fatalf("label %s, want %s", label, tc.label)
			}
			if len(record.Runs) != 1 || record.Runs[0].Status != tc.status || record.Runs[0].Reason != tc.reason {
				t.Fatalf("recorded %+v", record.Runs)
			}
		})
	}
	// The hand-over checks pass for a correct launch: the valid case wrote.
	record := &enginetelemetry.Record{}
	if label, err := runFake(t, context.Background(), `exit 0`, record); label != "exit:0" || err != nil {
		t.Fatal("the fake refused the launcher's hand-over", label, err)
	}
}

// A process that reopened the descriptor and detached keeps the pipe open
// past SCC's exit: the launcher stops reading at its grace, records the run
// as tampered (held-open), and returns SCC's own end unchanged.
func TestAHeldOpenPipeIsBoundedAndTampered(t *testing.T) {
	want := SCCConfiguration(profileFixture(), nil)
	c := &configCopy{want: want}
	if err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	defer c.file.Close()
	env := []string{"PATH=/usr/bin:/bin", "WANT_CONFIG=" + string(want), "LINE=" + engineLine(t)}
	runs := &telemetryRuns{}
	start := time.Now()
	label, err := runTelemetered(context.Background(), "/bin/sh", t.TempDir(), env,
		[]string{"-c", fakeSCC + `printf '%s\n' "$LINE" >&4; setsid sleep 6 4>&4 >/dev/null 2>&1 & sleep 0.5; exit 0`, "scc", "chat", "-yq"}, c.file, nil, runs)
	// SCC's end returns without waiting for the held pipe: the launcher
	// decides how the generation ended before the collection's grace.
	if returned := time.Since(start); label != "exit:0" || err != nil || returned > enginetelemetry.DefaultGrace {
		t.Fatal(label, err, returned)
	}
	record := runs.record()
	if took := time.Since(start); took > enginetelemetry.DefaultGrace+3*time.Second {
		t.Fatalf("the read was not bounded: %v", took)
	}
	if len(record.Runs) != 1 || record.Runs[0].Status != enginetelemetry.StatusTampered || record.Runs[0].Reason != enginetelemetry.ReasonHeldOpen {
		t.Fatalf("recorded %+v", record.Runs)
	}
}

// A run cut by the launcher's context is killed with its process group: no
// line, so unavailable, and the run's error is the same ErrProcess.
func TestACancelledRunIsUnavailable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	record := &enginetelemetry.Record{}
	label, err := runFake(t, ctx, `sleep 20`, record)
	if err != ErrProcess || label != "signal:SIGKILL" {
		t.Fatal(label, err)
	}
	if len(record.Runs) != 1 || record.Runs[0].Status != enginetelemetry.StatusUnavailable || record.Runs[0].ObservedExit != nil {
		t.Fatalf("recorded %+v", record.Runs)
	}
}

// A binary that does not start is recorded as not started; without a record
// the launch is runObserved unchanged, with no extra descriptor or argument.
func TestTelemetryNeverChangesTheLaunch(t *testing.T) {
	runs := &telemetryRuns{}
	c := &configCopy{want: []byte("{}")}
	if err := c.refresh(); err != nil {
		t.Fatal(err)
	}
	defer c.file.Close()
	label, err := runTelemetered(context.Background(), "/nonexistent/scc", t.TempDir(), nil, nil, c.file, nil, runs)
	record := runs.record()
	if label != SCCStartFailed || err != ErrProcess || len(record.Runs) != 1 || record.Runs[0].Reason != enginetelemetry.ReasonNotStarted {
		t.Fatal(label, err, record.Runs)
	}
	var out bytes.Buffer
	label, err = runTelemetered(context.Background(), "/bin/sh", t.TempDir(), []string{"PATH=/usr/bin:/bin"},
		[]string{"-c", `printf '%s|' "$@" >&2; cat /proc/self/fd/3 >&2; printf '|%s' "$(readlink /proc/self/fd/4 2>/dev/null)" >&2`, "scc", "chat"}, c.file, &out, nil)
	// Descriptor 4, if present at all, is one this test process inherited
	// (a CI runner's), never one the launch added.
	inherited := inheritedDescriptor(t, 4)
	if label != "exit:0" || err != nil || out.String() != "chat|{}|"+inherited {
		t.Fatalf("launch without a record changed: %s %v %q", label, err, out.String())
	}
}

// The generation's record goes to run/engine-telemetry.json below its state
// directory and reads back, validated, as the transfer helper reads it.
func TestTheRecordOfAGenerationReadsBack(t *testing.T) {
	record := &enginetelemetry.Record{Version: enginetelemetry.RecordVersion}
	for _, body := range []string{`printf '%s\n' "$LINE" >&4; exit 0`, `exit 10`} {
		if _, err := runFake(t, context.Background(), body, record); err != nil && !strings.Contains(err.Error(), "exit status") {
			t.Fatal(err)
		}
	}
	state := t.TempDir()
	if err := os.Mkdir(state+"/run", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := enginetelemetry.WriteRecord(state, *record); err != nil {
		t.Fatal(err)
	}
	back, err := enginetelemetry.ReadRecord(state)
	if err != nil || len(back.Runs) != 2 || back.Runs[0].Status != enginetelemetry.StatusValid || back.Runs[1].Reason != enginetelemetry.ReasonNoLine {
		t.Fatal("record did not read back", err, back.Runs)
	}
	if m := enginetelemetry.Summarize(back, "none"); m.Status != enginetelemetry.AttemptPartial || m.ModelCalls != 4 {
		t.Fatalf("%+v", m)
	}
}

// inheritedDescriptor is where this process's descriptor fd points when a
// child inherits it (it lacks close-on-exec), or "".
func inheritedDescriptor(t *testing.T, fd int) string {
	t.Helper()
	info, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", fd))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(info), "\n") {
		if flags, ok := strings.CutPrefix(line, "flags:"); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(flags), 8, 64)
			if err != nil {
				t.Fatal(err)
			}
			if n&syscall.O_CLOEXEC != 0 {
				return ""
			}
		}
	}
	target, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	return target
}
