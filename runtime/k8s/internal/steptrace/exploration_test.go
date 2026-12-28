package steptrace

import (
	"fmt"
	"strings"
	"testing"
)

// readCall is a read_file call and its result in SCC's audit shape, with
// the given argument digest and outcome.
func readCall(iteration int, digest string, ok bool) string {
	return fmt.Sprintf(`{"type":"tool_call","iteration":%d,"name":"read_file","args_digest":{"sha256":%q,"bytes":30}}
{"type":"tool_result","iteration":%d,"name":"read_file","success":%t,"result_bytes":900}
`, iteration, digest, iteration, ok)
}

// Issue #1845: a read of the same arguments as an earlier successful read
// is a repeat; only the digest is compared and nothing of it is kept.
func TestParseCountsRepeatedIdenticalReads(t *testing.T) {
	var b strings.Builder
	b.WriteString(readCall(1, "aaaaaaaaaaaa", true))
	b.WriteString(readCall(2, "bbbbbbbbbbbb", true))
	b.WriteString(readCall(3, "aaaaaaaaaaaa", true)) // repeat
	b.WriteString(readCall(4, "aaaaaaaaaaaa", true)) // repeat
	b.WriteString(readCall(5, "cccccccccccc", false))
	b.WriteString(readCall(6, "cccccccccccc", true))   // first success of c: not a repeat
	b.WriteString(readCall(7, "AAAAAAAAAAAA", true))   // not lowercase hex: no digest
	b.WriteString(readCall(8, "AAAAAAAAAAAA", true))   // never a repeat
	b.WriteString(readCall(9, "aaaaaaaaaaa", true))    // 11 characters: no digest
	b.WriteString(readCall(10, "aaaaaaaaaaaaa", true)) // 13 characters: no digest
	// The same digest on another tool is not a read.
	b.WriteString(`{"type":"tool_call","iteration":11,"name":"search_text","args_digest":{"sha256":"bbbbbbbbbbbb","bytes":30}}
{"type":"tool_result","iteration":11,"name":"search_text","success":true,"result_bytes":10}
`)
	// A result without its call has no digest.
	b.WriteString(`{"type":"tool_result","iteration":12,"name":"read_file","success":true,"result_bytes":10}
`)
	b.WriteString(readCall(13, "bbbbbbbbbbbb", true)) // repeat of 2
	trace, err := Parse(strings.NewReader(b.String()))
	if err != nil || trace.Total != 13 || trace.RepeatReads != 3 {
		t.Fatal("repeat reads", trace.Total, trace.RepeatReads, err)
	}
	encoded, err := trace.EncodeExploration()
	if err != nil || !strings.HasSuffix(encoded, "~3") {
		t.Fatal("exploration form", encoded, err)
	}
	for _, leaked := range []string{"aaaa", "bbbb", "cccc", "AAAA", "sha"} {
		if strings.Contains(encoded, leaked) {
			t.Fatal("exploration form carries a digest", leaked)
		}
	}
	// Every other form leaves the count out; their decoders never invent one.
	plain, _ := trace.Encode()
	if decoded, err := Decode(plain); err != nil || decoded.RepeatReads != 0 {
		t.Fatal("decoded repeat reads", decoded.RepeatReads, err)
	}
	noChange, _ := trace.EncodeNoChange()
	if strings.Contains(noChange, "~") {
		t.Fatal("no-change form carries the count", noChange)
	}
	decoded, err := DecodeExploration(encoded)
	if err != nil || decoded.Total != 13 || decoded.RepeatReads != 3 || len(decoded.Steps) != 13 {
		t.Fatal("round trip", decoded, err)
	}
}

// A pair queued for one iteration's calls keeps each call's own digest: the
// second result takes the second call's digest, first in first out.
func TestParsePairsDigestsFirstInFirstOut(t *testing.T) {
	log := `{"type":"tool_call","iteration":1,"name":"read_file","args_digest":{"sha256":"aaaaaaaaaaaa","bytes":30}}
{"type":"tool_call","iteration":1,"name":"read_file","args_digest":{"sha256":"bbbbbbbbbbbb","bytes":30}}
{"type":"tool_result","iteration":1,"name":"read_file","success":true,"result_bytes":10}
{"type":"tool_result","iteration":1,"name":"read_file","success":false}
` + readCall(2, "aaaaaaaaaaaa", true)
	// Only the first call (a) succeeded, so reading a again is a repeat.
	trace, err := Parse(strings.NewReader(log))
	if err != nil || trace.RepeatReads != 1 {
		t.Fatal("paired digests", trace.RepeatReads, err)
	}
}

// Repeats past the traced steps are not counted, so the count never exceeds
// the traced reads.
func TestParseCountsRepeatsOnlyInTracedSteps(t *testing.T) {
	var b strings.Builder
	for i := range MaxSteps {
		b.WriteString(readCall(i, fmt.Sprintf("%012x", i), true))
	}
	b.WriteString(readCall(99, fmt.Sprintf("%012x", 0), true))
	trace, err := Parse(strings.NewReader(b.String()))
	if err != nil || trace.Total != MaxSteps+1 || trace.RepeatReads != 0 {
		t.Fatal("untraced repeat counted", trace.Total, trace.RepeatReads, err)
	}
	if _, err := trace.EncodeExploration(); err != nil {
		t.Fatal(err)
	}
}

// The exploration form is exactly "<trace>~<repeatReads>", with no more
// repeats than traced successful reads.
func TestExplorationFormIsBounded(t *testing.T) {
	for _, raw := range []string{"2:rk12rk12~0", "2:rk12rk12~2", "0:~0", "1:ek11~0", "2:rk12rf00~1"} {
		if _, err := DecodeExploration(raw); err != nil {
			t.Fatal("valid exploration form refused", raw, err)
		}
	}
	for _, raw := range []string{"2:rk12rk12", "2:rk12rk12~3", "2:rk12rf00~2", "1:sk11~1", "2:rk12rk12~01", "2:rk12rk12~-1", "2:rk12rk12~1~1", "2:rk12~0", "2:rk12rk12~x", "2:rk12rk12~ 1", "2:rk12rk12;0", "2:rk12rk12~100"} {
		if _, err := DecodeExploration(raw); err == nil {
			t.Fatal("invalid exploration form accepted", raw)
		}
	}
	if _, err := (Trace{Total: 1, Steps: []Step{{Class: ClassRead, OK: false}}, RepeatReads: 1}).EncodeExploration(); err == nil {
		t.Fatal("a repeat without a successful read encoded")
	}
	if _, err := (Trace{Total: 1, Steps: []Step{{Class: ClassRead, OK: true}}, RepeatReads: -1}).EncodeExploration(); err == nil {
		t.Fatal("a negative repeat count encoded")
	}
	if _, err := (Trace{Total: 2, Steps: []Step{{Class: ClassRead, OK: true}}}).EncodeExploration(); err == nil {
		t.Fatal("an invalid trace encoded")
	}
}

// Exploration is a deterministic reading of the counts: no edit step, at
// least MinExplorationReads read-class steps, reads at least half the
// traced steps. The #1845 trace is one.
func TestExplorationReadsTheCounts(t *testing.T) {
	if MinExplorationReads != 12 {
		t.Fatal("bound", MinExplorationReads)
	}
	for raw, want := range map[string]bool{
		"n60.r43.l2.s5.q0.e0t0.b0.h10.o0.x0":  true,  // #1845 run 4
		"n12.r3.l3.s3.q3.e0t0.b0.h0.o0.x0":    true,  // every read class counts
		"n11.r11.l0.s0.q0.e0t0.b0.h0.o0.x0":   false, // below the read floor
		"n24.r12.l0.s0.q0.e0t0.b0.h12.o0.x0":  true,  // exactly half
		"n25.r12.l0.s0.q0.e0t0.b0.h13.o0.x0":  false, // less than half
		"n60.r43.l2.s5.q0.e1t0.b0.h9.o0.x1":   false, // an edit attempt, even failed
		"n60.r20.l0.s0.q0.e0t0.b20.h20.o0.x0": false, // mostly building and shell
		"n80.r64.l0.s0.q0.e0t-.b0.h0.o0.x0":   true,  // cut at 64 traced steps
	} {
		c, ok := ParseAttribute(raw)
		if !ok {
			t.Fatal("fixture", raw)
		}
		if got := c.Exploration(); got != want {
			t.Fatal(raw, got)
		}
	}
}
