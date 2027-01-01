package generatortools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const helperDoneEnv = "AI_SDLC_GENERATORTOOLS_HELPER_DONE"

// TestHelperToolsServer is not a test: it is the tools server process that
// TestToolsServerLetsSCCExit starts the way SCC does (stdio pipes, kept open).
func TestHelperToolsServer(t *testing.T) {
	done := os.Getenv(helperDoneEnv)
	if done == "" {
		t.Skip("helper process only")
	}
	ctx, stop := WatchDone(context.Background(), done, 20*time.Millisecond)
	defer stop()
	candidate := func(context.Context) (string, error) { return "--- a/A\n+++ b/A\n", nil }
	relay := func(context.Context, []byte) (int, []byte, error) {
		return 200, []byte(`{"text":"tests run 3, failed 0"}`), nil
	}
	err := Serve(ctx, os.Stdin, os.Stdout, spec, candidate, relay)
	if err != nil && !errors.Is(context.Cause(ctx), ErrGenerationDone) {
		os.Exit(1)
	}
	os.Exit(0)
}

// SCC (pinned engine) stops its MCP servers only from a process "exit"
// handler, and a live child with open stdio pipes keeps Node, and so SCC,
// from exiting: after the final answer the generation hung until the
// launcher's bound (worker exit 124). This plays SCC's part: it keeps the
// server's stdin open, finishes with or without a tool call, writes its
// summary, and then only waits for the child to leave, as Node does. The
// server must exit promptly in both cases, and not before the summary.
func TestToolsServerLetsSCCExit(t *testing.T) {
	for _, withCall := range []bool{false, true} {
		dir := t.TempDir()
		summary := filepath.Join(dir, "run", "summary.json")
		if err := os.Mkdir(filepath.Dir(summary), 0o700); err != nil {
			t.Fatal(err)
		}
		command := exec.Command(os.Args[0], "-test.run=^TestHelperToolsServer$")
		command.Env = append(os.Environ(), helperDoneEnv+"="+summary)
		stdin, err := command.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := command.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan error, 1)
		replies := bufio.NewScanner(stdout)
		ask := func(line string) map[string]any {
			t.Helper()
			if _, err := io.WriteString(stdin, line+"\n"); err != nil {
				t.Fatal(err)
			}
			if !replies.Scan() {
				t.Fatal("no reply to", line)
			}
			var reply map[string]any
			if err := json.Unmarshal(replies.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			return reply
		}
		ask(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
		ask(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		if withCall {
			result := ask(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"build_test","arguments":{"target":"rest-villains"}}}`)["result"].(map[string]any)
			if result["isError"] != false || !strings.Contains(result["content"].([]any)[0].(map[string]any)["text"].(string), "failed 0") {
				t.Fatal("tool result", result)
			}
		}
		go func() {
			// Drain like SCC's stdout listener, then reap.
			_, _ = io.Copy(io.Discard, stdout)
			exited <- command.Wait()
		}()
		select {
		case err := <-exited:
			t.Fatal("tools server left before the generation finished", err)
		case <-time.After(10 * 20 * time.Millisecond):
		}
		// The final answer: SCC writes its summary and returns from its
		// session without touching the server or its stdin.
		if err := os.WriteFile(summary, []byte(`{"exit_reason":"success"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-exited:
			if err != nil {
				t.Fatal("tools server exit", err)
			}
		case <-time.After(5 * time.Second):
			_ = command.Process.Kill()
			<-exited
			t.Fatalf("tools server still running 5 s after SCC's summary (tool call: %v): SCC would never exit", withCall)
		}
		_ = stdin.Close()
	}
}

// Serve returns as soon as its context ends, while it waits on an open stdin.
func TestServeReturnsWhenTheGenerationIsDoneWithStdinOpen(t *testing.T) {
	summary := filepath.Join(t.TempDir(), "summary.json")
	ctx, stop := WatchDone(context.Background(), summary, 10*time.Millisecond)
	defer stop()
	in, feed := io.Pipe()
	defer feed.Close()
	out, replies := io.Pipe()
	served := make(chan error, 1)
	go func() {
		served <- Serve(ctx, in, replies, spec, func(context.Context) (string, error) { return "", nil },
			func(context.Context, []byte) (int, []byte, error) { return 200, []byte(`{"text":"ok"}`), nil })
	}()
	go func() { _, _ = io.WriteString(feed, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n") }()
	// Bounded: if the watcher fired early, Serve returned and never answers.
	pong := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(out).ReadString('\n'); pong <- line }()
	select {
	case line := <-pong:
		if !strings.Contains(line, `"result":{}`) {
			t.Fatal("ping", line)
		}
	case err := <-served:
		t.Fatal("served returned before answering", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no answer to ping")
	}
	select {
	case err := <-served:
		t.Fatal("served returned before the summary", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(summary, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if !errors.Is(err, context.Canceled) || !errors.Is(context.Cause(ctx), ErrGenerationDone) {
			t.Fatal("serve end", err, context.Cause(ctx))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve kept waiting on stdin after the generation finished")
	}
}
