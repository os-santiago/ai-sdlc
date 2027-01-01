package store

import (
	"strings"
	"testing"
)

// The store keeps only a location migration 0106's checks admit.
func TestSyntaxLocationValid(t *testing.T) {
	for _, ok := range []SyntaxLocation{{"src/a.py", 0}, {"a.go", MaxSyntaxLine}, {strings.Repeat("a", MaxSyntaxPathBytes), 1}} {
		if !ok.Valid() {
			t.Fatal(ok)
		}
	}
	for _, bad := range []SyntaxLocation{{"", 1}, {"../a.py", 1}, {"a b.py", 1}, {"a.py", -1}, {"a.py", MaxSyntaxLine + 1}, {strings.Repeat("a", MaxSyntaxPathBytes+1), 1}} {
		if bad.Valid() {
			t.Fatal(bad)
		}
	}
}
