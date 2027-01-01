package project

import (
	"reflect"
	"strings"
	"testing"
)

// Issue #1296: Violations lists every way the changes break the scope, not
// only the first reason class, and Reason keeps the class publication
// refuses with (a path violation wins over a size violation).
func TestViolationsListsEveryViolation(t *testing.T) {
	p := Publication{Allow: []string{"src/**"}, Deny: []string{"src/gen/**"}, MaxChangedFiles: 3, MaxChangedBytes: 40, MaxFileBytes: 20}
	text := func(s string) []byte { return []byte(s) }
	changes := []ScopeChange{
		{Path: "src/a.go", Before: true, BeforeMode: 0644, Mode: 0644, Data: text("package a\n")},
		{Path: "docs/x.md", Before: true, BeforeMode: 0644, Mode: 0644, Data: text("x\n")},
		{Path: "src/gen/y.go", Mode: 0644, Data: text("package gen\n")},
		{Path: "src/b.go", Before: true, BeforeMode: 0644, Deleted: true},
		{Path: "src/run.sh", Before: true, BeforeMode: 0755, Mode: 0755, Data: text("echo\n")},
		{Path: "src/big.go", Mode: 0644, Data: text(strings.Repeat("x", 21))},
		{Path: "src/bin.go", Mode: 0644, Data: text("a\x00")},
		{Path: "src/empty.go", Mode: 0644, Data: []byte{}},
		{Path: ".github/workflows/ci.yml", Mode: 0644, Data: text("on: push\n")},
	}
	v := p.Violations(changes)
	want := []ScopePath{{"docs/x.md", ScopeNotAllowed}, {"src/gen/y.go", ScopeNotAllowed}, {"src/b.go", ScopeDeleted},
		{"src/run.sh", ScopeModeChanged}, {"src/bin.go", ScopeContent}, {"src/empty.go", ScopeContent}, {".github/workflows/ci.yml", ScopeNotAllowed}}
	if !reflect.DeepEqual(v.OutOfScope, want) {
		t.Fatal(v.OutOfScope)
	}
	if v.ChangedFiles != 9 || !v.TooManyFiles() || v.MaxChangedFiles != 3 {
		t.Fatal("count", v.ChangedFiles, v.MaxChangedFiles)
	}
	if !reflect.DeepEqual(v.Oversized, []string{"src/big.go"}) || v.MaxFileBytes != 20 {
		t.Fatal("oversized", v.Oversized)
	}
	if v.ChangedBytes != 10+2+12+5+21+2+0+9 || !v.TooManyBytes() {
		t.Fatal("bytes", v.ChangedBytes)
	}
	if v.Reason() != OutOfPublicationScope || v.Empty {
		t.Fatal(v.Reason())
	}
}

func TestViolationsReasonClasses(t *testing.T) {
	p := Publication{Allow: []string{"**"}, MaxChangedFiles: 2, MaxChangedBytes: 30, MaxFileBytes: 20}
	file := func(path string, n int) ScopeChange {
		return ScopeChange{Path: path, Mode: 0644, Data: []byte(strings.Repeat("x", n))}
	}
	for name, c := range map[string]struct {
		changes []ScopeChange
		want    string
	}{
		"inside":         {[]ScopeChange{file("a", 10), file("b", 10)}, ""},
		"empty":          {nil, OutOfPublicationScope},
		"too many files": {[]ScopeChange{file("a", 1), file("b", 1), file("c", 1)}, DeltaTooLarge},
		"file too large": {[]ScopeChange{file("a", 21)}, DeltaTooLarge},
		"too many bytes": {[]ScopeChange{file("a", 16), file("b", 16)}, DeltaTooLarge},
		"path wins":      {[]ScopeChange{file("a", 21), {Path: "b", Deleted: true, Before: true, BeforeMode: 0644}}, OutOfPublicationScope},
	} {
		if got := p.Violations(c.changes).Reason(); got != c.want {
			t.Fatalf("%s: %q", name, got)
		}
	}
	// The writer's own per-file bound applies below a larger manifest limit.
	large := Publication{Allow: []string{"**"}, MaxChangedFiles: 2, MaxChangedBytes: 4 << 20, MaxFileBytes: 1 << 20}
	if v := large.Violations([]ScopeChange{file("a", MaxPublishedFileBytes+1)}); v.MaxFileBytes != MaxPublishedFileBytes || len(v.Oversized) != 1 {
		t.Fatal(v)
	}
}

// A NUL byte anywhere, including the first byte, is binary content.
func TestViolationsRefuseALeadingNUL(t *testing.T) {
	p := Publication{Allow: []string{"**"}, MaxChangedFiles: 2, MaxChangedBytes: 30, MaxFileBytes: 20}
	v := p.Violations([]ScopeChange{{Path: "a", Mode: 0644, Data: []byte("\x00abc")}})
	if len(v.OutOfScope) != 1 || v.OutOfScope[0].Why != ScopeContent {
		t.Fatalf("%+v", v)
	}
}
