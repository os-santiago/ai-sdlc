package podtransport

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fixtureNetwork int

const (
	loopback fixtureNetwork = iota
	inMemory
)

// Real sockets do not block durably in synctest. Use httptest's in-memory
// TLS dialer there, retaining the client's trust roots and transport limits.
func (network fixtureNetwork) client(t *testing.T, handler http.Handler, cfg Config) *Client {
	t.Helper()
	var server *httptest.Server
	var dialer *http.Transport
	if network == inMemory {
		server = httptest.NewTestServer(t, handler)
		dialer = server.Client().Transport.(*http.Transport)
		cfg.APIServer = "https://example.com"
	} else {
		server = httptest.NewTLSServer(handler)
		t.Cleanup(server.Close)
		cfg.APIServer = server.URL
	}
	cfg.CA = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if dialer != nil {
		tr := client.http.Transport.(*http.Transport)
		dialer.TLSClientConfig = tr.TLSClientConfig.Clone()
		dialer.TLSClientConfig.ServerName = "example.com"
		tr.DialTLSContext = dialer.DialTLSContext
	}
	return client
}
