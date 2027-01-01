package modelmailbox

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"
)

// Issue #1846: the broker's truncated turn reaches the engine as an
// ordinary 200 answer with its exact bytes, before and after the keepalive
// commit (a non-200 after the commit would be aborted), and the mailbox
// names it in the pod log without any content. An ordinary or failed answer is
// not named.
func TestTruncatedTurnReachesTheEngineAndIsLogged(t *testing.T) {
	logs := captureLog(t)
	s, _, server := setupKeepaliveServer(t, 2*time.Second, time.Second, 20*time.Millisecond)
	done := send(server, testBody)
	response := testResponse(awaitRequest(t, s))
	response.Payload = TruncatedTurn()
	if err := s.WriteResponse(testIdentity, response); err != nil {
		t.Fatal(err)
	}
	if got := result(t, done, 200); !bytes.Equal(got.body, TruncatedTurn()) {
		t.Fatalf("early truncated turn changed: %q", got.body)
	}

	committed, _, committedServer := setupKeepaliveServer(t, 2*time.Second, 50*time.Millisecond, 20*time.Millisecond)
	r, _ := post(t, committedServer)
	response = testResponse(awaitRequest(t, committed))
	if r.StatusCode != 200 {
		t.Fatal("headers not committed", r.StatusCode)
	}
	response.Payload = TruncatedTurn()
	if err := committed.WriteResponse(testIdentity, response); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil || !bytes.HasSuffix(body, TruncatedTurn()) || strings.TrimSpace(string(bytes.TrimSuffix(body, TruncatedTurn()))) != "" {
		t.Fatalf("committed truncated turn changed: %q %v", body, err)
	}
	if n := strings.Count(logs.String(), "model response truncated turn sequence=1"); n != 2 {
		t.Fatalf("truncated turn logged %d times:\n%s", n, logs.String())
	}

	plain, _, plainServer := setupKeepaliveServer(t, 2*time.Second, time.Second, 20*time.Millisecond)
	done = send(plainServer, testBody)
	if err := plain.WriteResponse(testIdentity, testResponse(awaitRequest(t, plain))); err != nil {
		t.Fatal(err)
	}
	result(t, done, 200)
	// Nor is a failed answer that happens to carry the same bytes: only a
	// 200 is a turn the engine reads.
	failed, _, failedServer := setupKeepaliveServer(t, 2*time.Second, time.Second, 20*time.Millisecond)
	done = send(failedServer, testBody)
	response = testResponse(awaitRequest(t, failed))
	response.Status, response.Payload = 502, TruncatedTurn()
	if err := failed.WriteResponse(testIdentity, response); err != nil {
		t.Fatal(err)
	}
	result(t, done, 502)
	if strings.Count(logs.String(), "truncated turn") != 2 {
		t.Fatalf("an ordinary answer was named a truncated turn:\n%s", logs.String())
	}
}
