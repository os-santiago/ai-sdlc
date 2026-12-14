package repositorytests

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"testing/iotest"
)

// spaces is an endless stream of spaces.
type spaces struct{}

func (spaces) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

// junitFixtures are reports the former parser read, accepted or refused,
// including the shapes the streaming parser must treat exactly as before.
func junitFixtures() []string {
	var many strings.Builder
	many.WriteString(`<testsuite name="s">`)
	for i := 0; i <= MaxTests; i++ {
		many.WriteString(`<testcase classname="c" name="same"/>`)
	}
	many.WriteString(`</testsuite>`)
	return []string{
		report,
		many.String(),
		``, `not xml`, `<html/>`, `<testsuite><testcase name="a">`, `<testsuite name="&e;"/>`,
		`<!DOCTYPE x [<!ENTITY e "x">]><testsuite name="&e;"/>`,
		`<testsuite name="s"><testcase classname="c" name="t"/><testcase classname="c" name="t"><failure/></testcase></testsuite>`,
		`<testsuite name="a/b"><testcase classname="c" name="t"/></testsuite>`,
		`<testsuite name="a"><testsuite name="b"><testcase classname="c" name="t"/></testsuite></testsuite>`,
		strings.Repeat(`<testsuite name="n">`, MaxSuiteDepth+1) + strings.Repeat(`</testsuite>`, MaxSuiteDepth+1),
		strings.Repeat(`<testsuite name="n">`, MaxSuiteDepth+2) + strings.Repeat(`</testsuite>`, MaxSuiteDepth+2),
		`<testsuite name="` + strings.Repeat("x", MaxNameBytes) + `"><testcase name="` + strings.Repeat("y", MaxNameBytes) + `"/></testsuite>`,
		`<testsuite name="` + strings.Repeat("x", MaxNameBytes+1) + `"/>`,
		`<testsuite><testcase classname="` + strings.Repeat("x", MaxNameBytes+1) + `" name="t"/></testsuite>`,
		// Prolog, comments, processing instructions, CDATA and whitespace.
		"<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!-- c --><?pi x?>\n<testsuites name=\"all\"><!-- <testcase name=\"no\"/> --><testsuite name=\"s\"><testcase classname=\"c\" name=\"t\"><system-out><![CDATA[<testcase name=\"no\"/> &#27; ]]></system-out></testcase></testsuite></testsuites>",
		// Elements the verdict ignores, and cases inside them.
		`<testsuite name="s"><properties><property name="p" value="v"/><testcase name="hidden"/></properties><failure/><testcase classname="c" name="t"><testcase name="inner"><failure/></testcase><testsuite name="x"><testcase name="y"/></testsuite><system-out><failure/></system-out></testcase></testsuite>`,
		// Status precedence and direct children only.
		`<testsuite><testcase name="a"><skipped/><error message="m">body</error></testcase><testcase name="b"><skipped message="s"/></testcase><testcase name="c"><flaky><failure/></flaky></testcase></testsuite>`,
		// Namespaces and repeated attributes: the last local name wins.
		`<j:testsuites xmlns:j="urn:j"><j:testsuite j:name="ns"><j:testcase classname="c" name="t" x:name="u" xmlns:x="urn:x"><j:failure/></j:testcase></j:testsuite></j:testsuites>`,
		`<testsuite xmlns:name="urn:n"><testcase classname="c" name="t"/></testsuite>`,
		`<testsuite><testcase name="a" name="b"/></testsuite>`,
		// Content after the root is read but never parsed.
		`<testsuite name="s"><testcase name="t"/></testsuite><<garbage &e; ` + "\x01",
		`<testsuite name="s"><testcase name="t"/></testsuite><testsuite name="second"><testcase name="u"><failure/></testcase></testsuite>`,
		// Character references in names, legal and not.
		`<testsuite name="&#65;&#x42;"><testcase classname="&lt;c&gt;" name="&amp;t&quot;"/></testsuite>`,
		`<testsuite><testcase classname="c" name="a&#27;"/><testcase classname="c" name="a&#x1b;"/></testsuite>`,
		"<testsuite><testcase classname=\"c\" name=\"a�\"/></testsuite>",
		"<testsuite><testcase classname=\"c\" name=\"a�\"/></testsuite>\x01",
		"<testsuite><testcase classname=\"c\" name=\"a�\"/><testcase classname=\"c\" name=\"b\"><system-out>&#27;</system-out></testcase></testsuite>",
		"<testsuite name=\"s\"><system-out>\x1b[0m&#0;&#xFFFE;&#99999999999999999999;\xed\xa0\x80\xff</system-out><testcase name=\"t\"><failure message=\"&#x1B;[31m\">&#27;</failure></testcase></testsuite>",
		// Malformed after a bound was exceeded: still a parse refusal.
		`<testsuite name="` + strings.Repeat("x", MaxNameBytes+1) + `"><testcase>`,
		`<html><testsuite/></html>`,
	}
}

type parseOutcome struct {
	tests   map[string]string
	reason  string
	failing []string
}

func outcome(parse func(failing func(classname, name string)) (map[string]string, error)) parseOutcome {
	var o parseOutcome
	tests, err := parse(func(classname, name string) { o.failing = append(o.failing, classname+"\x00"+name) })
	o.tests, o.reason = tests, RefusalReason(err)
	if err != nil && o.reason == "" {
		o.reason = "unnamed: " + err.Error()
	}
	sort.Strings(o.failing)
	return o
}

// compareParsers fails unless the streaming parser accepts exactly what the
// former parser accepted, with the same identities, statuses and failing
// cases, and refuses what it refused. With sameReason, a refusal must also
// name the same reason.
func compareParsers(t *testing.T, report string, sameReason bool) {
	t.Helper()
	compareParsersChunk(t, report, sameReason, neutralizeChunk)
}

// compareParsersChunk is compareParsers that reads the report in chunks of
// chunk bytes.
func compareParsersChunk(t *testing.T, report string, sameReason bool, chunk int) {
	t.Helper()
	want := outcome(func(f func(string, string)) (map[string]string, error) { return parseJUnitReference([]byte(report), f) })
	got := outcome(func(f func(string, string)) (map[string]string, error) {
		return parseJUnitChunk(strings.NewReader(report), chunk, f)
	})
	if want.reason == "" && got.reason == RunnerFailureReportTooDeep && elementDepth(report) > MaxElementDepth {
		return // an intended difference
	}
	if want.reason == "" && got.reason == RunnerFailureReportTagTooLarge {
		return // the other intended difference: the tag bound is new (issue 963)
	}
	switch {
	case want.reason == "" && got.reason != "":
		t.Fatalf("%q: refused with %s, accepted before", report, got.reason)
	case want.reason != "" && got.reason == "":
		t.Fatalf("%q: accepted, refused before with %s", report, want.reason)
	case sameReason && want.reason != got.reason:
		t.Fatalf("%q: reason %s, was %s", report, got.reason, want.reason)
	case want.reason == "" && fmt.Sprint(want.tests) != fmt.Sprint(got.tests):
		t.Fatalf("%q: tests %v, were %v", report, got.tests, want.tests)
	case want.reason == "" && fmt.Sprint(want.failing) != fmt.Sprint(got.failing):
		t.Fatalf("%q: failing %q, were %q", report, got.failing, want.failing)
	}
}

// elementDepth is the deepest element nesting the decoder reads in report.
func elementDepth(report string) int {
	d := xml.NewDecoder(strings.NewReader(report))
	depth, deepest := 0, 0
	for {
		token, err := d.Token()
		if err != nil {
			return deepest
		}
		switch token.(type) {
		case xml.StartElement:
			depth++
			deepest = max(deepest, depth)
		case xml.EndElement:
			depth--
		}
	}
}

// Issue 961: the streaming parser gives the former whole-document parser's
// results on every fixture, accepted or refused, with the same reason.
func TestStreamingParserMatchesTheFormerParser(t *testing.T) {
	accepted := 0
	for _, report := range junitFixtures() {
		compareParsers(t, report, true)
		if _, err := parseJUnitReference([]byte(report), nil); err == nil {
			accepted++
		}
	}
	if accepted < 15 {
		t.Fatal("too few accepted fixtures", accepted)
	}
}

// Random edits of the fixtures, mostly malformed, never make the parsers
// disagree on acceptance or on an accepted report's results.
func TestStreamingParserMatchesTheFormerParserOnEditedReports(t *testing.T) {
	fixtures := junitFixtures()
	pieces := []string{"<", ">", "/", "&", "#", "x", "1", "b", ";", "&#27;", "&#x1b;", "&#65;", "\x1b", "\xff", "\xed\xa0\x80", "�", `"`, " ", "=",
		"<testcase name=\"n\">", "</testcase>", "<testsuite name=\"s\">", "</testsuite>", "<failure/>", "<skipped/>", "<error>", "</error>", "<![CDATA[", "]]>", "<!--", "-->"}
	random := rand.New(rand.NewSource(961))
	for i := 0; i < 20000; i++ {
		report := []byte(fixtures[random.Intn(len(fixtures))])
		if len(report) > 4096 {
			continue
		}
		for edits := 1 + random.Intn(3); edits > 0; edits-- {
			at := random.Intn(len(report) + 1)
			switch random.Intn(3) {
			case 0: // insert
				report = append(report[:at:at], append([]byte(pieces[random.Intn(len(pieces))]), report[at:]...)...)
			case 1: // delete
				end := min(len(report), at+1+random.Intn(8))
				report = append(report[:at:at], report[end:]...)
			default: // duplicate a span
				end := min(len(report), at+random.Intn(64))
				report = append(report[:end:end], append(append([]byte{}, report[at:end]...), report[end:]...)...)
			}
		}
		compareParsers(t, string(report), false)
	}
}

func FuzzStreamingParserMatchesTheFormerParser(f *testing.F) {
	for _, report := range junitFixtures() {
		if len(report) <= 4096 {
			for _, chunk := range []uint{1, 3, 17, uint(neutralizeChunk)} {
				f.Add(report, chunk)
			}
		}
	}
	// The chunk size is fuzzed too (issue 963), so chunk boundaries inside
	// tags, comments and character references all get exercised.
	f.Fuzz(func(t *testing.T, report string, chunk uint) {
		compareParsersChunk(t, report, false, 1+int(chunk%neutralizeChunk))
	})
}

// The streaming neutralization equals neutralizeIllegal of the whole input
// for every chunk size, so references and UTF-8 sequences split across
// chunks are replaced, or kept, exactly as before.
func TestNeutralizingReaderMatchesWholeInputNeutralization(t *testing.T) {
	alphabet := []string{"&", "#", "x", "X", "0", "1", "2", "7", "b", "F", ";", "a", "<", "\x1b", "\xe2", "\x82", "\xac", "\xed", "\xa0", "\xf0", "\x9f", "\xff", "�", "&#27;", "&#x1b;", "&#65;", "&#x10FFFF;", "&#0000000027;"}
	random := rand.New(rand.NewSource(9610))
	inputs := []string{"", "&", "&#", "&#x", "&#27", "&#27;", "a&#x1B;b", "\xe2\x82", "\xe2\x82\xac",
		// The longest reference still kept verbatim.
		"&#" + strings.Repeat("0", maxOpenReference-4) + "27;", "&#x" + strings.Repeat("0", maxOpenReference-5) + "41;b", "&#" + strings.Repeat("9", maxOpenReference-2)}
	for i := 0; i < 3000; i++ {
		var b strings.Builder
		for n := random.Intn(40); n > 0; n-- {
			b.WriteString(alphabet[random.Intn(len(alphabet))])
		}
		inputs = append(inputs, b.String())
	}
	for _, input := range inputs {
		want, wantReplaced := neutralizeIllegal([]byte(input))
		for _, chunk := range []int{1, 2, 3, 4, 5, 7, 11, neutralizeChunk} {
			for _, source := range []io.Reader{strings.NewReader(input), iotest.OneByteReader(strings.NewReader(input)), iotest.HalfReader(strings.NewReader(input))} {
				n := &neutralizingReader{src: source, chunk: chunk}
				got, err := io.ReadAll(iotest.OneByteReader(n))
				if err != nil || !bytes.Equal(got, want) || n.replaced != wantReplaced {
					t.Fatalf("%q in chunks of %d: %q (%v), want %q (%v), %v", input, chunk, got, n.replaced, want, wantReplaced, err)
				}
			}
		}
	}
	// A read error ends the stream even when it comes with the last data.
	for _, failure := range []error{errors.New("boom"), io.ErrUnexpectedEOF} {
		for _, chunk := range []int{4, neutralizeChunk} {
			n := &neutralizingReader{src: &dataThenError{data: []byte("<testsuite/>"), err: failure}, chunk: chunk}
			if _, err := io.ReadAll(n); err != failure {
				t.Fatal("read error not passed on", chunk, err)
			}
		}
		if _, err := ParseJUnit(&dataThenError{data: []byte("<testsuite/>"), err: failure}); RefusalReason(err) != RunnerFailureReportUnreadable {
			t.Fatal("a report read with an error was accepted", failure, err)
		}
	}
}

// dataThenError returns all its data and err from the same Read.
type dataThenError struct {
	data []byte
	err  error
}

func (d *dataThenError) Read(p []byte) (int, error) {
	n := copy(p, d.data)
	if d.data = d.data[n:]; len(d.data) == 0 {
		return n, d.err
	}
	return n, nil
}

// A numeric reference longer than maxOpenReference (leading zeros, or digits
// past the largest character) is consumed in constant memory and written in
// a short form that parses exactly like the original, wherever it is: in a
// name, in text, in CDATA or a comment; legal, illegal or unterminated.
func TestLongReferencesParseAsBeforeInBoundedMemory(t *testing.T) {
	long := func(prefix, digits, end string) string {
		return prefix + strings.Repeat("0", 3*neutralizeChunk) + digits + end
	}
	references := []string{
		long("&#", "65", ";"), long("&#x", "41", ";"), long("&#", "27", ";"), long("&#x", "1b", ";"),
		long("&#", "0", ";"), long("&#", "99999999", ";"), long("&#", "65", "x"), long("&#x", "4", "<"),
		long("&#", "6", ""), "&#" + strings.Repeat("9", 2*neutralizeChunk) + ";", long("&#", "65", "&#27;"),
		long("&#", "65", ";") + long("&#x", "1b", ";"),
	}
	for _, reference := range references {
		want, wantReplaced := neutralizeIllegal([]byte(reference))
		for _, chunk := range []int{1, 7, neutralizeChunk} {
			n := &neutralizingReader{src: strings.NewReader(reference), chunk: chunk}
			got, err := io.ReadAll(n)
			if err != nil || n.replaced != wantReplaced || len(got) > 64 || len(n.pending) > chunk+maxOpenReference {
				t.Fatalf("%.40q in chunks of %d: %q (%v), want replaced %v", reference, chunk, got, err, wantReplaced)
			}
			if len(want) <= 64 && !bytes.Equal(got, want) {
				t.Fatalf("%.40q in chunks of %d: %q, want %q", reference, chunk, got, want)
			}
		}
		for _, report := range []string{
			`<testsuite name="s"><testcase classname="c" name="t` + reference + `"/></testsuite>`,
			`<testsuite name="s"><testcase classname="c" name="t"><system-out>` + reference + `</system-out><failure/></testcase></testsuite>`,
			`<testsuite name="s"><testcase classname="c" name="t"><system-out><![CDATA[` + reference + `]]></system-out></testcase></testsuite>`,
			`<testsuite name="s"><!--` + reference + `--><testcase classname="c" name="t"/></testsuite>`,
			`<testsuite name="s"><testcase classname="c" name="t"/></testsuite>` + reference,
		} {
			compareParsers(t, report, true)
		}
	}
}

// Elements nested past MaxElementDepth, even inside elements the verdict
// ignores, are refused at once, so the decoder's stack stays bounded.
func TestElementsNestedPastTheBoundAreRefused(t *testing.T) {
	nested := func(depth int, closed bool) string {
		report := `<testsuite name="s"><testcase classname="c" name="t"/><properties>` + strings.Repeat("<p>", depth-2)
		if closed {
			report += strings.Repeat("</p>", depth-2) + `</properties></testsuite>`
		}
		return report
	}
	if got, err := ParseJUnit(strings.NewReader(nested(MaxElementDepth, true))); err != nil || len(got) != 1 {
		t.Fatal("nesting at the bound", got, err)
	}
	compareParsers(t, nested(MaxElementDepth, true), true)
	for _, closed := range []bool{true, false} {
		if _, err := ParseJUnit(strings.NewReader(nested(MaxElementDepth+1, closed))); RefusalReason(err) != RunnerFailureReportTooDeep {
			t.Fatal("nesting past the bound", closed, err)
		}
	}
	// Millions of open elements cost no more than the bound.
	deep := io.MultiReader(strings.NewReader(nested(MaxElementDepth, false)), io.LimitReader(repeated("<p>"), 30<<20))
	if _, err := ParseJUnit(deep); RefusalReason(err) != RunnerFailureReportTooDeep {
		t.Fatal("deep stream", err)
	}
}

// repeating is an endless repetition of its text.
type repeating struct {
	text string
	at   int
}

func repeated(text string) io.Reader { return &repeating{text: text} }

func (r *repeating) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = r.text[r.at]
		r.at = (r.at + 1) % len(r.text)
	}
	return len(p), nil
}

// A reference, legal or not, split across the parser's own chunk boundary
// reads as if it were whole: in a name, and in captured output.
func TestReferencesSplitAcrossChunksParseAsWhole(t *testing.T) {
	head := `<testsuite name="s"><testcase classname="c" name="t"><system-out>`
	for split := 1; split < len("&#x1b;"); split++ {
		pad := strings.Repeat("p", neutralizeChunk-len(head)-split)
		escaped := head + pad + `&#x1b;</system-out><failure/></testcase></testsuite>`
		tests, err := ParseJUnit(strings.NewReader(escaped))
		if err != nil || len(tests) != 1 {
			t.Fatal("split reference in output", split, tests, err)
		}
		for _, status := range tests {
			if status != Fail {
				t.Fatal("status", status)
			}
		}
		compareParsers(t, escaped, true)
	}
	for split := 1; split < len("&#65;"); split++ {
		head, tail := `<testsuite name="s"><system-out>`+strings.Repeat("p", neutralizeChunk)+`</system-out><!--`, `--><testcase classname="c" name="`
		pad := strings.Repeat("q", 2*neutralizeChunk-split-len(head)-len(tail))
		legal := head + pad + tail + `&#65;"/></testsuite>`
		if at := strings.Index(legal, "&#"); at != 2*neutralizeChunk-split {
			t.Fatal("reference at", at, "not split", split)
		}
		compareParsers(t, legal, true)
		illegal := strings.Replace(legal, "&#65;", "&#27;", 1)
		if _, err := ParseJUnit(strings.NewReader(illegal)); RefusalReason(err) != RunnerFailureReportNameIllegal {
			t.Fatal("split illegal reference in a name", split, err)
		}
		plain := strings.Replace(legal, "&#65;", "A", 1)
		a, errA := ParseJUnit(strings.NewReader(legal))
		b, errB := ParseJUnit(strings.NewReader(plain))
		if errA != nil || errB != nil || len(a) != 1 || fmt.Sprint(a) != fmt.Sprint(b) {
			t.Fatal("split legal reference in a name", split, a, b, errA, errB)
		}
	}
}

// surefireReport writes a Surefire-style report of at least size bytes:
// cases that pass, fail with a whole HTML page and a stack trace, error, or
// are skipped, each with Quarkus-like logs (ANSI escapes included) in
// system-out and system-err.
func surefireReport(t *testing.T, size int) (path string, cases map[string]int) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "TEST-org.acme.GreetingResourceTest.xml")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	page := "&lt;html&gt;&lt;body&gt;" + strings.Repeat("&lt;div class=&quot;row&quot;&gt;greeting &amp; more&lt;/div&gt;\n", 400) + "&lt;/body&gt;&lt;/html&gt;"
	logs := strings.Repeat("2026-12-03 10:00:00,000 &#27;[32mINFO&#27;[0m [io.quarkus] (main) started in 1.234s. Listening on: http://localhost:8081 \x1b[0m\n", 120)
	trace := strings.Repeat("\tat org.acme.GreetingResourceTest.testHello(GreetingResourceTest.java:21)\n", 60)
	cases = map[string]int{}
	written := 0
	write := func(s string) {
		n, err := io.WriteString(f, s)
		if err != nil {
			t.Fatal(err)
		}
		written += n
	}
	write(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<testsuite xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" name="org.acme.GreetingResourceTest" time="12.3" tests="0" errors="0" skipped="0" failures="0">` + "\n<properties>" + strings.Repeat(`<property name="java.class.path" value="/workspace/target/classes:/root/.m2/repository/io/quarkus/quarkus-core.jar"/>`, 50) + "</properties>\n")
	for i := 0; written < size; i++ {
		name := fmt.Sprintf("testHello%d", i)
		write(`<testcase name="` + name + `" classname="org.acme.GreetingResourceTest" time="0.5">`)
		switch i % 4 {
		case 0:
			cases[Pass]++
		case 1:
			write(`<failure message="expected: &lt;Hello&gt; but was: ` + page + `" type="org.opentest4j.AssertionFailedError">` + page + "\n" + trace + `</failure>`)
			cases[Fail]++
		case 2:
			write(`<error message="boom" type="java.lang.IllegalStateException"><![CDATA[` + trace + `]]></error>`)
			cases[Fail]++
		case 3:
			write(`<skipped message="disabled"/>`)
			cases[Skip]++
		}
		write("<system-out>" + logs + "</system-out><system-err>" + logs + "</system-err></testcase>\n")
	}
	write("<system-out>" + logs + "</system-out></testsuite>\n")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path, cases
}

// heapSampler reads through r and, after every read, collects garbage and
// records the largest live heap seen. Sample is called once more after the
// parse, so a peak in the last bytes read is not missed (issue 963).
type heapSampler struct {
	r    io.Reader
	peak uint64
}

func (h *heapSampler) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	h.sample()
	return n, err
}

// sample collects garbage and records the live heap.
func (h *heapSampler) sample() {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	h.peak = max(h.peak, stats.HeapAlloc)
}

// Issue 961: a verbose 10 MiB report, over the former 4 MiB bound, parses
// with the right statuses, and the parser's live heap stays far below the
// report's size (the former parser held the report at least twice).
func TestAVerboseTenMiBReportParsesInBoundedMemory(t *testing.T) {
	path, cases := surefireReport(t, 10*1024*1024)
	info, err := os.Stat(path)
	if err != nil || info.Size() < 10*1024*1024 || cases[Pass]+cases[Fail]+cases[Skip] > MaxTests {
		t.Fatal("fixture", info, err, cases)
	}
	var failing int
	tests, err := readReport(filepath.Dir(path), filepath.Base(path), func(string, string) { failing++ })
	if err != nil {
		t.Fatal(err)
	}
	statuses := map[string]int{}
	for _, status := range tests {
		statuses[status]++
	}
	if fmt.Sprint(statuses) != fmt.Sprint(cases) || failing != cases[Fail] {
		t.Fatal("statuses", statuses, "want", cases, "failing", failing)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	runtime.GC()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	sampler := &heapSampler{r: f}
	again, err := ParseJUnit(sampler)
	sampler.sample()
	if err != nil || fmt.Sprint(again) != fmt.Sprint(tests) {
		t.Fatal("second parse", err)
	}
	growth := int64(sampler.peak) - int64(baseline.HeapAlloc)
	t.Logf("%d-byte report, %d cases: live heap grew by at most %d bytes", info.Size(), len(tests), growth)
	if growth > 4<<20 {
		t.Fatal("live heap grew by", growth, "for a report of", info.Size())
	}
}

// One 10 MiB system-out, written as a single text run, parses with the
// right status. The decoder holds that one token, so memory grows with the
// longest token, about twice its size at most, not with the report.
func TestASingleTenMiBOutputParsesWithTokenSizedMemory(t *testing.T) {
	const run = 10 << 20
	line := "2026-12-03 10:00:00,000 &#27;[32mINFO&#27;[0m [io.quarkus] (main) a line of captured output\n"
	head := `<testsuite name="org.acme.GreetingResourceTest"><testcase classname="org.acme.GreetingResourceTest" name="testHello"><failure message="m"/><system-out>`
	report := func() io.Reader {
		return io.MultiReader(strings.NewReader(head), io.LimitReader(repeated(line), run), strings.NewReader(`</system-out></testcase></testsuite>`))
	}
	runtime.GC()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	sampler := &heapSampler{r: report()}
	tests, err := ParseJUnit(sampler)
	sampler.sample()
	if err != nil || len(tests) != 1 {
		t.Fatal(tests, err)
	}
	for _, status := range tests {
		if status != Fail {
			t.Fatal("status", status)
		}
	}
	growth := int64(sampler.peak) - int64(baseline.HeapAlloc)
	t.Logf("%d-byte text run: live heap grew by at most %d bytes", run, growth)
	if growth > 3*run {
		t.Fatal("live heap grew by", growth, "for a text run of", run)
	}
}

// attributeSpam writes an endless stream of distinct attributes, built from
// format (which must hold one or two %d verbs), so the decoder keeps
// materializing them and would keep allocating for the whole stream without
// the tag bound.
type attributeSpam struct {
	format string
	n      int
	buf    []byte
}

func (a *attributeSpam) Read(p []byte) (int, error) {
	for i := range p {
		if len(a.buf) == 0 {
			a.buf = []byte(fmt.Sprintf(a.format, a.n, a.n))
			a.n++
		}
		p[i] = a.buf[0]
		a.buf = a.buf[1:]
	}
	return len(p), nil
}

// Issue 963: a tag with very many attributes, or xmlns:pN namespace
// declarations, made the decoder allocate about sixteen times the 64 MiB
// stream bound. More than MaxTagBytes inside one tag, outside its attribute
// quotes, is now refused as report-tag-too-large, whatever the chunk size,
// and the live heap stays bounded by the tag bound, not the stream bound.
func TestAnAttributeDenseTagIsRefusedInBoundedMemory(t *testing.T) {
	for _, format := range []string{`a%dx%d="" `, `xmlns:p%d="urn:ns:%d" `} {
		report := func() io.Reader {
			return io.MultiReader(strings.NewReader(`<testsuite name="s" `), &attributeSpam{format: format})
		}
		for _, chunk := range []int{1, 7, neutralizeChunk} {
			if _, err := parseJUnitChunk(report(), chunk, nil); RefusalReason(err) != RunnerFailureReportTagTooLarge {
				t.Fatal(format, "in chunks of", chunk, ":", err)
			}
		}
		runtime.GC()
		var baseline runtime.MemStats
		runtime.ReadMemStats(&baseline)
		sampler := &heapSampler{r: report()}
		if _, err := ParseJUnit(sampler); RefusalReason(err) != RunnerFailureReportTagTooLarge {
			t.Fatal(format, err)
		}
		sampler.sample()
		growth := int64(sampler.peak) - int64(baseline.HeapAlloc)
		t.Logf("%q: live heap grew by at most %d bytes before the tag bound refused", format, growth)
		if growth > MaxReportStreamBytes {
			t.Fatal("live heap grew by", growth, "before the tag bound refused")
		}
	}
}

// A tag just under the bound parses exactly as before.
func TestATagUnderTheBoundParses(t *testing.T) {
	var tag strings.Builder
	tag.WriteString(`<testsuite name="s" `)
	for i := 0; tag.Len() <= MaxTagBytes/2; i++ {
		fmt.Fprintf(&tag, "a%d=\"\" ", i)
	}
	tag.WriteString(`><testcase classname="c" name="t"/></testsuite>`)
	for _, chunk := range []int{1, 7, neutralizeChunk} {
		got, err := parseJUnitChunk(strings.NewReader(tag.String()), chunk, nil)
		if err != nil || len(got) != 1 {
			t.Fatal("in chunks of", chunk, ":", got, err)
		}
	}
	compareParsers(t, tag.String(), true)
}

// A '<' and a long run of text inside a comment, a CDATA section or a
// processing instruction never counts against the tag bound, because the
// decoder builds no attributes there either. Attribute values, large failure
// messages included, do not count either.
func TestTheTagBoundSkipsMarkupWithoutAttributes(t *testing.T) {
	run := "<" + strings.Repeat("x", MaxTagBytes) + `"` + strings.Repeat("y", MaxTagBytes) + `'='`
	for _, report := range []string{
		`<testsuite name="s"><!-- ` + run + ` --><testcase classname="c" name="t"/></testsuite>`,
		`<testsuite name="s"><testcase classname="c" name="t"><system-out><![CDATA[` + run + `]]></system-out></testcase></testsuite>`,
		`<testsuite name="s"><testcase classname="c" name="t"><?pi ` + run + `?></testcase></testsuite>`,
		// A large attribute value is payload, not structure.
		`<testsuite name="s"><testcase classname="c" name="t"><failure message="` + strings.Repeat("m", MaxTagBytes) + `"/></testcase></testsuite>`,
	} {
		for _, chunk := range []int{1, 7, neutralizeChunk} {
			got, err := parseJUnitChunk(strings.NewReader(report), chunk, nil)
			if err != nil || len(got) != 1 {
				t.Fatalf("%.40q in chunks of %d: %v", report, chunk, err)
			}
		}
		compareParsers(t, report, true)
	}
}

// Issue 963: namespace declarations stay bound until their element closes,
// so nested tags, each under MaxTagBytes, could still bind millions of
// prefixes (about seven times the stream bound in live heap). More than
// MaxOpenNamespaces declarations on the open elements together are refused
// as report-tag-too-large, while declarations that close again do not add
// up.
func TestNestedNamespaceDeclarationsAreBounded(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<testsuites>`)
	for d, n := 0, 0; d < 8; d++ {
		b.WriteString(`<testsuite name="s" `)
		for start := b.Len(); b.Len()-start < MaxTagBytes-64; n++ {
			fmt.Fprintf(&b, `xmlns:p%d="u" `, n)
		}
		b.WriteString(`>`)
	}
	report := b.String()
	runtime.GC()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	sampler := &heapSampler{r: strings.NewReader(report)}
	if _, err := ParseJUnit(sampler); RefusalReason(err) != RunnerFailureReportTagTooLarge {
		t.Fatal(err)
	}
	sampler.sample()
	if growth := int64(sampler.peak) - int64(baseline.HeapAlloc); growth > int64(len(report)) {
		t.Fatal("live heap grew by", growth, "for a report of", len(report))
	}
	// Declarations that close again do not add up: three per case, more
	// than MaxOpenNamespaces over the report, parses exactly as before.
	var honest strings.Builder
	honest.WriteString(`<testsuite name="s" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance">`)
	for i := 0; i < MaxTests; i++ {
		fmt.Fprintf(&honest, `<testcase xmlns:x="urn:x" xmlns:y="urn:y" xmlns="urn:z" classname="c" name="t%d"/>`, i)
	}
	honest.WriteString(`</testsuite>`)
	if 3*MaxTests <= MaxOpenNamespaces {
		t.Fatal("the honest report does not exceed the bound over its cases")
	}
	if got, err := ParseJUnit(strings.NewReader(honest.String())); err != nil || len(got) != MaxTests {
		t.Fatal(len(got), err)
	}
	compareParsers(t, honest.String(), true)
}
