package candidateformat

import (
	"bytes"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// Collect compares the tracked files of tree (the imported candidate) with
// the files under workspace after a formatter ran there. Only tree's paths
// are read: build output next to the sources is ignored. Each file is opened
// component by component with O_NOFOLLOW and O_NONBLOCK, so a symbolic link
// or a FIFO the repository code planted is a removed file, never followed or
// waited on. Changes are listed in tree order until a bound
// (MaxChanges, MaxFileBytes, MaxChangedBytes) is reached, which sets
// truncated instead.
func Collect(workspace string, tree workspacebundle.Bundle) (changes []Change, removed []string, truncated bool) {
	changes, removed = []Change{}, []string{}
	total := 0
	for _, f := range tree.Files {
		data, ok, tooLarge := readTracked(workspace, f.Path)
		switch {
		case tooLarge:
			truncated = true
			continue
		case !ok:
			removed = append(removed, f.Path)
			continue
		case bytes.Equal(data, f.Data):
			continue
		}
		if len(changes) == MaxChanges || len(data) > MaxFileBytes || total+len(data) > MaxChangedBytes {
			truncated = true
			continue
		}
		total += len(data)
		changes = append(changes, Change{Path: f.Path, Data: data})
	}
	if len(removed) > MaxChanges {
		removed, truncated = removed[:MaxChanges], true
	}
	return changes, removed, truncated
}

// readTracked reads one regular file at rel beneath root. ok is false when
// it is missing, not a regular file, or reached through a symbolic link;
// tooLarge when it exceeds workspacebundle.MaxFileBytes.
func readTracked(root, rel string) (data []byte, ok, tooLarge bool) {
	dir, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, false, false
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(dir, part, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(dir)
		if err != nil {
			return nil, false, false
		}
		dir = next
	}
	fd, err := unix.Openat(dir, parts[len(parts)-1], unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	unix.Close(dir)
	if err != nil {
		return nil, false, false
	}
	f := os.NewFile(uintptr(fd), rel)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false, false
	}
	data, err = io.ReadAll(io.LimitReader(f, workspacebundle.MaxFileBytes+1))
	if err != nil {
		return nil, false, false
	}
	if len(data) > workspacebundle.MaxFileBytes {
		return nil, true, true
	}
	return data, true, false
}
