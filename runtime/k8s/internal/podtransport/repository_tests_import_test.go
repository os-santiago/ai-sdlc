package podtransport

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/repositorytests"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Issue #1731: the expiry of an exchange's own bound happens inside
// exchangeFixed; the caller's context is still live. It must be named a
// timeout, not a failed request.
func TestExchangeStepNamesTheExchangesOwnBoundATimeout(t *testing.T) {
	live := context.Background()
	for cause, want := range map[string]string{
		"deadline": "import-transfer-timeout",
		"expired":  "import-transfer-timeout",
		"exec":     "import-transfer-request",
		"stream":   "import-transfer-request",
		"upgrade":  "import-transfer-upgrade",
	} {
		if got := exchangeStep("import-transfer", live, transportError{cause: cause}); got != want || !KnownTestsStep(got) {
			t.Errorf("%s: got %q, want %q", cause, got, want)
		}
	}
	if got := exchangeStep("ready-transfer", live, fmt.Errorf("wrapped: %w", transportError{cause: "deadline"})); got != "ready-transfer-timeout" {
		t.Errorf("wrapped deadline: got %q", got)
	}
	ended, cancel := context.WithCancel(live)
	cancel()
	if got := exchangeStep("import-transfer", ended, errors.New("any")); got != "import-transfer-timeout" {
		t.Errorf("caller deadline: got %q", got)
	}
	if got := exchangeStep("import-transfer", live, ErrPermission); got != "import-transfer-permission" {
		t.Errorf("permission: got %q", got)
	}
}

func TestImportBoundScalesWithBytesWithinTheRunnersWindow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, tc := range []struct {
		size    int
		started time.Time
		want    time.Duration
	}{
		{0, time.Time{}, 30 * time.Second},
		{1<<20 - 1, time.Time{}, 30 * time.Second},
		{36 << 20, time.Time{}, 66 * time.Second},                 // the quarkus-super-heroes tree
		{50 << 20, time.Time{}, importCeiling},                    // 80 s
		{192 << 20, time.Time{}, importCeiling},                   // MaxWireBytes
		{36 << 20, now, 66 * time.Second},                         // a fresh runner: the window is not the limit
		{36 << 20, now.Add(-180 * time.Second), 45 * time.Second}, // 240-15-180
		{0, now.Add(-220 * time.Second), 5 * time.Second},
		{0, now.Add(-225 * time.Second), 0},
		{0, now.Add(-600 * time.Second), 0},
	} {
		if got := importBound(tc.size, tc.started, now); got != tc.want {
			t.Errorf("size %d started %v: got %v, want %v", tc.size, now.Sub(tc.started), got, tc.want)
		}
	}
	// The ceiling plus the ready reserve fits Import's shared outer bound.
	if importCeiling+importReadyReserve > importStepsBound || importCeiling != 75*time.Second || importStepsBound != 90*time.Second {
		t.Fatal("the ceiling must leave the ready reserve inside the import's outer bound", importCeiling)
	}
}

func TestSizeClassIsBounded(t *testing.T) {
	for size, want := range map[int]string{0: "lt1MiB", 1<<20 - 1: "lt1MiB", 1 << 20: "lt4MiB", 37 << 20: "lt64MiB", 64 << 20: "ge64MiB", 192 << 20: "ge64MiB"} {
		if got := sizeClass(size); got != want {
			t.Errorf("%d: got %s, want %s", size, got, want)
		}
	}
}

type importLines struct {
	mu    sync.Mutex
	lines []string
}

func captureImportLog(t *testing.T) *importLines {
	t.Helper()
	got := &importLines{}
	previous := importLog
	importLog = func(format string, args ...any) {
		got.mu.Lock()
		defer got.mu.Unlock()
		got.lines = append(got.lines, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { importLog = previous })
	return got
}

func (l *importLines) only(t *testing.T) string {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) != 1 {
		t.Fatalf("import log lines: %q", l.lines)
	}
	return l.lines[0]
}

// An import that outlives its own bound stops as import-transfer-timeout,
// logged with its size class and elapsed time and nothing from the tree.
func TestAnImportPastItsOwnBoundIsATimeoutAndIsLogged(t *testing.T) {
	logged := captureImportLog(t)
	previous := importFloor
	importFloor = 400 * time.Millisecond
	t.Cleanup(func() { importFloor = previous })
	p, source := testsFixturePod()
	c := &testsCluster{state: "running", reply: honestReply(p, source)}
	c.onExec = func(command []string) {
		if command[1] == "import" {
			time.Sleep(1500 * time.Millisecond)
		}
	}
	run := testsServer(t, c)
	start := time.Now()
	err := run.Prepare(context.Background(), testsPodUID)
	if TestsStep(err) != "import-transfer-timeout" || !errors.Is(err, ErrTransport) {
		t.Fatalf("got %v (step %q)", err, TestsStep(err))
	}
	if elapsed := time.Since(start); elapsed > 1400*time.Millisecond {
		t.Fatalf("the import's own bound did not apply: %v", elapsed)
	}
	line := logged.only(t)
	if !strings.Contains(line, "run=candidate bytes=lt1MiB startedAgoSeconds=unknown boundSeconds=0 elapsedSeconds=0 outcome=import-transfer-timeout") {
		t.Fatalf("log %q", line)
	}
	for _, secret := range []string{p.SourceSHA, p.TreeSHA256, testsPodUID, "/workspace"} {
		if strings.Contains(line, secret) {
			t.Fatalf("log %q carries %q", line, secret)
		}
	}
	for _, command := range c.execs {
		if command[1] == "ready" {
			t.Fatal("readied after a failed import")
		}
	}
}

func TestASuccessfulImportIsLogged(t *testing.T) {
	logged := captureImportLog(t)
	p, source := testsFixturePod()
	c := &testsCluster{state: "running", reply: honestReply(p, source), run: repositorytests.RunCross}
	run := testsServer(t, c)
	if err := run.Prepare(context.Background(), testsPodUID); err != nil {
		t.Fatal(err)
	}
	if line := logged.only(t); !strings.Contains(line, "run=tests bytes=lt1MiB startedAgoSeconds=unknown boundSeconds=30 elapsedSeconds=0 outcome=ok") {
		t.Fatalf("log %q", line)
	}
}

// A runner whose marker window has already closed gets no import at all.
func TestNoImportAfterTheRunnersWindowClosed(t *testing.T) {
	logged := captureImportLog(t)
	p, source := testsFixturePod()
	c := &testsCluster{state: "running", reply: honestReply(p, source), edit: func(pod *core.Pod) {
		for i := range pod.Status.ContainerStatuses {
			if s := &pod.Status.ContainerStatuses[i]; s.Name == "tests" && s.State.Running != nil {
				s.State.Running.StartedAt = meta.NewTime(time.Now().Add(-(repositorytests.ReadySeconds - 10) * time.Second))
			}
		}
	}}
	run := testsServer(t, c)
	err := run.Prepare(context.Background(), testsPodUID)
	if TestsStep(err) != "import-window" || !KnownTestsStep("import-window") || !errors.Is(err, ErrTransport) {
		t.Fatalf("got %v (step %q)", err, TestsStep(err))
	}
	if len(c.execs) != 0 {
		t.Fatal("helpers ran", c.execs)
	}
	if line := logged.only(t); !strings.Contains(line, "boundSeconds=0") || !strings.Contains(line, "outcome=import-window") ||
		(!strings.Contains(line, "startedAgoSeconds=230 ") && !strings.Contains(line, "startedAgoSeconds=231 ")) {
		t.Fatalf("log %q", line)
	}
}

// A runner that started recently still gets its byte-scaled bound, capped
// by its window: the observed start time reaches the bound.
func TestTheRunnersStartCapsTheImportBound(t *testing.T) {
	logged := captureImportLog(t)
	p, source := testsFixturePod()
	c := &testsCluster{state: "running", reply: honestReply(p, source), edit: func(pod *core.Pod) {
		for i := range pod.Status.ContainerStatuses {
			if s := &pod.Status.ContainerStatuses[i]; s.Name == "tests" && s.State.Running != nil {
				s.State.Running.StartedAt = meta.NewTime(time.Now().Add(-(repositorytests.ReadySeconds - 30) * time.Second))
			}
		}
	}}
	run := testsServer(t, c)
	if err := run.Prepare(context.Background(), testsPodUID); err != nil {
		t.Fatal(err)
	}
	// 240 - 15 reserve - 210 elapsed = 15 s, under the 30 s floor; allow
	// one second for the test's own clock.
	if line := logged.only(t); (!strings.Contains(line, "boundSeconds=14") && !strings.Contains(line, "boundSeconds=15")) ||
		(!strings.Contains(line, "startedAgoSeconds=210 ") && !strings.Contains(line, "startedAgoSeconds=211 ")) {
		t.Fatalf("log %q", line)
	}
}

// lateCtx is a context whose deadline has passed but whose timer fires only
// after its first Err call: the ordering in which a connection's read
// deadline (equal to ctx's) ends a read just before ctx's own timer.
type lateCtx struct {
	context.Context
	deadline time.Time
	err      error
	calls    int
}

func (c *lateCtx) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *lateCtx) Err() error {
	c.calls++
	if c.calls == 1 {
		return nil
	}
	return c.err
}

// #1731 audit: interrupted read ctx.Err() up to three times, so a timer
// firing between the reads named an own-bound expiry a plain cancellation
// (ErrTransport, then -request); about 2% of real expiries.
func TestInterruptedReadsTheContextOnce(t *testing.T) {
	s := &Session{expires: time.Now().Add(time.Hour)}
	past := time.Now().Add(-time.Millisecond)
	var failed transportError
	if err := s.interrupted(&lateCtx{Context: context.Background(), deadline: past, err: context.DeadlineExceeded}); !errors.As(err, &failed) || failed.cause != "deadline" {
		t.Fatalf("a deadline whose timer fired between reads: got %v", err)
	}
	if got := exchangeStep("import-transfer", context.Background(), s.interrupted(&lateCtx{Context: context.Background(), deadline: past, err: context.DeadlineExceeded})); got != "import-transfer-timeout" {
		t.Fatalf("step %q", got)
	}
	// A real cancellation stays a plain ErrTransport.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.interrupted(cancelled); err != ErrTransport {
		t.Fatalf("cancelled: got %v", err)
	}
	// A live, unbounded ctx is an exec failure.
	if err := s.interrupted(context.Background()); !errors.As(err, &failed) || failed.cause != "exec" {
		t.Fatalf("live: got %v", err)
	}
}

// Issue #1740: the three runs' pods start together and their runners wait
// ReadySeconds concurrently, but the controller imports them one after
// another. With imports of 35 s each (a 45 MiB tree at about 1.5 MiB/s
// over SPDY exec into a Kata sandbox, as observed: 31 s, 30 s) and the
// observed gaps between them, every run, the third included, must still get
// a bound that holds its import. At ReadySeconds 120 the third got 13 s.
func TestThreeSequentialImportsFitTheRunnersWindow(t *testing.T) {
	const size = 45 << 20
	const importTakes = 35 * time.Second
	// From the zspv5 log: the first import began 2 s after the runners
	// started, and each following one about 12 s after the previous import
	// ended (the ready step, the observations and the 1 s poll).
	const firstAt, gap = 2 * time.Second, 12 * time.Second
	start := time.Unix(1_800_000_000, 0)
	now := start.Add(firstAt)
	for _, run := range repositorytests.RunNames() {
		bound := importBound(size, start, now)
		if bound < importTakes {
			t.Fatalf("run %s, %v into its window: bound %v, the import needs %v", run, now.Sub(start), bound, importTakes)
		}
		// The ready step must also fit before the runner gives up.
		if end := now.Add(importTakes + importReadyReserve); end.After(start.Add(repositorytests.ReadySeconds * time.Second)) {
			t.Fatalf("run %s: import and ready end %v into a %d s window", run, end.Sub(start), repositorytests.ReadySeconds)
		}
		now = now.Add(importTakes + gap)
	}
}
