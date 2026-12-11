package podtransport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/httpstream"
	protocol "k8s.io/apimachinery/pkg/util/remotecommand"
	"k8s.io/client-go/transport/spdy"
)

// refusalBodyLimit bounds the body of a refused upgrade that client-go
// decodes as a Status; the WebSocket path reads at most the same.
const refusalBodyLimit = 64 * 1024

// exchangeSPDY runs one helper over SPDY with the V4 channel protocol: the
// path kubectl falls back to when the API server cannot translate a
// WebSocket exec, as on OpenShift 4.21 (#1168). It keeps every guarantee of
// the WebSocket exchange: the same per-channel byte limits (an overflow
// fails the exchange), the same deadline, stdin delivered and then closed,
// an explicit, strictly decoded status (the kubelet writes one on success
// too from V4) and no retry. Only V4 is offered; earlier versions encode the
// status differently.
func (s *Session) exchangeSPDY(ctx context.Context, operation helperOperation, target string, input []byte) ([]byte, int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, 0, ErrTransport
	}
	wrapper, upgrader, err := spdy.RoundTripperFor(s.client.config)
	if err != nil {
		return nil, 0, ErrTransport
	}
	// A redirect is never followed: its answer is a refused upgrade.
	client := &http.Client{Transport: wrapper, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request.Header.Add(httpstream.HeaderProtocolVersion, protocol.StreamProtocolV4Name)
	response, err := client.Do(request)
	if err != nil {
		if tlsRefusal(err) {
			return nil, 0, ErrTransport
		}
		return nil, 0, s.interrupted(ctx)
	}
	response.Body = struct {
		io.Reader
		io.Closer
	}{io.LimitReader(response.Body, refusalBodyLimit), response.Body}
	conn, err := upgrader.NewConnection(response)
	response.Body.Close()
	if err != nil {
		var status apierrors.APIStatus
		if errors.As(err, &status) {
			if apierrors.IsForbidden(err) {
				return nil, 0, ErrPermission
			}
			if transientStatus(int(status.Status().Code)) {
				return nil, 0, s.interrupted(ctx)
			}
			return nil, 0, ErrTransport
		}
		// Refused without a Status on both protocols: the cluster cannot
		// open an exec stream to the helper at all.
		return nil, 0, transportError{"upgrade"}
	}
	defer conn.Close()
	if response.Header.Get(httpstream.HeaderProtocolVersion) != protocol.StreamProtocolV4Name {
		return nil, 0, ErrTransport
	}
	s.client.websocketRefused.Store(true)
	// Closing the connection resets every stream, which unblocks each reader
	// and the writer. A reset stream reads as EOF, so a cancelled exchange is
	// told apart by ctx below, and an incomplete one by its missing status.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	headers := http.Header{}
	headers.Set(core.StreamType, core.StreamTypeError)
	errorStream, err := conn.CreateStream(headers)
	if err != nil {
		return nil, 0, s.interrupted(ctx)
	}
	var stdin httpstream.Stream
	if operation.stdin {
		headers.Set(core.StreamType, core.StreamTypeStdin)
		if stdin, err = conn.CreateStream(headers); err != nil {
			return nil, 0, s.interrupted(ctx)
		}
	}
	headers.Set(core.StreamType, core.StreamTypeStdout)
	stdoutStream, err := conn.CreateStream(headers)
	if err != nil {
		return nil, 0, s.interrupted(ctx)
	}
	headers.Set(core.StreamType, core.StreamTypeStderr)
	stderrStream, err := conn.CreateStream(headers)
	if err != nil {
		return nil, 0, s.interrupted(ctx)
	}

	written := make(chan error, 1)
	go func() {
		if stdin == nil {
			written <- nil
			return
		}
		for remaining := input; len(remaining) > 0; {
			n := min(len(remaining), 16*1024)
			if _, err := stdin.Write(remaining[:n]); err != nil {
				written <- err
				return
			}
			remaining = remaining[n:]
		}
		// Close half-closes the stream: the helper reads EOF on stdin.
		written <- stdin.Close()
	}()
	stdout, stderr, status := newFrames(operation.outputLimit), newFrames(8192), newFrames(8192)
	var wg sync.WaitGroup
	var overflow sync.Once
	violated := false
	read := func(stream io.Reader, buffer *frames, limit int) {
		defer wg.Done()
		if !readBounded(stream, buffer, limit, operation.frames) {
			overflow.Do(func() { violated = true; conn.Close() })
		}
	}
	wg.Add(3)
	go read(stdoutStream, stdout, operation.outputLimit)
	go read(stderrStream, stderr, 8192)
	go read(errorStream, status, 8192)
	wg.Wait() // orders violated before its read below
	conn.Close()
	writeErr := <-written
	if violated {
		return nil, 0, ErrTransport
	}
	if ctx.Err() != nil || writeErr != nil {
		return nil, 0, s.interrupted(ctx)
	}
	return helperResult(stdout, stderr, status)
}

// readBounded copies one stream into buffer until EOF. It reports false when
// the stream exceeds limit bytes or delivers frames reads without any byte;
// a read error ends the stream as EOF does, and the caller relies on the
// explicit status and ctx to tell a complete exchange from a broken one.
func readBounded(stream io.Reader, buffer *frames, limit, frames int) bool {
	chunk := make([]byte, min(limit+1, 32*1024))
	for empty := 0; ; {
		n, err := stream.Read(chunk)
		if buffer.Len()+n > limit {
			return false
		}
		buffer.add(chunk[:n])
		if err != nil {
			return true
		}
		if n == 0 {
			if empty++; empty >= frames {
				return false
			}
		}
	}
}
