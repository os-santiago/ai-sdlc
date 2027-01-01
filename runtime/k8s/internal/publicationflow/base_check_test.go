package publicationflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type fixedBase struct {
	head  string
	err   error
	reads int
}

func (b *fixedBase) MainHead(ctx context.Context) (string, error) {
	b.reads++
	if _, ok := ctx.Deadline(); !ok {
		return "", errors.New("unbounded read")
	}
	return b.head, b.err
}

// The check before the claim stops a publication only when main is read and
// differs from the source (issue #1265). Without a reader, or when main
// cannot be read or is not a commit SHA, the publication proceeds as before,
// and the pull request's creation response still catches a moved base.
func TestBaseMovedOnlyOnAReadDifferentMain(t *testing.T) {
	source := strings.Repeat("d", 40)
	var lines []string
	logf := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	if baseMoved(context.Background(), lookup{log: logf}, source) || len(lines) != 0 {
		t.Fatal("no reader stopped publication")
	}
	for _, c := range []struct {
		name string
		base *fixedBase
		want bool
		line string
	}{
		{"unchanged", &fixedBase{head: source}, false, ""},
		{"moved", &fixedBase{head: strings.Repeat("9", 40)}, true, "publication base check: outcome=base-moved"},
		{"unreadable", &fixedBase{err: errors.New("status 503 secret body")}, false, "publication base check: outcome=unavailable"},
		{"not-a-sha", &fixedBase{head: "main"}, false, "publication base check: outcome=unavailable"},
	} {
		lines = nil
		got := baseMoved(context.Background(), lookup{base: c.base, log: logf}, source)
		if got != c.want || c.base.reads != 1 {
			t.Fatal(c.name, got, c.base.reads)
		}
		if (c.line == "") != (len(lines) == 0) || (c.line != "" && (len(lines) != 1 || lines[0] != c.line)) {
			t.Fatal(c.name, lines)
		}
	}
}
