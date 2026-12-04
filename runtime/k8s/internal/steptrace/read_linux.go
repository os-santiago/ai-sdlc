package steptrace

import (
	"os"

	"golang.org/x/sys/unix"
)

// AuditFile is SCC's audit log below a generation's state directory
// (executor.sccArguments).
const AuditFile = "audit.jsonl"

// ReadAudit traces run/audit.jsonl below the trusted state mount. Neither the
// directory nor the file can be a symlink, FIFO or device; a log larger than
// MaxAuditBytes is traced from its start. The caller must observe the
// original writer terminated first.
func ReadAudit(stateDirectory string) (Trace, error) {
	root, err := unix.Open(stateDirectory, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return Trace{}, ErrInvalid
	}
	defer unix.Close(root)
	run, err := unix.Openat(root, "run", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return Trace{}, ErrInvalid
	}
	defer unix.Close(run)
	fd, err := unix.Openat(run, AuditFile, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return Trace{}, ErrInvalid
	}
	f := os.NewFile(uintptr(fd), AuditFile)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return Trace{}, ErrInvalid
	}
	return Parse(f)
}
