package executor

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

var ErrProcess = errors.New("executor subprocess failed or exceeded a bound")

const MaxProcessOutput = 256 * 1024

// runBounded is private: production callers select fixed binaries and arguments.
// Child output is never a control-plane result and is discarded after counting.
// A PID-1 launcher must exit afterward; an external controller must observe the
// worker container terminated before it exports any candidate files.
func runBounded(ctx context.Context, binary, dir string, env, args []string) error {
	_, err := runObserved(ctx, binary, dir, env, args, nil, nil)
	return err
}

// runObserved is runBounded that also reports how the child ended, as the
// bounded SCCTermination label (runEnded is the caller's to set), hands the
// child the open files (ExtraFiles: entry i is the child's descriptor 3+i),
// and copies the child's stderr to stderr when it is not nil. The copy only
// observes: output is still counted against MaxProcessOutput and never
// becomes a control-plane result.
func runObserved(ctx context.Context, binary, dir string, env, args []string, files []*os.File, stderr io.Writer) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env, cmd.ExtraFiles = dir, env, files
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 250 * time.Millisecond
	out := &boundedDiscard{cancel: cancel}
	cmd.Stdout, cmd.Stderr = out, out
	if stderr != nil {
		cmd.Stderr = &observedWriter{bound: out, copy: stderr}
	}
	if err := cmd.Start(); err != nil {
		return SCCStartFailed, ErrProcess
	}
	// Kill any children still in our process group even when the direct child
	// exits successfully. Detached descendants require container termination.
	defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	err := cmd.Wait()
	label := processLabel(cmd.ProcessState, err, out.exceeded)
	if ctx.Err() != nil || out.exceeded {
		return label, ErrProcess
	}
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) {
			return label, exited
		}
		return label, ErrProcess
	}
	return label, nil
}

// processLabel names how the child ended: its signal or exit code, the
// output bound, or, for a successful exit that Wait still reports as an
// error, a descendant holding its output open past WaitDelay (io-held).
func processLabel(state *os.ProcessState, err error, exceeded bool) string {
	switch {
	case exceeded:
		return SCCOutputLimit
	case state == nil:
		return SCCWaitError
	}
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return SCCSignalLabel(unix.SignalName(status.Signal()))
	}
	if state.Success() && errors.Is(err, exec.ErrWaitDelay) {
		return SCCIOHeld
	}
	return SCCExitLabel(state.ExitCode())
}

// observedWriter counts a write against the shared bound, then copies what
// the bound accepted.
type observedWriter struct {
	bound *boundedDiscard
	copy  io.Writer
}

func (w *observedWriter) Write(p []byte) (int, error) {
	n, err := w.bound.Write(p)
	if n > 0 {
		_, _ = w.copy.Write(p[:n])
	}
	return n, err
}

type boundedDiscard struct {
	mu       sync.Mutex
	count    int
	exceeded bool
	cancel   context.CancelFunc
}

func (w *boundedDiscard) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(p) > MaxProcessOutput-w.count {
		w.exceeded = true
		w.cancel()
		return 0, ErrProcess
	}
	w.count += len(p)
	return len(p), nil
}
