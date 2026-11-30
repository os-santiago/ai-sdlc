package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

func TestDeadlineBoundsStalledInputAndOutput(t *testing.T) {
	for _, mode := range []string{"input", "output"} {
		t.Run(mode, func(t *testing.T) {
			r, w := io.Pipe()
			defer r.Close()
			defer w.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := bounded(ctx, func() error {
				if mode == "input" {
					_, err := io.ReadAll(io.LimitReader(r, 1024))
					return err
				}
				_, err := w.Write([]byte("bounded result"))
				return err
			})
			if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
				t.Fatal("I/O was not bounded", err)
			}
		})
	}
}

func TestCallWindowArgumentIsBoundedAndServeOnly(t *testing.T) {
	for _, args := range [][]string{
		{"serve", "--attempt", "a-1", "--pod-uid", "u", "--wait-seconds", "59"},
		{"serve", "--attempt", "a-1", "--pod-uid", "u", "--wait-seconds", "601"},
		{"read", "--attempt", "a-1", "--pod-uid", "u", "--wait-seconds", "120"},
	} {
		if err := run(context.Background(), args, nil, io.Discard); err == nil || err.Error() != "invalid mailbox call window" {
			t.Fatal("window accepted", args, err)
		}
	}
	err := run(context.Background(), []string{"serve", "--attempt", "a-1", "--pod-uid", "u", "--wait-seconds", "300"}, nil, io.Discard)
	if err != nil && err.Error() == "invalid mailbox call window" {
		t.Fatal("valid window refused")
	}
}

// --tool-surface belongs to a generation with the tool route.
func TestOmitShellToolRequiresTheToolRoute(t *testing.T) {
	for _, args := range [][]string{
		{"serve", "--attempt", "a-1", "--pod-uid", "u", "--tool-surface", "ci"},
		{"read", "--attempt", "a-1", "--pod-uid", "u", "--tool-surface", "ci"},
	} {
		if err := run(context.Background(), args, nil, io.Discard); err == nil || err.Error() != "invalid mailbox tool limits" {
			t.Fatal("shell omission without the tool route accepted", args, err)
		}
	}
	err := run(context.Background(), []string{"serve", "--attempt", "a-1", "--pod-uid", "u", "--tool-calls", "2", "--tool-wait-seconds", "300", "--tool-surface", "ci"}, nil, io.Discard)
	if err != nil && err.Error() == "invalid mailbox tool limits" {
		t.Fatal("shell omission with the tool route refused")
	}
}

// The serve flags wire the tool surface: a ci server publishes the model
// request without the tools the surface withholds; an unknown surface is
// refused.
func TestServeWiresTheToolSurface(t *testing.T) {
	id := modelmailbox.Identity{Attempt: "11111111-1111-4111-8111-111111111111-1", PodUID: "22222222-2222-4222-8222-222222222222"}
	for _, surface := range []string{"", "ci"} {
		store, err := modelmailbox.OpenStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		server, err := serveServer(store, id, time.Second, serveOptions{toolCalls: 1, toolWait: 120, surface: surface})
		if err != nil {
			t.Fatal(err)
		}
		httpServer := httptest.NewServer(server)
		body := `{"model":"m","messages":[{"role":"user","content":"x"}],"tools":[` +
			`{"type":"function","function":{"name":"read_file"}},{"type":"function","function":{"name":"run_shell"}}]}`
		go func() {
			client := &http.Client{Timeout: 2 * time.Second}
			if r, err := client.Post(httpServer.URL+"/v1/chat/completions", "application/json", strings.NewReader(body)); err == nil {
				r.Body.Close()
			}
		}()
		var request modelmailbox.Envelope
		for deadline := time.Now().Add(2 * time.Second); ; {
			if request, err = store.ReadRequest(id); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("request not published", surface)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if strings.Contains(string(request.Payload), "run_shell") != (surface == "") {
			t.Fatalf("surface %q published %s", surface, request.Payload)
		}
		httpServer.Close()
		store.Close()
	}
	store, _ := modelmailbox.OpenStore(t.TempDir())
	defer store.Close()
	if _, err := serveServer(store, id, time.Second, serveOptions{toolCalls: 1, toolWait: 120, surface: "everything"}); err == nil {
		t.Fatal("unknown surface accepted")
	}
}
