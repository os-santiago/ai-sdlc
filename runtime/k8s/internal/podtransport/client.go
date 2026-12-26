// Package podtransport provides fixed, bounded helper operations for a trusted
// executor controller. It never authorizes a workflow or runs repository code.
package podtransport

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
)

var ErrTransport = errors.New("executor Pod transport failed or exceeded a bound")

// ErrWorkerExited is returned only after the original worker identity is
// observed terminated. Protocol, permission and helper errors never wrap it.
var ErrWorkerExited = errors.New("original executor worker exited during mailbox read")
var ErrPermission = errors.New("executor Pod transport permission denied")
var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]+$`)

// Config is trusted provisioning input, never an issue or model parameter.
// Credentials and CA bytes are explicit; there is no kubeconfig, auth plugin,
// ambient proxy, insecure TLS switch or caller-provided transport callback.
type Config struct {
	APIServer                        string
	CA, ClientCertificate, ClientKey []byte
	BearerToken                      string
	// TokenFile is the mounted, projected service account token BearerToken
	// was read from. When set, every request carries the file's current
	// token instead of the one read at construction (#1703): the kubelet
	// rotates a projected token at 80% of its lifetime, so a token read once
	// expires during a long generation (with expirationSeconds 3600, as
	// little as 12 minutes after it was read). A file that cannot be read,
	// or that holds no well-formed token, falls back to BearerToken.
	//
	// It is never decoded from input (json:"-"): every caller sets its own
	// fixed mount path, so no request can point the client at another file.
	TokenFile string `json:"-"`
}

type Client struct {
	base   string
	config *rest.Config
	http   *http.Client
	// token is the bearer every request carries; for helper requests built
	// outside client-go, read it with bearer.
	token bearerSource
	// websocketRefused records that this cluster refused a helper's WebSocket
	// upgrade without a Status and then opened the same exchange over SPDY
	// (exchangeFixed): later exchanges through this Client use SPDY directly.
	websocketRefused atomic.Bool
}

func NewClient(c Config) (*Client, error) {
	if len(c.APIServer) == 0 || len(c.APIServer) > 2048 || len(c.CA) == 0 || len(c.CA) > 64*1024 || len(c.ClientCertificate) > 64*1024 || len(c.ClientKey) > 64*1024 {
		return nil, ErrTransport
	}
	u, err := url.Parse(c.APIServer)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, ErrTransport
	}
	certificate := len(c.ClientCertificate) > 0 && len(c.ClientKey) > 0
	if (c.BearerToken != "" && (certificate || len(c.BearerToken) < 32 || len(c.BearerToken) > 8192 || !tokenPattern.MatchString(c.BearerToken))) || (c.BearerToken == "" && !certificate) || ((len(c.ClientCertificate) == 0) != (len(c.ClientKey) == 0)) {
		return nil, ErrTransport
	}
	if c.TokenFile != "" && (c.BearerToken == "" || len(c.TokenFile) > 4096) {
		return nil, ErrTransport
	}
	u.Path = ""
	token := bearerSource{initial: c.BearerToken, file: c.TokenFile}
	cfg := &rest.Config{Host: u.String(), BearerToken: c.BearerToken, Timeout: 10 * time.Second,
		Proxy:           func(*http.Request) (*url.URL, error) { return nil, nil },
		TLSClientConfig: rest.TLSClientConfig{CAData: append([]byte(nil), c.CA...), CertData: append([]byte(nil), c.ClientCertificate...), KeyData: append([]byte(nil), c.ClientKey...)},
	}
	if token.file != "" {
		// The current token is set per request by the wrapper; client-go's
		// own token wrapper (BearerTokenFile) re-reads only once a minute
		// and is not used.
		cfg.BearerToken = ""
		cfg.WrapTransport = func(rt http.RoundTripper) http.RoundTripper { return bearerRoundTripper{token: token, next: rt} }
	}
	transportConfig, err := cfg.TransportConfig()
	if err != nil {
		return nil, ErrTransport
	}
	tlsConfig, err := transport.TLSConfigFor(transportConfig)
	if err != nil || tlsConfig == nil {
		return nil, ErrTransport
	}
	tlsConfig.MinVersion = tls.VersionTLS12
	tlsConfig.NextProtos = []string{"http/1.1"}
	roundTripper := &http.Transport{Proxy: nil, TLSClientConfig: tlsConfig,
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: -1}).DialContext,
		TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 5 * time.Second,
		MaxResponseHeaderBytes: 32768, DisableKeepAlives: true, DisableCompression: true,
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	return &Client{base: u.String(), config: cfg, token: token, http: &http.Client{Transport: roundTripper, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// bearerSource is a client's bearer token: the provisioned one, or the
// current content of its token file (Config.TokenFile).
type bearerSource struct{ initial, file string }

// maxTokenBytes bounds a token file read, as the components' own reads.
const maxTokenBytes = 8192

// current returns the token a request carries now. The file is read on
// every call (a small, local, kubelet-written file); a read failure or a
// malformed token keeps the provisioned one, which the API server then
// accepts or refuses as before.
func (b bearerSource) current() string {
	if b.file == "" {
		return b.initial
	}
	f, err := os.Open(b.file)
	if err != nil {
		return b.initial
	}
	defer f.Close()
	// A read that fails midway keeps the provisioned token: a prefix of the
	// file is never sent.
	raw, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+1))
	if err != nil {
		return b.initial
	}
	token := strings.TrimSpace(string(raw))
	if len(raw) > maxTokenBytes || len(token) < 32 || !tokenPattern.MatchString(token) {
		return b.initial
	}
	return token
}

// bearer is the token for a helper request built outside client-go.
func (c *Client) bearer() string { return c.token.current() }

// bearerRoundTripper sets the current token on each client-go request of a
// client with a token file.
type bearerRoundTripper struct {
	token bearerSource
	next  http.RoundTripper
}

func (b bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Header.Get("Authorization") != "" {
		return b.next.RoundTrip(req)
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+b.token.current())
	return b.next.RoundTrip(req)
}
