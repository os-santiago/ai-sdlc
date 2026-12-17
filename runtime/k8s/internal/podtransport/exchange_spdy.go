package podtransport

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/httpstream"
	spdystream "k8s.io/apimachinery/pkg/util/httpstream/spdy"
	protocol "k8s.io/apimachinery/pkg/util/remotecommand"
	"k8s.io/client-go/rest"
)

// refusalBodyLimit bounds the body of a refused upgrade that client-go
// decodes as a Status; the WebSocket path reads at most the same.
const refusalBodyLimit = 64 * 1024

// errSPDYUpgradeRefused is the cause of a refused SPDY upgrade whose body
// is not a Kubernetes Status.
var errSPDYUpgradeRefused = errors.New("spdy upgrade refused")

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
	wrapper, upgrader, err := boundedSPDY(s.client.config)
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
	var conn httpstream.Connection
	if response.StatusCode == http.StatusSwitchingProtocols {
		conn, err = upgrader.NewConnection(response)
		response.Body.Close()
	} else {
		// A refused upgrade (no 101) is decoded here, as client-go did before
		// 1.36: its SPDY code moved to k8s.io/streaming, which flattens the
		// answer's Status into a plain error, so an RBAC 403 would read as a
		// transport fault instead of a permission refusal (#1382).
		// refusalCause reads at most refusalBodyLimit and closes the body.
		err = refusalCause(errSPDYUpgradeRefused, response)
	}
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
		// A refusal whose body did not arrive before the exchange's deadline
		// (or a cancelled ctx) was cut by that bound, not refused.
		if deadline, bounded := ctx.Deadline(); ctx.Err() != nil || bounded && !time.Now().Before(deadline) {
			return nil, 0, s.interrupted(ctx)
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

	// client-go waits up to 30 s for each stream's reply, whatever ctx says;
	// the exchange waits only until its own deadline. A creation still
	// waiting then ends with the closed connection.
	created := make(chan spdyStreams, 1)
	go func() { created <- createStreams(conn, operation.stdin) }()
	var streams spdyStreams
	select {
	case streams = <-created:
	case <-ctx.Done():
		return nil, 0, s.interrupted(ctx)
	}
	if streams.err != nil {
		return nil, 0, s.interrupted(ctx)
	}

	written := make(chan error, 1)
	go func() {
		if streams.stdin == nil {
			written <- nil
			return
		}
		for remaining := input; len(remaining) > 0; {
			n := min(len(remaining), 16*1024)
			if _, err := streams.stdin.Write(remaining[:n]); err != nil {
				written <- err
				return
			}
			remaining = remaining[n:]
		}
		// Close half-closes the stream: the helper reads EOF on stdin.
		written <- streams.stdin.Close()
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
	go read(streams.stdout, stdout, operation.outputLimit)
	go read(streams.stderr, stderr, 8192)
	go read(streams.status, status, 8192)
	wg.Wait() // orders violated before its read below
	// Whether the connection had already ended before this side closed it.
	var dropped bool
	select {
	case <-conn.CloseChan():
		dropped = true
	default:
	}
	conn.Close()
	writeErr := <-written
	if violated {
		return nil, 0, ErrTransport
	}
	if ctx.Err() != nil {
		return nil, 0, s.interrupted(ctx)
	}
	if writeErr != nil {
		// A helper that exited nonzero before reading all of stdin is named
		// by its exit code; anything else is an interrupted exchange.
		if raw, code, err := helperResult(stdout, stderr, status); err == nil && code > 0 {
			return raw, code, nil
		}
		return nil, 0, s.interrupted(ctx)
	}
	if status.Len() == 0 && dropped {
		// The connection ended before any status, as an abnormal WebSocket
		// closure does: the same transient exec cause.
		return nil, 0, s.interrupted(ctx)
	}
	return helperResult(stdout, stderr, status)
}

// spdyStreams are one exec's V4 streams, created in the kubelet's order.
type spdyStreams struct {
	status, stdin, stdout, stderr httpstream.Stream
	err                           error
}

func createStreams(conn httpstream.Connection, stdin bool) (streams spdyStreams) {
	headers := http.Header{}
	create := func(kind string) httpstream.Stream {
		if streams.err != nil {
			return nil
		}
		headers.Set(core.StreamType, kind)
		stream, err := conn.CreateStream(headers)
		streams.err = err
		return stream
	}
	streams.status = create(core.StreamTypeError)
	if stdin {
		streams.stdin = create(core.StreamTypeStdin)
	}
	streams.stdout = create(core.StreamTypeStdout)
	streams.stderr = create(core.StreamTypeStderr)
	return streams
}

// boundedSPDY is client-go's SPDY round tripper (spdy.RoundTripperFor) with
// a dialer bound to the request's ctx for the whole exchange: client-go
// honours ctx only while dialing, so a server that stalls the upgrade
// request or its answer would otherwise outlive the exchange's deadline. The
// connection takes ctx's deadline (as the WebSocket path sets its read and
// write deadlines) and is closed when ctx ends. The controller dials the API
// server directly (its rest.Config has no proxy).
func boundedSPDY(config *rest.Config) (http.RoundTripper, *spdystream.SpdyRoundTripper, error) {
	tlsConfig, err := rest.TLSConfigFor(config)
	if err != nil || tlsConfig == nil {
		return nil, nil, ErrTransport
	}
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if deadline, ok := ctx.Deadline(); ok {
			if err := conn.SetDeadline(deadline); err != nil {
				conn.Close()
				return nil, err
			}
		}
		context.AfterFunc(ctx, func() { conn.Close() })
		return conn, nil
	}
	upgrader, err := spdystream.NewRoundTripperWithConfig(spdystream.RoundTripperConfig{
		UpgradeTransport: &http.Transport{TLSClientConfig: tlsConfig, DialContext: dial},
		PingPeriod:       5 * time.Second,
	})
	if err != nil {
		return nil, nil, err
	}
	wrapper, err := rest.HTTPWrappersForConfig(config, upgrader)
	if err != nil {
		return nil, nil, err
	}
	return wrapper, upgrader, nil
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
