package steptrace

import (
	"fmt"
	"strings"
	"testing"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/flowevent"
)

// auditLog is an SCC audit log in its recorded shape (src/core/agent/audit.ts):
// model calls, tool calls with argument digests, results with sizes, a failed
// edit whose error text names a path, a refused call without a tool_call, and
// a CI tool. Paths, arguments and error text appear only where SCC writes
// them, so the test can check none reaches the trace.
const auditLog = `{"ts":"2026-12-03T00:00:00Z","type":"llm_request","iteration":1,"model":"m","messages":3,"est_tokens":900}
{"ts":"2026-12-03T00:00:01Z","type":"llm_response","iteration":1,"model":"m","duration_ms":10,"status":"ok","content_bytes":0,"tool_calls":2,"est_tokens":30}
{"ts":"2026-12-03T00:00:01Z","type":"tool_call","iteration":1,"name":"read_file","args_digest":{"sha256":"abcdefabcdef","bytes":40}}
{"ts":"2026-12-03T00:00:01Z","type":"tool_call","iteration":1,"name":"search_text","args_digest":{"sha256":"abcdefabcdef","bytes":2000}}
{"ts":"2026-12-03T00:00:01Z","type":"tool_result","iteration":1,"name":"search_text","success":true,"duration_ms":3,"result_bytes":20000}
{"ts":"2026-12-03T00:00:01Z","type":"tool_result","iteration":1,"name":"read_file","success":true,"duration_ms":3,"result_bytes":300000}
{"ts":"2026-12-03T00:00:02Z","type":"tool_call","iteration":2,"name":"edit_file","args_digest":{"sha256":"abcdefabcdef","bytes":700}}
{"ts":"2026-12-03T00:00:02Z","type":"tool_result","iteration":2,"name":"edit_file","success":false,"duration_ms":1,"error":"old_string not found in src/main/java/Secret.java"}
{"ts":"2026-12-03T00:00:03Z","type":"tool_result","name":"write_file","success":false,"phase":"args_parse","error":"Invalid tool arguments JSON for write_file: {\"path\":\"src/x"}
{"ts":"2026-12-03T00:00:04Z","type":"tool_call","iteration":3,"name":"edit_file","args_digest":{"sha256":"abcdefabcdef","bytes":900}}
{"ts":"2026-12-03T00:00:04Z","type":"tool_result","iteration":3,"name":"edit_file","success":true,"duration_ms":1,"result_bytes":60}
{"ts":"2026-12-03T00:00:05Z","type":"tool_call","iteration":4,"name":"mcp__ai-sdlc__build_test","args_digest":{"sha256":"abcdefabcdef","bytes":20}}
{"ts":"2026-12-03T00:00:09Z","type":"tool_result","iteration":4,"name":"mcp__ai-sdlc__build_test","success":true,"duration_ms":4000,"result_bytes":1500}
not json
{"ts":"2026-12-03T00:00:10Z","type":"tool_call","iteration":5,"name":"git","args_digest":{"sha256":"abcdefabcdef","bytes":10}}
{"ts":"2026-12-03T00:00:10Z","type":"tool_result","iteration":5,"name":"git","success":true,"duration_ms":1,"result_bytes":0}
`

func TestParseRecordsEnumeratedStepsOnly(t *testing.T) {
	trace, err := Parse(strings.NewReader(auditLog))
	if err != nil {
		t.Fatal(err)
	}
	want := []Step{
		{ClassSearch, true, 2, 3},
		{ClassRead, true, 1, 4},
		{ClassEdit, false, 1, 0},
		{ClassEdit, false, 0, 0},
		{ClassEdit, true, 1, 1},
		{ClassCI, true, 1, 2},
		{ClassOther, true, 1, 0},
	}
	if trace.Total != len(want) || fmt.Sprint(trace.Steps) != fmt.Sprint(want) {
		t.Fatalf("steps %d %v", trace.Total, trace.Steps)
	}
	encoded, err := trace.Encode()
	if err != nil || encoded != "7:sk23rk14ef10ef00ek11bk12ok10" {
		t.Fatal("encoding", encoded, err)
	}
	for _, leaked := range []string{"Secret", "src", "java", "path", "abcdef", "old_string"} {
		if strings.Contains(encoded, leaked) {
			t.Fatal("trace carries content", leaked)
		}
	}
	changed := 0
	for _, s := range trace.Steps {
		if s.Changed() {
			changed++
		}
	}
	if changed != 1 {
		t.Fatal("workspace changes", changed)
	}
}

func TestParseIsBounded(t *testing.T) {
	var b strings.Builder
	for i := range MaxSteps + 12 {
		fmt.Fprintf(&b, `{"type":"tool_call","iteration":%d,"name":"read_file","args_digest":{"bytes":10}}`+"\n", i)
		fmt.Fprintf(&b, `{"type":"tool_result","iteration":%d,"name":"read_file","success":true,"result_bytes":10}`+"\n", i)
	}
	// An oversized line is skipped, and the next line still counts.
	b.WriteString(`{"type":"tool_result","name":"read_file","success":true,"pad":"` + strings.Repeat("x", MaxLineBytes) + `"}` + "\n")
	b.WriteString(`{"type":"tool_result","name":"list_dir","success":true}`)
	trace, err := Parse(strings.NewReader(b.String()))
	if err != nil || trace.Total != MaxSteps+13 || len(trace.Steps) != MaxSteps {
		t.Fatal("bounds", trace.Total, len(trace.Steps), err)
	}
	encoded, _ := trace.Encode()
	if len(encoded) > 5+4*MaxSteps {
		t.Fatal("encoding size", len(encoded))
	}
	// Calls without results never grow the pending queues beyond their bound.
	var calls strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&calls, `{"type":"tool_call","iteration":%d,"name":"read_file","args_digest":{"bytes":10}}`+"\n", i)
	}
	if trace, err = Parse(strings.NewReader(calls.String())); err != nil || trace.Total != 0 {
		t.Fatal("calls without results", trace, err)
	}
	// A log beyond MaxAuditBytes is traced from its start.
	huge := strings.Repeat(`{"type":"tool_result","name":"read_file","success":true}`+"\n", MaxAuditBytes/40)
	if trace, err = Parse(strings.NewReader(huge)); err != nil || trace.Total != MaxTotal || len(trace.Steps) != MaxSteps {
		t.Fatal("huge log", trace.Total, err)
	}
}

func TestBucketsAndClasses(t *testing.T) {
	for n, want := range map[int]uint8{-1: 0, 0: 0, 1: 1, 1023: 1, 1024: 2, 16383: 2, 16384: 3, 262143: 3, 262144: 4, 1 << 30: 4} {
		if Bucket(n) != want {
			t.Fatal("bucket", n)
		}
	}
	for name, want := range map[string]byte{"read_file": 'r', "list_dir": 'l', "search_text": 's', "code_query": 'q', "edit_file": 'e', "write_file": 'e',
		"run_shell": 'h', "mcp__ai-sdlc__build_test": 'b', "mcp__ai-sdlc__npm_lock_update": 'b', "mcp__ai-sdlc__": 'o', "mcp__other__x": 'o', "git": 'o', "memory_write": 'o'} {
		if Classify(name) != want {
			t.Fatal("class", name)
		}
	}
}

func TestEncodingRoundTripsAndRejectsEverythingElse(t *testing.T) {
	trace, _ := Parse(strings.NewReader(auditLog))
	encoded, _ := trace.Encode()
	decoded, err := Decode(encoded)
	if err != nil || fmt.Sprint(decoded) != fmt.Sprint(trace) {
		t.Fatal("round trip", err)
	}
	for _, bad := range []string{"", ":", "1:", "01:", "0:rk00", "1:rk0", "1:zk00", "1:rx00", "1:rk50", "1:rk00\n", "10000:", "1:rk00 ", "-1:"} {
		if _, err := Decode(bad); err == nil {
			t.Fatal("decoded", bad)
		}
	}
	record := Record{Trace: trace, TestFiles: 2}
	stored, err := record.Encode()
	if err != nil || stored != "7:2:sk23rk14ef10ef00ek11bk12ok10" || len(stored) > MaxRecordBytes {
		t.Fatal("record", stored, err)
	}
	if back, err := DecodeRecord(stored); err != nil || fmt.Sprint(back) != fmt.Sprint(record) {
		t.Fatal("record round trip", err)
	}
	unknown, _ := Record{Trace: trace, TestFiles: UnknownTestFiles}.Encode()
	if back, err := DecodeRecord(unknown); err != nil || back.TestFiles != UnknownTestFiles || !strings.HasPrefix(unknown, "7:-:") {
		t.Fatal("unknown test files", unknown, err)
	}
	// EncodeStored is the same stored form for a record a reader holds; for a
	// record a writer produces it is byte-identical to Encode (#1005).
	if stored, err := record.EncodeStored(); err != nil || stored != "7:2:sk23rk14ef10ef00ek11bk12ok10" || len(stored) > MaxRecordBytes {
		t.Fatal("stored record", stored, err)
	}
	for _, bad := range []Record{{Trace: trace, TestFiles: 65}, {Trace: trace, TestFiles: -2}, {Trace: Trace{Total: 60, Steps: make([]Step, 47)}, TestFiles: 0}, {Trace: Trace{Total: 0, Steps: []Step{{ClassRead, true, 0, 0}}}}} {
		if _, err := bad.Encode(); err == nil {
			t.Fatal("encoded", bad)
		}
		if _, err := bad.EncodeStored(); err == nil {
			t.Fatal("stored", bad)
		}
	}
	for _, bad := range []string{"7:sk23", "1:65:rk00", "1:x:rk00", "0:0:rk00", "1:01:rk00"} {
		if _, err := DecodeRecord(bad); err == nil {
			t.Fatal("decoded record", bad)
		}
	}
	full := Record{Trace: Trace{Total: MaxTotal}, TestFiles: MaxTestFiles}
	for range MaxSteps {
		full.Steps = append(full.Steps, Step{ClassShell, false, 4, 4})
	}
	if stored, err := full.Encode(); err != nil || len(stored) != MaxRecordBytes {
		t.Fatal("largest record", len(stored), err)
	}
	// The step bound is the 64-call cap (#1003): a trace or record lists at
	// most 64 steps, and one more is refused on decode.
	if MaxSteps != 64 || MaxRecordBytes != 264 {
		t.Fatal("step bound", MaxSteps, MaxRecordBytes)
	}
	steps := strings.Repeat("rk00", MaxSteps)
	if _, err := Decode("64:" + steps); err != nil {
		t.Fatal("64-step trace refused", err)
	}
	if _, err := DecodeRecord("64:0:" + steps); err != nil {
		t.Fatal("64-step record refused", err)
	}
	if _, err := Decode("65:" + steps + "rk00"); err == nil {
		t.Fatal("65-step trace accepted")
	}
	if _, err := DecodeRecord("65:0:" + steps + "rk00"); err == nil {
		t.Fatal("65-step record accepted")
	}
	// Upgrade: a record stored (or a trace written by the previous transfer
	// helper) before #1003 keeps only its first 48 steps of a longer run, and
	// stays readable; writers never produce that cut again.
	legacy := strings.Repeat("rk00", LegacyMaxSteps)
	if back, err := DecodeRecord("60:2:" + legacy); err != nil || back.Total != 60 || len(back.Steps) != LegacyMaxSteps {
		t.Fatal("48-step historical record refused", err)
	} else if line := back.Counts().Summary(); !strings.HasSuffix(line, "(first 48 traced)") {
		t.Fatal("historical summary", line)
	} else if parsed, ok := ParseAttribute(back.Counts().Attribute()); !ok || parsed.Traced() != LegacyMaxSteps {
		t.Fatal("historical attribute refused", back.Counts().Attribute())
	} else if _, err := back.Encode(); err == nil {
		t.Fatal("encoded a 48-step cut of a 60-step trace")
	} else if stored, err := back.EncodeStored(); err != nil || stored != "60:2:"+legacy {
		// A decoded legacy record is stored verbatim (#1005): the same wire
		// grammar DecodeRecord and the database check admit.
		t.Fatal("legacy record not stored verbatim", stored, err)
	} else if again, err := DecodeRecord(stored); err != nil || fmt.Sprint(again) != fmt.Sprint(back) {
		t.Fatal("stored legacy record round trip", err)
	}
	if back, err := Decode("9999:" + legacy); err != nil || len(back.Steps) != LegacyMaxSteps {
		t.Fatal("48-step historical trace refused", err)
	}
	// Only the exact historical cut: a run of at most 48 steps lists them all,
	// and no other short cut is read.
	for _, bad := range []string{"48:0:" + strings.Repeat("rk00", 47), "60:0:" + strings.Repeat("rk00", 47), "60:0:" + strings.Repeat("rk00", 49)} {
		if _, err := DecodeRecord(bad); err == nil {
			t.Fatal("decoded record", len(bad))
		}
	}
}

// The attribute is a valid flow event value, round-trips, and its summary
// reads like the issue's example.
func TestAttributeAndSummary(t *testing.T) {
	r := Record{Trace: Trace{Total: 35}, TestFiles: 0}
	add := func(n int, class byte, ok bool) {
		for range n {
			r.Steps = append(r.Steps, Step{Class: class, OK: ok})
		}
	}
	add(21, ClassRead, true)
	add(1, ClassRead, false)
	add(6, ClassSearch, true)
	add(4, ClassEdit, true)
	add(1, ClassEdit, false)
	add(2, ClassOther, true)
	counts := r.Counts()
	attribute := counts.Attribute()
	if attribute != "n35.r22.l0.s6.q0.e5t0.b0.h0.o2.x2" || !flowevent.IsValue(attribute) {
		t.Fatal("attribute", attribute)
	}
	parsed, ok := ParseAttribute(attribute)
	if !ok || parsed.Attribute() != attribute {
		t.Fatal("attribute round trip", parsed)
	}
	if line := parsed.Summary(); line != "35 steps: 22 read, 6 search, 5 edit (0 test files), 0 build_test, 2 other, 2 errors" {
		t.Fatal("summary", line)
	}
	// The widest attribute stays within the flow event value grammar.
	wide := Counts{Steps: MaxTotal, Class: map[byte]int{'r': MaxSteps}, Errors: MaxSteps, TestFiles: 64}
	if !flowevent.IsValue(wide.Attribute()) {
		t.Fatal("wide attribute", wide.Attribute())
	}
	if line := wide.Summary(); line != "9999 steps: 64 read, 0 search, 0 edit (64 test files), 0 build_test, 64 errors (first 64 traced)" {
		t.Fatal("cut summary", line)
	}
	one := Counts{Steps: 1, Class: map[byte]int{'h': 1}, Errors: 1, TestFiles: UnknownTestFiles}
	if line := one.Summary(); line != "1 step: 0 read, 0 search, 0 edit (test files unknown), 0 build_test, 1 shell, 1 error" {
		t.Fatal("singular summary", line)
	}
	if back, ok := ParseAttribute(one.Attribute()); !ok || back.TestFiles != UnknownTestFiles {
		t.Fatal("unknown test files attribute", one.Attribute())
	}
	for _, bad := range []string{"", "n1", "n1.r2.l0.s0.q0.e0t0.b0.h0.o0.x0", "n1.r1.l0.s0.q0.e0t0.b0.h0.o0.x2", "n60.r49.l0.s0.q0.e0t0.b0.h0.o0.x0",
		"n1.r1.l0.s0.q0.e0t65.b0.h0.o0.x0", "n1.r01.l0.s0.q0.e0t0.b0.h0.o0.x0", "n1.r1.l0.s0.q0.e0.b0.h0.o0.x0"} {
		if _, ok := ParseAttribute(bad); ok {
			t.Fatal("parsed", bad)
		}
	}
}

// Parse counts the traced writes SCC refused by its own policy (issue
// #1331): a path refusal ("Access denied" prefix) or a read-only phase. An
// edit that failed on its own, a failed read and a refused read are not
// refused writes, and no error text reaches the no-change form.
func TestParseCountsOnlyPolicyRefusedWrites(t *testing.T) {
	log := `{"type":"tool_result","iteration":1,"name":"edit_file","success":false,"error":"Access denied: \"../etc/passwd\" is outside the workspace."}
{"type":"tool_result","iteration":1,"name":"write_file","success":false,"error":"Access denied: \".env\" matches a deny pattern."}
{"type":"tool_result","iteration":2,"name":"write_file","success":false,"phase":"read_only_phase","error":"Tool call denied: write_file is mutating"}
{"type":"tool_result","iteration":2,"name":"edit_file","success":false,"error":"old_string not found in src/Secret.java"}
{"type":"tool_result","iteration":3,"name":"read_file","success":false,"error":"Access denied: \"../x\" is outside the workspace."}
{"type":"tool_result","iteration":3,"name":"edit_file","success":true,"error":"Access denied: ignored on success","result_bytes":3}
{"type":"tool_result","iteration":4,"name":"edit_file","success":false,"error":" Access denied: not the prefix"}
`
	trace, err := Parse(strings.NewReader(log))
	if err != nil || trace.Total != 7 || trace.Refused != 3 {
		t.Fatal("refused writes", trace, err)
	}
	encoded, err := trace.EncodeNoChange()
	if err != nil || encoded != "7:ef00ef00ef00ef00rf00ek01ef00;3" {
		t.Fatal("no-change form", encoded, err)
	}
	for _, leaked := range []string{"Access", "passwd", "env", "Secret", "denied"} {
		if strings.Contains(encoded, leaked) {
			t.Fatal("no-change form carries content", leaked)
		}
	}
	// The trace wire form leaves the count out; Decode never invents one.
	plain, err := trace.Encode()
	if err != nil || plain != "7:ef00ef00ef00ef00rf00ek01ef00" {
		t.Fatal("trace form", plain, err)
	}
	if decoded, err := Decode(plain); err != nil || decoded.Refused != 0 {
		t.Fatal("decoded refusals", decoded, err)
	}
	decoded, err := DecodeNoChange(encoded)
	if err != nil || decoded.Total != 7 || decoded.Refused != 3 || len(decoded.Steps) != 7 {
		t.Fatal("round trip", decoded, err)
	}
}

// Refusals past the traced steps are not counted, so Refused never exceeds
// the traced failed writes.
func TestParseCountsRefusalsOnlyInTracedSteps(t *testing.T) {
	var b strings.Builder
	for i := range MaxSteps {
		fmt.Fprintf(&b, `{"type":"tool_result","iteration":%d,"name":"read_file","success":true}`+"\n", i)
	}
	b.WriteString(`{"type":"tool_result","iteration":99,"name":"edit_file","success":false,"error":"Access denied: x"}` + "\n")
	trace, err := Parse(strings.NewReader(b.String()))
	if err != nil || trace.Total != MaxSteps+1 || len(trace.Steps) != MaxSteps || trace.Refused != 0 {
		t.Fatal("untraced refusal counted", trace.Total, len(trace.Steps), trace.Refused, err)
	}
	if _, err := trace.EncodeNoChange(); err != nil {
		t.Fatal(err)
	}
}

// The no-change form is exactly "<trace>;<refused>", with no more refused
// writes than failed traced writes.
func TestNoChangeFormIsBounded(t *testing.T) {
	for _, raw := range []string{"2:rk12ef00;0", "2:rk12ef00;1", "0:;0", "1:ek11;0"} {
		if _, err := DecodeNoChange(raw); err != nil {
			t.Fatal("valid no-change form refused", raw, err)
		}
	}
	for _, raw := range []string{"2:rk12ef00", "2:rk12ef00;2", "1:ek11;1", "2:rk12ef00;01", "2:rk12ef00;-1", "2:rk12ef00;1;1", "2:rk12;0", "2:rk12ef00;x", "2:rk12ef00; 1", "2:rk12ef00;100"} {
		if _, err := DecodeNoChange(raw); err == nil {
			t.Fatal("invalid no-change form accepted", raw)
		}
	}
	if _, err := (Trace{Total: 1, Steps: []Step{{Class: ClassEdit, OK: true}}, Refused: 1}).EncodeNoChange(); err == nil {
		t.Fatal("a refusal without a failed write encoded")
	}
	if _, err := (Trace{Total: 1, Steps: []Step{{Class: ClassEdit}}, Refused: -1}).EncodeNoChange(); err == nil {
		t.Fatal("a negative refusal count encoded")
	}
}
