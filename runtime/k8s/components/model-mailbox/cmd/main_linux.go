package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
)

// controlDirectory is where the call budget marker is published: the
// workspace volume the executor watches (executor.WorkspaceDirectory).
const controlDirectory = executor.WorkspaceDirectory

func run(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	if len(args) == 0 {
		return errors.New("expected serve, read, respond, read-tool or respond-tool")
	}
	mode := args[0]
	if mode != "serve" && mode != "read" && mode != "respond" && mode != "read-tool" && mode != "respond-tool" {
		return errors.New("unsupported mailbox mode")
	}
	flags := flag.NewFlagSet("model-mailbox", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	attempt := flags.String("attempt", "", "trusted attempt identity")
	uid := flags.String("pod-uid", "", "expected Pod UID")
	model := flags.String("model", "", "reviewed model, required with token cap")
	maxTokens := flags.Int("max-tokens", 0, "reviewed per-request token cap")
	waitSeconds := flags.Int("wait-seconds", 60, "reviewed per-call window from the profile")
	toolCalls := flags.Int("tool-calls", 0, "generator tool calls allowed in this attempt (0: route off)")
	toolWait := flags.Int("tool-wait-seconds", 0, "window for one generator tool call")
	surface := flags.String("tool-surface", "", "offer the model only this generator tool surface: ci or ci-shell (requires the tool route)")
	modelCalls := flags.Int("model-calls", 0, "the generation's model call allocation; a request beyond it ends the generation on its step budget (0: no limit)")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 {
		return errors.New("invalid mailbox arguments")
	}
	if *waitSeconds < 60 || *waitSeconds > 600 || (mode != "serve" && *waitSeconds != 60) {
		return errors.New("invalid mailbox call window")
	}
	wait := time.Duration(*waitSeconds) * time.Second
	if (*toolCalls == 0) != (*toolWait == 0) || (mode != "serve" && *toolCalls != 0) || (*surface != "" && *toolCalls == 0) {
		return errors.New("invalid mailbox tool limits")
	}
	if (mode != "serve" && (*model != "" || *maxTokens != 0)) || ((*model == "") != (*maxTokens == 0)) {
		return errors.New("invalid mailbox request limits")
	}
	if *modelCalls < 0 || *modelCalls > modelmailbox.MaxRequests || (mode != "serve" && *modelCalls != 0) {
		return errors.New("invalid mailbox call limit")
	}
	id := modelmailbox.Identity{Attempt: *attempt, PodUID: *uid}
	if id.Validate() != nil {
		return errors.New("invalid mailbox identity")
	}
	// This projected file is mounted read-only by the immutable Pod template.
	// Its Kubernetes-managed symlink is expected; no path is accepted from SCC.
	f, err := os.Open("/var/run/ai-sdlc/pod/uid")
	if err != nil {
		return errors.New("Pod UID projection is required")
	}
	observed, readErr := io.ReadAll(io.LimitReader(f, 129))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil || len(observed) > 128 || strings.TrimSpace(string(observed)) != id.PodUID {
		return errors.New("Pod UID does not match assigned executor")
	}
	store, err := modelmailbox.OpenStore("/bridge")
	if err != nil {
		return err
	}
	defer store.Close()
	switch mode {
	case "serve":
		server, err := serveServer(store, id, wait, serveOptions{model: *model, maxTokens: *maxTokens, toolCalls: *toolCalls, toolWait: *toolWait, surface: *surface, modelCalls: *modelCalls, control: controlDirectory})
		if err != nil {
			return err
		}
		return server.Listen(ctx)
	case "read":
		request, err := store.ReadRequest(id)
		if err != nil {
			return err
		}
		return json.NewEncoder(output).Encode(request)
	case "respond":
		raw, err := io.ReadAll(io.LimitReader(input, modelmailbox.MaxEnvelopeBytes+1))
		if err != nil {
			return errors.New("cannot read bounded response")
		}
		response, err := modelmailbox.Decode(raw)
		if err != nil {
			return err
		}
		receipt, err := store.PublishResponse(id, response)
		if err != nil {
			return err
		}
		return json.NewEncoder(output).Encode(receipt)
	case "read-tool":
		request, err := store.ReadToolRequest(id)
		if err != nil {
			return err
		}
		return json.NewEncoder(output).Encode(request)
	case "respond-tool":
		raw, err := io.ReadAll(io.LimitReader(input, modelmailbox.MaxEnvelopeBytes+1))
		if err != nil {
			return errors.New("cannot read bounded tool response")
		}
		response, err := modelmailbox.Decode(raw)
		if err != nil {
			return err
		}
		if err := store.WriteToolResponse(id, response); err != nil {
			return err
		}
		return json.NewEncoder(output).Encode(map[string]string{"published": response.RequestSHA256})
	}
	return errors.New("unsupported mailbox mode")
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	args := os.Args[1:]
	invoke := func() error { return run(ctx, args, os.Stdin, os.Stdout) }
	var err error
	if len(args) > 0 && args[0] == "serve" {
		err = invoke()
	} else {
		deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		err = bounded(deadline, invoke)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		os.Exit(124)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, modelmailbox.ErrPending) {
			os.Exit(3)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// The main process exits on deadline even if a pods/exec peer stalls stdin or
// stdout. A bounded byte count alone cannot bound a blocking pipe operation.
func bounded(ctx context.Context, invoke func() error) error {
	done := make(chan error, 1)
	go func() { done <- invoke() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// serveOptions are the serve mode's validated request, tool and surface flags.
type serveOptions struct {
	model                          string
	maxTokens, toolCalls, toolWait int
	surface                        string
	// modelCalls is the generation's call allocation (0: none); a request
	// beyond it publishes the executor's call budget marker in control.
	modelCalls int
	control    string
}

// serveServer builds the serving mailbox from its flags: the reviewed request
// limits, the tool route, the tool surface and the call limit.
func serveServer(store *modelmailbox.Store, id modelmailbox.Identity, wait time.Duration, o serveOptions) (*modelmailbox.Server, error) {
	var server *modelmailbox.Server
	var err error
	if o.model != "" {
		server, err = modelmailbox.NewRestrictedServer(store, id, wait, modelmailbox.RequestLimits{Model: o.model, MaxTokens: o.maxTokens})
	} else {
		server, err = modelmailbox.NewServer(store, id, wait)
	}
	if err != nil {
		return nil, err
	}
	if o.toolCalls != 0 {
		if err := server.EnableTools(modelmailbox.ToolLimits{MaxCalls: o.toolCalls, Wait: time.Duration(o.toolWait) * time.Second}); err != nil {
			return nil, err
		}
	}
	if o.surface != "" {
		if err := server.RestrictTools(o.surface); err != nil {
			return nil, err
		}
	}
	if o.modelCalls != 0 {
		marker := executor.CallBudget{Version: executor.CallBudgetVersion, PodUID: id.PodUID, Calls: o.modelCalls}
		if err := server.LimitCalls(o.modelCalls, func(ctx context.Context) error {
			return executor.PublishCallBudget(ctx, o.control, marker)
		}); err != nil {
			return nil, err
		}
	}
	return server, nil
}
