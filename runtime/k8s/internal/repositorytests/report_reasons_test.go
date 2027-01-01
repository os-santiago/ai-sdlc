package repositorytests

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
)

// Each report refusal names its enumerated reason (issue 960), every reason
// is a tests-container code, and every refusal still matches errRunner.
func TestReportRefusalsNameTheirReason(t *testing.T) {
	var many strings.Builder
	many.WriteString(`<testsuite name="s">`)
	for i := 0; i <= MaxTests; i++ {
		many.WriteString(`<testcase classname="c" name="same"/>`)
	}
	many.WriteString(`</testsuite>`)
	for name, tc := range map[string]struct {
		report string
		reason string
	}{
		"parse":          {`not xml`, RunnerFailureReportParse},
		"root":           {`<html/>`, RunnerFailureReportParse},
		"unknown entity": {`<testsuite name="&e;"/>`, RunnerFailureReportParse},
		"too many tests": {many.String(), RunnerFailureReportTooManyTests},
		"too deep":       {strings.Repeat(`<testsuite name="n">`, MaxSuiteDepth+2) + strings.Repeat(`</testsuite>`, MaxSuiteDepth+2), RunnerFailureReportTooDeep},
		"long suite":     {`<testsuite name="` + strings.Repeat("x", MaxNameBytes+1) + `"/>`, RunnerFailureReportNameTooLong},
		"long class":     {`<testsuite><testcase classname="` + strings.Repeat("x", MaxNameBytes+1) + `" name="t"/></testsuite>`, RunnerFailureReportNameTooLong},
		"illegal name":   {"<testsuite name=\"s\x01\"/>", RunnerFailureReportNameIllegal},
	} {
		_, err := ParseJUnit(strings.NewReader(tc.report))
		if RefusalReason(err) != tc.reason || !errors.Is(err, errRunner) || RunnerFailureCode(TestsContainer, tc.reason) != tc.reason {
			t.Fatal(name, RefusalReason(err), err)
		}
	}
	if _, err := ParseJUnit(io.MultiReader(strings.NewReader(`<testsuite>`), iotest.ErrReader(errors.New("eio")))); RefusalReason(err) != RunnerFailureReportUnreadable {
		t.Fatal("unreadable", err)
	}
	// Over the byte bound, even when the root closed long before.
	for name, prefix := range map[string]string{"open": `<testsuite>`, "closed": `<testsuite/>`} {
		over := io.MultiReader(strings.NewReader(prefix), io.LimitReader(spaces{}, MaxReportStreamBytes))
		if _, err := ParseJUnit(over); RefusalReason(err) != RunnerFailureReportTooLarge {
			t.Fatal("too large", name, err)
		}
	}
	if RefusalReason(errors.New("other")) != "" || RefusalReason(nil) != "" {
		t.Fatal("reason for another error")
	}
}

// readReport names a path, a non-regular file and an over-size file.
func TestReadReportNamesItsRefusals(t *testing.T) {
	workspace := t.TempDir()
	// A sparse file: the size check refuses it before anything is read.
	big, err := os.Create(filepath.Join(workspace, "big.xml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(big.Truncate(MaxReportStreamBytes+1), big.Close()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workspace, "dir.xml"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("big.xml", filepath.Join(workspace, "link.xml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", filepath.Join(workspace, "linkdir")); err != nil {
		t.Fatal(err)
	}
	for rel, reason := range map[string]string{
		"big.xml":         RunnerFailureReportTooLarge,
		"dir.xml":         RunnerFailureReportNotRegular,
		"link.xml":        RunnerFailureReportPath,
		"linkdir/big.xml": RunnerFailureReportPath,
		"../x.xml":        RunnerFailureReportPath,
	} {
		if _, err := readReport(workspace, rel, nil); RefusalReason(err) != reason {
			t.Fatal(rel, RefusalReason(err), err)
		}
	}
	r := Runner{Workspace: "relative", Scratch: t.TempDir()}
	if _, _, _, err := r.execute(context.Background(), []string{"/bin/true"}, 0, nil); RefusalReason(err) != RunnerFailureSetup {
		t.Fatal("setup", err)
	}
}

// Surefire writes the ANSI escape of captured output as &#27;, which Go's
// strict decoder refuses (issue 960). Such characters in output and failure
// messages are replaced, and the statuses are exactly those of the same
// report without them.
func TestControlCharactersOutsideNamesDoNotRefuseTheReport(t *testing.T) {
	clean := `<?xml version="1.0" encoding="UTF-8"?>
<testsuite name="org.acme.GreetingTest" tests="3">
  <testcase classname="org.acme.GreetingTest" name="ok"><system-out>[0mstarted</system-out></testcase>
  <testcase classname="org.acme.GreetingTest" name="fails"><failure message="expected [31mx[0m" type="AssertionError">[0mtrace</failure><system-err>[0m</system-err></testcase>
  <testcase classname="org.acme.GreetingTest" name="skipped"><skipped/></testcase>
</testsuite>`
	want, err := ParseJUnit(strings.NewReader(clean))
	if err != nil || len(want) != 3 {
		t.Fatal("clean report", want, err)
	}
	escaped := strings.NewReplacer("<system-out>[0m", "<system-out>&#27;[0m", `expected [31mx[0m`, `expected &#27;[31mx&#x1b;[0m`, ">[0mtrace", ">&#x1B;[0mtrace\x1b\x01\x7f", "<system-err>[0m", "<system-err>\x1b[0m&#0;&#xFFFE;&#65535;&#xD800;&#99999999999999999999;\xed\xa0\x80\xef\xbf\xbe").Replace(clean)
	if escaped == clean {
		t.Fatal("fixture not escaped")
	}
	got, err := ParseJUnit(strings.NewReader(escaped))
	if err != nil || len(got) != len(want) {
		t.Fatal("escaped report refused", got, err)
	}
	statuses := map[string]int{}
	for key, status := range want {
		if got[key] != status {
			t.Fatal("status changed", key, got[key], status)
		}
		statuses[status]++
	}
	if statuses[Pass] != 1 || statuses[Fail] != 1 || statuses[Skip] != 1 {
		t.Fatal("statuses", statuses)
	}
	// Legal references and characters are kept byte for byte.
	for _, legal := range []string{"&#9;&#10;&#13;&#32;&#x41;&#xFFFD;&#x10000;", "tab\there", "é€😀", "&amp;#27;", "&#27", "&#;"} {
		if out, replaced := neutralizeIllegal([]byte(legal)); replaced || string(out) != legal {
			t.Fatalf("legal %q changed to %q", legal, out)
		}
	}
	for illegal, want := range map[string]string{
		"a\x1bb":      "a�b",
		"a&#27;b":     "a�b",
		"a&#x1b;b":    "a�b",
		"a&#x0001B;b": "a�b",
		"\xff":        "�",
	} {
		if out, replaced := neutralizeIllegal([]byte(illegal)); !replaced || string(out) != want {
			t.Fatalf("illegal %q became %q", illegal, out)
		}
	}
}

// A replaced character in a name could make two names collide ("a\x1b" and
// "a�" would both read "a�"), so a report with a replacement in any
// suite, class or case name is refused; a placeholder already in a name is
// refused too once anything was replaced, and accepted otherwise.
func TestControlCharactersInNamesRefuseTheReport(t *testing.T) {
	for _, report := range []string{
		`<testsuite><testcase classname="c" name="a&#27;"/><testcase classname="c" name="a&#x1b;"/></testsuite>`,
		`<testsuite><testcase classname="c&#27;" name="t"/></testsuite>`,
		"<testsuite name=\"s\x01\"><testcase classname=\"c\" name=\"t\"/></testsuite>",
		`<testsuites><testsuite name="s&#x1B;"><testcase name="t"/></testsuite></testsuites>`,
		"<testsuite><testcase classname=\"c\" name=\"a�\"/><testcase classname=\"c\" name=\"b\"><system-out>&#27;</system-out></testcase></testsuite>",
	} {
		if _, err := ParseJUnit(strings.NewReader(report)); RefusalReason(err) != RunnerFailureReportNameIllegal {
			t.Fatalf("%q: %v", report, err)
		}
	}
	if got, err := ParseJUnit(strings.NewReader("<testsuite><testcase classname=\"c\" name=\"a�\"/></testsuite>")); err != nil || len(got) != 1 {
		t.Fatal("a placeholder in a name without replacements refused", err)
	}
}
