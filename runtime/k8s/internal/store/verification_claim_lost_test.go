package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

// Issue #1861: only a claim row that did not match names the claim lost; a
// failed read (connection, timeout) stays a plain ErrExecution. Both refuse.
func TestClaimReadErrorNamesOnlyALostClaim(t *testing.T) {
	if err := claimReadError(sql.ErrNoRows); !errors.Is(err, ErrVerificationClaimLost) || !errors.Is(err, ErrExecution) {
		t.Fatal("no row", err)
	}
	for _, read := range []error{context.DeadlineExceeded, sql.ErrConnDone, errors.New("connection reset")} {
		if err := claimReadError(read); errors.Is(err, ErrVerificationClaimLost) || !errors.Is(err, ErrExecution) {
			t.Fatal("read failure named lost", read, err)
		}
	}
}
