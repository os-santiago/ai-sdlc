package podtransport

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gorilla/websocket"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/httpstream/wsstream"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
)

// websocketUpgrade is client-go's WebSocket upgrade round tripper
// (transport/websocket.RoundTripper) with one addition: it keeps the HTTP
// status of the handshake answer. gorilla reports ErrBadHandshake both for a
// refusal (no 101) and for a 101 whose Upgrade, Connection or
// Sec-WebSocket-Accept headers are wrong; only the first means nothing ran,
// so only it may fall back to SPDY (exchangeFixed). Authentication stays
// with client-go's wrappers for the rest.Config.
type websocketUpgrade struct {
	config *rest.Config
	conn   *websocket.Conn
	// status is the handshake answer's HTTP status, 0 when none was read.
	status int
}

// refusedBeforeSwitching reports a handshake answered without a 101.
func (u *websocketUpgrade) refusedBeforeSwitching() bool {
	return u.status != 0 && u.status != http.StatusSwitchingProtocols
}

func (u *websocketUpgrade) Connection() *websocket.Conn { return u.conn }
func (u *websocketUpgrade) DataBufferSize() int         { return 32 * 1024 }

func (u *websocketUpgrade) RoundTrip(request *http.Request) (*http.Response, error) {
	transportConfig, err := u.config.TransportConfig()
	if err != nil {
		return nil, err
	}
	tlsConfig, err := transport.TLSConfigFor(transportConfig)
	if err != nil {
		return nil, err
	}
	protocols := request.Header[wsstream.WebSocketProtocolHeader]
	header := request.Header.Clone()
	delete(header, wsstream.WebSocketProtocolHeader)
	dialer := websocket.Dialer{
		Proxy:           u.config.Proxy,
		TLSClientConfig: tlsConfig,
		Subprotocols:    protocols,
		ReadBufferSize:  u.DataBufferSize() + 1024,
		WriteBufferSize: u.DataBufferSize() + 1024,
	}
	target := *request.URL
	if target.Scheme != "https" {
		return nil, fmt.Errorf("unexpected exec scheme %q", target.Scheme)
	}
	target.Scheme = "wss"
	conn, response, err := dialer.DialContext(request.Context(), target.String(), header)
	if response != nil {
		u.status = response.StatusCode
	}
	if err != nil {
		if errors.Is(err, websocket.ErrBadHandshake) {
			return nil, &httpstream.UpgradeFailureError{Cause: refusalCause(err, response)}
		}
		return nil, err
	}
	if !accepted(protocols, conn.Subprotocol()) {
		conn.Close()
		return nil, &httpstream.UpgradeFailureError{Cause: fmt.Errorf("invalid protocol, expected one of %q", protocols)}
	}
	u.conn = conn
	return response, nil
}

func accepted(offered []string, chosen string) bool {
	for _, protocol := range offered {
		if protocol == chosen {
			return true
		}
	}
	return false
}

var statusCodecs = func() serializer.CodecFactory {
	scheme := runtime.NewScheme()
	scheme.AddUnversionedTypes(meta.SchemeGroupVersion, &meta.Status{})
	return serializer.NewCodecFactory(scheme)
}()

// refusalCause is client-go's: a Kubernetes Status body becomes a
// StatusError (so Forbidden and throttling keep their meaning), anything
// else keeps the bad handshake with the answer's status line.
func refusalCause(err error, response *http.Response) error {
	if response == nil || response.Body == nil {
		return err
	}
	defer response.Body.Close()
	cause := fmt.Errorf("%w (%s)", err, response.Status)
	body, readErr := io.ReadAll(io.LimitReader(response.Body, refusalBodyLimit))
	if readErr != nil || len(strings.TrimSpace(string(body))) == 0 {
		return cause
	}
	if decoded, _, decodeErr := statusCodecs.UniversalDecoder().Decode(body, nil, &meta.Status{}); decodeErr == nil {
		if status, ok := decoded.(*meta.Status); ok {
			return &apierrors.StatusError{ErrStatus: *status}
		}
	}
	return cause
}

// websocketRoundTripper wraps the upgrade with the rest.Config's
// authentication, as transport/websocket.RoundTripperFor does.
func websocketRoundTripper(config *rest.Config) (http.RoundTripper, *websocketUpgrade, error) {
	transportConfig, err := config.TransportConfig()
	if err != nil {
		return nil, nil, err
	}
	upgrade := &websocketUpgrade{config: config}
	wrapper, err := transport.HTTPWrappersForConfig(transportConfig, upgrade)
	if err != nil {
		return nil, nil, err
	}
	return wrapper, upgrade, nil
}
