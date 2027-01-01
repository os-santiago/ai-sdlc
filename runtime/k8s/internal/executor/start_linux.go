package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/candidate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
	"golang.org/x/sys/unix"
)

type Start struct {
	Version          string `json:"version"`
	PodUID           string `json:"podUID"`
	AssignmentSHA256 string `json:"assignmentSHA256"`
	TreeSHA256       string `json:"treeSHA256"`
}

func (s Start) valid() bool {
	return s.Version == "ai-sdlc.executor-start/v1" && (modelmailbox.Identity{Attempt: "executor", PodUID: s.PodUID}).Validate() == nil && workspacebundle.ValidDigest(s.AssignmentSHA256) && workspacebundle.ValidDigest(s.TreeSHA256)
}
func openControl(parent string) (int, error) {
	return unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// PublishStart is an exclusive synchronization marker, not durable authority.
// Only the external controller decides whether an assignment may be started.
func PublishStart(parent string, s Start) error {
	if !s.valid() {
		return ErrInvalid
	}
	raw, _ := json.Marshal(s)
	return publishControl(parent, "start", raw)
}

// publishControl links raw exclusively as parent/<name>.json: it is written
// and synced under a random temporary name first, so the marker appears
// complete or not at all, and an existing marker is never replaced.
func publishControl(parent, name string, raw []byte) error {
	fd, err := openControl(parent)
	if err != nil {
		return ErrInvalid
	}
	defer unix.Close(fd)
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return ErrInvalid
	}
	tmp := "." + name + "-" + hex.EncodeToString(nonce[:])
	file, err := unix.Openat(fd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return ErrInvalid
	}
	defer unix.Unlinkat(fd, tmp, 0)
	f := os.NewFile(uintptr(file), name)
	_, writeErr := f.Write(raw)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return ErrInvalid
	}
	if unix.Linkat(fd, tmp, fd, name+".json", 0) != nil {
		return ErrInvalid
	}
	if unix.Unlinkat(fd, tmp, 0) != nil {
		return ErrInvalid
	}
	return nil
}

// WaitStart never deletes or rewrites the marker. Once SCC starts every file in
// its writable volumes is untrusted; the controller must use external state.
func WaitStart(ctx context.Context, parent string, expected Start) error {
	if !expected.valid() {
		return ErrInvalid
	}
	fd, err := openControl(parent)
	if err != nil {
		return ErrInvalid
	}
	defer unix.Close(fd)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		raw, found, e := readControl(fd, "start")
		if e != nil {
			return ErrInvalid
		}
		if !found {
			timer.Reset(25 * time.Millisecond)
			continue
		}
		var observed Start
		keys := []string{"version", "podUID", "assignmentSHA256", "treeSHA256"}
		if strictBound(raw, workspacebundle.Digest(raw), 1024, keys, &observed) != nil || observed != expected {
			return ErrInvalid
		}
		return nil
	}
}

// readControl reads parent/<name>.json once: found is false while it does
// not exist or is still being linked (more than one link), and an error
// refuses anything that is not a stable regular file of at most 1024 bytes.
func readControl(fd int, name string) (raw []byte, found bool, err error) {
	file, e := unix.Openat(fd, name+".json", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(e, unix.ENOENT) {
		return nil, false, nil
	}
	if e != nil {
		return nil, false, ErrInvalid
	}
	f := os.NewFile(uintptr(file), name)
	var before, after unix.Stat_t
	if unix.Fstat(file, &before) != nil || before.Mode&unix.S_IFMT != unix.S_IFREG || before.Size > 1024 {
		f.Close()
		return nil, false, ErrInvalid
	}
	if before.Nlink != 1 {
		f.Close()
		return nil, false, nil
	}
	raw, e = io.ReadAll(io.LimitReader(f, 1025))
	statErr := unix.Fstat(file, &after)
	f.Close()
	if e != nil || statErr != nil || len(raw) > 1024 || int64(len(raw)) != after.Size || before.Size != after.Size || before.Mtim != after.Mtim || before.Ctim != after.Ctim || after.Nlink != 1 {
		return nil, false, ErrInvalid
	}
	return raw, true, nil
}

// Stop asks the launcher to stop a running generation (#1054). The controller
// publishes it only after the model call SCC is waiting for failed at the
// provider or its deadline, so no response will ever answer that call. The
// launcher then kills SCC's process group and exits with ModelFailureExitCode.
// It binds the Pod and the assignment. It is a synchronization marker, not
// authority: the generated tools can write the same volume, but a stop only
// ends SCC's own run, and the controller exports the workspace only for a
// stop it requested itself, with the failed call's durable state.
type Stop struct {
	Version          string `json:"version"`
	PodUID           string `json:"podUID"`
	AssignmentSHA256 string `json:"assignmentSHA256"`
}

// StopVersion is the version of a Stop marker.
const StopVersion = "ai-sdlc.executor-stop/v1"

// ModelFailureExitCode is the launcher's exit code for a generation it
// stopped on a Stop marker (candidate.ModelFailureExitCode).
const ModelFailureExitCode = candidate.ModelFailureExitCode

func (s Stop) valid() bool {
	return s.Version == StopVersion && (modelmailbox.Identity{Attempt: "executor", PodUID: s.PodUID}).Validate() == nil && workspacebundle.ValidDigest(s.AssignmentSHA256)
}

// PublishStop links the stop marker exclusively, like PublishStart: a second
// stop, or a marker already present, is refused.
func PublishStop(parent string, s Stop) error {
	if !s.valid() {
		return ErrInvalid
	}
	raw, _ := json.Marshal(s)
	return publishControl(parent, "stop", raw)
}

// stopPoll is how often WatchStop looks for the marker.
var stopPoll = 100 * time.Millisecond

// WatchStop returns nil once a stop marker matching expected is present, and
// ctx's error when ctx ends first. Anything else under the marker's name (a
// file the generated tools planted, a link, a marker for another Pod or
// assignment) is ignored, and the watch goes on: it never stops a run that
// the controller did not ask to stop.
func WatchStop(ctx context.Context, parent string, expected Stop) error {
	if !expected.valid() {
		return ErrInvalid
	}
	fd, err := openControl(parent)
	if err != nil {
		return ErrInvalid
	}
	defer unix.Close(fd)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		if stopAt(fd, expected) {
			return nil
		}
		timer.Reset(stopPoll)
	}
}

// stopAt reports whether the exact stop marker expected is present in the
// control directory fd now (WatchStop's match).
func stopAt(fd int, expected Stop) bool {
	raw, found, e := readControl(fd, "stop")
	var observed Stop
	return e == nil && found && strictBound(raw, workspacebundle.Digest(raw), 1024, []string{"version", "podUID", "assignmentSHA256"}, &observed) == nil && observed == expected
}

// stopPresent reports whether the exact stop marker expected is present under
// parent now.
func stopPresent(parent string, expected Stop) bool {
	if !expected.valid() {
		return false
	}
	fd, err := openControl(parent)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	return stopAt(fd, expected)
}
