package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

func TestFixedHelperRoundTripAndIdentity(t *testing.T) {
	parent := t.TempDir()
	uid := "11111111-1111-4111-8111-111111111111"
	uidPath := filepath.Join(t.TempDir(), "uid")
	if e := os.WriteFile(uidPath, []byte(uid), 0444); e != nil {
		t.Fatal(e)
	}
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{{Path: "file", Mode: 0644, Data: []byte("bounded")}}}
	raw, e := workspacebundle.Encode(b)
	if e != nil {
		t.Fatal(e)
	}
	args := []string{"import", "--pod-uid", uid, "--source-sha", b.SourceSHA, "--digest", workspacebundle.Digest(raw)}
	var result bytes.Buffer
	if e = run(args, bytes.NewReader(raw), &result, uidPath, parent); e != nil {
		t.Fatal(e)
	}
	result.Reset()
	if e = run([]string{"export", "--pod-uid", uid, "--source-sha", b.SourceSHA}, nil, &result, uidPath, parent); e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(result.Bytes(), raw) {
		t.Fatal("helper changed bytes")
	}
	// A refused import (here over the existing repository) still consumes
	// its stdin, so an exec client writing it never blocks.
	input := bytes.NewReader(raw)
	if run(args, input, io.Discard, uidPath, parent) == nil || input.Len() != 0 {
		t.Fatal("refused import left stdin unread", input.Len())
	}
	args[2] = "22222222-2222-4222-8222-222222222222"
	if run(args, bytes.NewReader(raw), io.Discard, uidPath, t.TempDir()) == nil {
		t.Fatal("wrong UID accepted")
	}
	args[2] = uid
	args = append(args, "--path", "/tmp")
	if run(args, bytes.NewReader(raw), io.Discard, uidPath, parent) == nil {
		t.Fatal("caller path accepted")
	}
}
func TestHelperDeadlinesBoundBlockedPipes(t *testing.T) {
	for _, mode := range []string{"input", "output"} {
		t.Run(mode, func(t *testing.T) {
			r, w := io.Pipe()
			defer r.Close()
			defer w.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			e := bounded(ctx, func() error {
				if mode == "input" {
					_, e := io.ReadAll(r)
					return e
				}
				_, e := w.Write([]byte("blocked"))
				return e
			})
			if !errors.Is(e, context.DeadlineExceeded) {
				t.Fatalf("got %v", e)
			}
		})
	}
}

func TestFixedReviewHelperRejectsForeignUIDAndCallerPaths(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "workspaces")
	runDir := filepath.Join(root, "review-state", "run")
	if e := os.MkdirAll(runDir, 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(runDir, "summary.json"), []byte(`{"advisory":true}`), 0600); e != nil {
		t.Fatal(e)
	}
	uid := "11111111-1111-4111-8111-111111111111"
	uidPath := filepath.Join(root, "uid")
	if e := os.WriteFile(uidPath, []byte(uid), 0600); e != nil {
		t.Fatal(e)
	}
	args := []string{"review", "--pod-uid", uid, "--source-sha", strings.Repeat("a", 40)}
	var result bytes.Buffer
	if e := run(args, nil, &result, uidPath, parent); e != nil || result.String() != `{"advisory":true}` {
		t.Fatal(e)
	}
	for _, suffix := range [][]string{{"--path", "/etc/passwd"}, {"--digest", strings.Repeat("b", 64)}} {
		if run(append(append([]string{}, args...), suffix...), nil, io.Discard, uidPath, parent) == nil {
			t.Fatal("review accepts extra authority")
		}
	}
	args[2] = "22222222-2222-4222-8222-222222222222"
	if run(args, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("foreign reviewer accepted")
	}
}

func TestReadyAndHoldModes(t *testing.T) {
	parent := t.TempDir()
	uid := "11111111-1111-4111-8111-111111111111"
	uidPath := filepath.Join(t.TempDir(), "uid")
	if e := os.WriteFile(uidPath, []byte(uid), 0444); e != nil {
		t.Fatal(e)
	}
	b := workspacebundle.Bundle{Version: workspacebundle.Version, SourceSHA: strings.Repeat("a", 40), Files: []workspacebundle.File{{Path: "file", Mode: 0644, Data: []byte("bounded")}}}
	if e := workspacebundle.Import(parent, b); e != nil {
		t.Fatal(e)
	}
	tree, _ := b.TreeDigest()
	if run([]string{"hold", "--pod-uid", uid}, nil, io.Discard, uidPath, parent) != nil {
		t.Fatal("hold with the right identity refused")
	}
	for _, bad := range [][]string{
		{"hold", "--pod-uid", "22222222-2222-4222-8222-222222222222"},
		{"hold", "--pod-uid", uid, "--source-sha", b.SourceSHA},
		{"ready", "--pod-uid", uid, "--source-sha", b.SourceSHA},
		{"ready", "--pod-uid", uid, "--source-sha", b.SourceSHA, "--tree-sha256", strings.Repeat("b", 64)},
		{"export", "--pod-uid", uid, "--source-sha", b.SourceSHA, "--tree-sha256", tree},
	} {
		if run(bad, nil, io.Discard, uidPath, parent) == nil {
			t.Fatal("accepted", bad)
		}
	}
	if _, e := os.Stat(filepath.Join(parent, "ready.json")); e == nil {
		t.Fatal("a refused ready published a marker")
	}
	ready := []string{"ready", "--pod-uid", uid, "--source-sha", b.SourceSHA, "--tree-sha256", tree}
	if e := run(ready, nil, io.Discard, uidPath, parent); e != nil {
		t.Fatal(e)
	}
	if run(ready, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("a second ready replaced the marker")
	}
}

// The trace helper writes only the content-free step trace of the
// generation's audit log, and takes the same identity and argument checks as
// the other fixed helpers.
func TestFixedTraceHelperWritesOnlyTheEnumeratedTrace(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "workspaces")
	if e := os.MkdirAll(filepath.Join(parent, "run"), 0700); e != nil {
		t.Fatal(e)
	}
	audit := `{"type":"tool_call","iteration":1,"name":"read_file","args_digest":{"sha256":"abcdefabcdef","bytes":30}}
{"type":"tool_result","iteration":1,"name":"read_file","success":true,"result_bytes":2048}
{"type":"tool_result","iteration":2,"name":"edit_file","success":false,"error":"old_string not found in src/Private.java"}
`
	if e := os.WriteFile(filepath.Join(parent, "run", "audit.jsonl"), []byte(audit), 0600); e != nil {
		t.Fatal(e)
	}
	uid := "11111111-1111-4111-8111-111111111111"
	uidPath := filepath.Join(root, "uid")
	if e := os.WriteFile(uidPath, []byte(uid), 0600); e != nil {
		t.Fatal(e)
	}
	args := []string{"trace", "--pod-uid", uid, "--source-sha", strings.Repeat("a", 40)}
	var result bytes.Buffer
	if e := run(args, nil, &result, uidPath, parent); e != nil || result.String() != "2:rk12ef00" {
		t.Fatal("trace", result.String(), e)
	}
	for _, suffix := range [][]string{{"--path", "/etc/passwd"}, {"--digest", strings.Repeat("b", 64)}, {"--tree-sha256", strings.Repeat("b", 64)}} {
		if run(append(append([]string{}, args...), suffix...), nil, io.Discard, uidPath, parent) == nil {
			t.Fatal("trace accepts extra authority", suffix)
		}
	}
	foreign := append([]string{}, args...)
	foreign[2] = "22222222-2222-4222-8222-222222222222"
	if run(foreign, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("foreign pod traced")
	}
	if e := os.Remove(filepath.Join(parent, "run", "audit.jsonl")); e != nil {
		t.Fatal(e)
	}
	if run(args, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("missing audit log traced")
	}
}

// The no-change trace helper (issue #1331) writes the same content-free
// trace plus only the count of writes SCC refused by its policy, and takes
// the same identity and argument checks as the trace helper.
func TestFixedNoChangeTraceHelperWritesOnlyTheTraceAndRefusals(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "workspaces")
	if e := os.MkdirAll(filepath.Join(parent, "run"), 0700); e != nil {
		t.Fatal(e)
	}
	audit := `{"type":"tool_call","iteration":1,"name":"read_file","args_digest":{"sha256":"abcdefabcdef","bytes":30}}
{"type":"tool_result","iteration":1,"name":"read_file","success":true,"result_bytes":2048}
{"type":"tool_result","iteration":2,"name":"edit_file","success":false,"error":"Access denied: \"../src/Private.java\" is outside the workspace."}
{"type":"tool_result","iteration":2,"name":"edit_file","success":false,"error":"old_string not found in src/Private.java"}
`
	if e := os.WriteFile(filepath.Join(parent, "run", "audit.jsonl"), []byte(audit), 0600); e != nil {
		t.Fatal(e)
	}
	uid := "11111111-1111-4111-8111-111111111111"
	uidPath := filepath.Join(root, "uid")
	if e := os.WriteFile(uidPath, []byte(uid), 0600); e != nil {
		t.Fatal(e)
	}
	args := []string{"no-change-trace", "--pod-uid", uid, "--source-sha", strings.Repeat("a", 40)}
	var result bytes.Buffer
	if e := run(args, nil, &result, uidPath, parent); e != nil || result.String() != "3:rk12ef00ef00;1" {
		t.Fatal("no-change trace", result.String(), e)
	}
	// The trace helper itself is unchanged: no refusal count.
	result.Reset()
	if e := run(append([]string{"trace"}, args[1:]...), nil, &result, uidPath, parent); e != nil || result.String() != "3:rk12ef00ef00" {
		t.Fatal("trace", result.String(), e)
	}
	for _, suffix := range [][]string{{"--path", "/etc/passwd"}, {"--digest", strings.Repeat("b", 64)}, {"--tree-sha256", strings.Repeat("b", 64)}} {
		if run(append(append([]string{}, args...), suffix...), nil, io.Discard, uidPath, parent) == nil {
			t.Fatal("no-change trace accepts extra authority", suffix)
		}
	}
	foreign := append([]string{}, args...)
	foreign[2] = "22222222-2222-4222-8222-222222222222"
	if run(foreign, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("foreign pod traced")
	}
	if e := os.Remove(filepath.Join(parent, "run", "audit.jsonl")); e != nil {
		t.Fatal(e)
	}
	if run(args, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("missing audit log traced")
	}
}

// The exploration trace helper (issue #1845) writes the same content-free
// trace plus only the count of repeated identical reads, and takes the same
// identity and argument checks as the trace helper. The digests it compares
// never leave the pod.
func TestFixedExplorationTraceHelperWritesOnlyTheTraceAndRepeats(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "workspaces")
	if e := os.MkdirAll(filepath.Join(parent, "run"), 0700); e != nil {
		t.Fatal(e)
	}
	read := `{"type":"tool_call","iteration":%d,"name":"read_file","args_digest":{"sha256":"abcdefabcdef","bytes":30}}
{"type":"tool_result","iteration":%d,"name":"read_file","success":true,"result_bytes":2048}
`
	audit := fmt.Sprintf(read, 1, 1) + fmt.Sprintf(read, 2, 2) + `{"type":"tool_result","iteration":3,"name":"edit_file","success":false,"error":"old_string not found in src/Private.java"}
{"type":"guard","iteration":4,"guard":"exploration","action":"stop","turns":8,"reads":2}
`
	if e := os.WriteFile(filepath.Join(parent, "run", "audit.jsonl"), []byte(audit), 0600); e != nil {
		t.Fatal(e)
	}
	uid := "11111111-1111-4111-8111-111111111111"
	uidPath := filepath.Join(root, "uid")
	if e := os.WriteFile(uidPath, []byte(uid), 0600); e != nil {
		t.Fatal(e)
	}
	args := []string{"exploration-trace", "--pod-uid", uid, "--source-sha", strings.Repeat("a", 40)}
	var result bytes.Buffer
	if e := run(args, nil, &result, uidPath, parent); e != nil || result.String() != "3:rk12rk12ef00~1~1" {
		t.Fatal("exploration trace", result.String(), e)
	}
	if strings.Contains(result.String(), "abcdef") || strings.Contains(result.String(), "Private") {
		t.Fatal("exploration trace carries content", result.String())
	}
	result.Reset()
	if e := run(append([]string{"trace"}, args[1:]...), nil, &result, uidPath, parent); e != nil || result.String() != "3:rk12rk12ef00" {
		t.Fatal("trace", result.String(), e)
	}
	for _, suffix := range [][]string{{"--path", "/etc/passwd"}, {"--digest", strings.Repeat("b", 64)}, {"--tree-sha256", strings.Repeat("b", 64)}} {
		if run(append(append([]string{}, args...), suffix...), nil, io.Discard, uidPath, parent) == nil {
			t.Fatal("exploration trace accepts extra authority", suffix)
		}
	}
	foreign := append([]string{}, args...)
	foreign[2] = "22222222-2222-4222-8222-222222222222"
	if run(foreign, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("foreign pod traced")
	}
	if e := os.Remove(filepath.Join(parent, "run", "audit.jsonl")); e != nil {
		t.Fatal(e)
	}
	if run(args, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("missing audit log traced")
	}
}

// The engine telemetry helper (issue #1670) writes only the generation's
// validated self-report record in its canonical form, takes the same
// identity and argument checks as the trace helper, and refuses a record
// that is missing, tampered with or not canonical JSON.
func TestFixedEngineTelemetryHelperWritesOnlyTheValidatedRecord(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "workspaces")
	if e := os.MkdirAll(filepath.Join(parent, "run"), 0700); e != nil {
		t.Fatal(e)
	}
	line, e := os.ReadFile("../../../internal/enginetelemetry/testdata/valid-line.json")
	if e != nil {
		t.Fatal(e)
	}
	summary, e := enginetelemetry.Parse(bytes.TrimSuffix(line, []byte("\n")))
	if e != nil {
		t.Fatal(e)
	}
	zero := 0
	var record enginetelemetry.Record
	record.Add(enginetelemetry.Run{Status: enginetelemetry.StatusValid, ObservedExit: &zero, ElapsedMs: 2000, Summary: &summary})
	record.Add(enginetelemetry.Run{Status: enginetelemetry.StatusUnavailable, Reason: enginetelemetry.ReasonNoLine})
	if e := enginetelemetry.WriteRecord(parent, record); e != nil {
		t.Fatal(e)
	}
	want, _ := record.Encode()
	// The file as written holds extra whitespace a reader must not pass on.
	path := filepath.Join(parent, "run", enginetelemetry.RecordFile)
	if e := os.WriteFile(path, append([]byte(" "), want...), 0600); e != nil {
		t.Fatal(e)
	}
	uid := "11111111-1111-4111-8111-111111111111"
	uidPath := filepath.Join(root, "uid")
	if e := os.WriteFile(uidPath, []byte(uid), 0600); e != nil {
		t.Fatal(e)
	}
	args := []string{"engine-telemetry", "--pod-uid", uid, "--source-sha", strings.Repeat("a", 40)}
	var result bytes.Buffer
	if e := run(args, nil, &result, uidPath, parent); e != nil || result.String() != string(want) {
		t.Fatal("engine telemetry", result.String(), e)
	}
	for _, suffix := range [][]string{{"--path", "/etc/passwd"}, {"--digest", strings.Repeat("b", 64)}, {"--tree-sha256", strings.Repeat("b", 64)}} {
		if run(append(append([]string{}, args...), suffix...), nil, io.Discard, uidPath, parent) == nil {
			t.Fatal("engine telemetry accepts extra authority", suffix)
		}
	}
	foreign := append([]string{}, args...)
	foreign[2] = "22222222-2222-4222-8222-222222222222"
	if run(foreign, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("foreign pod read")
	}
	// A generation that rewrote the record to claim a different exit code.
	forged := bytes.Replace(want, []byte(`"observedExit":0`), []byte(`"observedExit":3`), 1)
	if e := os.WriteFile(path, forged, 0600); e != nil {
		t.Fatal(e)
	}
	if run(args, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("a tampered record was passed on")
	}
	if e := os.Remove(path); e != nil {
		t.Fatal(e)
	}
	if run(args, nil, io.Discard, uidPath, parent) == nil {
		t.Fatal("missing record read")
	}
}
