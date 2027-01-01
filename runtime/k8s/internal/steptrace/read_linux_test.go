package steptrace

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestReadAuditOpensOnlyTheRegularAuditFile(t *testing.T) {
	state := t.TempDir()
	run := filepath.Join(state, "run")
	if err := os.Mkdir(run, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAudit(state); err == nil {
		t.Fatal("missing audit log traced")
	}
	if err := os.WriteFile(filepath.Join(run, AuditFile), []byte(auditLog), 0600); err != nil {
		t.Fatal(err)
	}
	trace, err := ReadAudit(state)
	if err != nil || trace.Total != 7 {
		t.Fatal("audit log", trace, err)
	}
	// A symlinked log, a symlinked run directory and a FIFO are refused.
	outside := filepath.Join(t.TempDir(), "outside.jsonl")
	if err := os.WriteFile(outside, []byte(auditLog), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(run, AuditFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(run, AuditFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAudit(state); err == nil {
		t.Fatal("symlinked audit log traced")
	}
	linked := t.TempDir()
	if err := os.Symlink(run, filepath.Join(linked, "run")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAudit(linked); err == nil {
		t.Fatal("symlinked run directory traced")
	}
	fifo := t.TempDir()
	if err := os.Mkdir(filepath.Join(fifo, "run"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifo, "run", AuditFile), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAudit(fifo); err == nil {
		t.Fatal("FIFO traced")
	}
}
