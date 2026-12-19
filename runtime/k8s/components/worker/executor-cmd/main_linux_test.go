package main

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
)

const toolSpec = `{"tools":[{"name":"build_test","kind":"maven-build-test","targets":["rest-villains"]}]}`

// testBaseline is a baseline commit id as the launcher sets it in SCC's
// environment for the tools server (generatortools.BaselineCommitEnv).
const testBaseline = "0123456789abcdef0123456789abcdef01234567"

func toolArgs(done string) []string {
	return []string{"--spec", toolSpec, "--wait-seconds", "300", "--done-file", done}
}

// The tools server never reads the baseline ref the generation could
// repoint (issue #894): without a valid baseline commit in its environment
// it refuses to run.
func TestToolsMCPRefusesABaselineItWasNotGiven(t *testing.T) {
	workspace := t.TempDir()
	for _, value := range []string{"", "HEAD", "refs/ai-sdlc/baseline", "not-hex", testBaseline + "~1"} {
		t.Setenv(generatortools.BaselineCommitEnv, value)
		if code := toolsMCP(toolArgs(executor.SummaryFile(workspace)), workspace, strings.NewReader(""), io.Discard); code != 2 {
			t.Fatalf("accepted baseline %q: %d", value, code)
		}
	}
}

// tools-mcp refuses any done file but SCC's summary in its workspace, so it
// cannot be pointed at a file that never appears (and SCC never exits).
func TestToolsMCPRefusesAnotherDoneFile(t *testing.T) {
	workspace := t.TempDir()
	t.Setenv(generatortools.BaselineCommitEnv, testBaseline)
	for _, args := range [][]string{
		toolArgs(filepath.Join(workspace, "run", "other.json")),
		toolArgs(executor.SummaryFile(executor.WorkspaceDirectory)),
		toolArgs("")[:4],
	} {
		if code := toolsMCP(args, workspace, strings.NewReader(""), io.Discard); code != 2 {
			t.Fatal("accepted", args, code)
		}
	}
}

// The entrypoint itself, as SCC runs it: stdin stays open after the last
// request, with or without a tool call. It keeps serving until SCC writes its
// summary, then exits 0 at once, so SCC sees the child close and exits.
func TestToolsMCPExitsCleanlyOnceSCCWritesItsSummary(t *testing.T) {
	for _, withCall := range []bool{false, true} {
		workspace := t.TempDir()
		t.Setenv(generatortools.BaselineCommitEnv, testBaseline)
		if err := os.Mkdir(filepath.Join(workspace, "run"), 0o700); err != nil {
			t.Fatal(err)
		}
		summary := executor.SummaryFile(workspace)
		in, feed := io.Pipe()
		replies, out := io.Pipe()
		exited := make(chan int, 1)
		go func() { exited <- toolsMCP(toolArgs(summary), workspace, in, out) }()
		lines := make(chan string)
		go func() {
			scanner := bufio.NewScanner(replies)
			for scanner.Scan() {
				lines <- scanner.Text()
			}
			close(lines)
		}()
		ask := func(request, want string) {
			t.Helper()
			go func() { _, _ = io.WriteString(feed, request+"\n") }()
			select {
			case line := <-lines:
				if !strings.Contains(line, want) {
					t.Fatalf("reply %s lacks %s", line, want)
				}
			case code := <-exited:
				t.Fatal("tools-mcp exited while serving", code)
			case <-time.After(5 * time.Second):
				t.Fatal("no reply to", request)
			}
		}
		ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, `"serverInfo"`)
		if withCall {
			// No baseline in this workspace: answered as a tool error, never relayed.
			ask(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"build_test","arguments":{"target":"rest-villains"}}}`, `"isError":true`)
		}
		select {
		case code := <-exited:
			t.Fatal("tools-mcp left before SCC's summary", code)
		case <-time.After(3 * time.Second / 4):
		}
		if err := os.WriteFile(summary, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		select {
		case code := <-exited:
			if code != 0 {
				t.Fatal("tools-mcp exit code after the summary", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("tools-mcp still running 5 s after SCC's summary (tool call: %v): SCC would never exit", withCall)
		}
		_ = out.Close()
		_ = feed.Close()
	}
}
