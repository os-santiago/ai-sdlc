package modelmailbox

import (
	"encoding/json"
	"errors"
	"math/rand"
	"regexp"
	"strings"
	"testing"
	"time"
)

func testToolRequest() Envelope {
	payload := []byte(`{"tool":"build_test","target":"app","diff":""}`)
	return Envelope{Version: Version, Kind: "tool-request", Attempt: testIdentity.Attempt, PodUID: testIdentity.PodUID, Sequence: 1,
		RequestSHA256: Digest(payload), Payload: payload, ExpiresAt: time.Now().Add(time.Minute).UnixMilli()}
}

// withPayload rebinds the envelope's digest to a new request payload, so only
// the payload rule under test is broken.
func withPayload(e *Envelope, payload string) {
	e.Payload = []byte(payload)
	e.RequestSHA256 = Digest(e.Payload)
}

// Every rule an envelope read can break is named, and the name is pinned
// (issue #1842): the generator's stop says which rule refused the request.
func TestEnvelopeRefusalNamesEachRule(t *testing.T) {
	cases := map[string]struct {
		kind   string
		change func(*Envelope)
		want   string
	}{
		"version":              {"request", func(e *Envelope) { e.Version = "v0" }, RuleVersion},
		"kind":                 {"request", func(e *Envelope) { e.Kind = "response" }, RuleVersion},
		"attempt":              {"request", func(e *Envelope) { e.Attempt = "other" }, RuleIdentity},
		"pod":                  {"request", func(e *Envelope) { e.PodUID = "22222222-2222-3333-4444-555555555555" }, RuleIdentity},
		"sequence-zero":        {"request", func(e *Envelope) { e.Sequence = 0 }, RuleSequence},
		"sequence-cap":         {"request", func(e *Envelope) { e.Sequence = MaxRequests + 1 }, RuleSequence},
		"expired":              {"request", func(e *Envelope) { e.ExpiresAt = time.Now().Add(-time.Second).UnixMilli() }, RuleExpired},
		"expires-now":          {"request", func(e *Envelope) { e.ExpiresAt = time.Now().UnixMilli() }, RuleExpired},
		"digest-malformed":     {"request", func(e *Envelope) { e.RequestSHA256 = strings.Repeat("A", 64) }, RuleDigest},
		"digest-short":         {"request", func(e *Envelope) { e.RequestSHA256 = "abcd" }, RuleDigest},
		"digest-unbound":       {"request", func(e *Envelope) { e.RequestSHA256 = strings.Repeat("0", 64) }, RuleDigest},
		"status":               {"request", func(e *Envelope) { e.Status = 200 }, RuleStatus},
		"request-empty":        {"request", func(e *Envelope) { withPayload(e, "") }, RuleRequestSize},
		"request-oversize":     {"request", func(e *Envelope) { withPayload(e, strings.Repeat(" ", MaxRequestBytes+1)) }, RuleRequestSize},
		"request-array":        {"request", func(e *Envelope) { withPayload(e, `[]`) }, RuleRequestShape},
		"request-duplicate":    {"request", func(e *Envelope) { withPayload(e, `{"model":"m","model":"n","messages":[{}]}`) }, RuleRequestShape},
		"request-trailing":     {"request", func(e *Envelope) { withPayload(e, string(testBody)+"{}") }, RuleRequestShape},
		"field":                {"request", func(e *Envelope) { withPayload(e, `{"model":"m","messages":[{}],"url":"x"}`) }, RuleField},
		"field-case":           {"request", func(e *Envelope) { withPayload(e, `{"Model":"m","messages":[{}]}`) }, RuleField},
		"model-missing":        {"request", func(e *Envelope) { withPayload(e, `{"messages":[{}]}`) }, RuleModel},
		"model-long":           {"request", func(e *Envelope) { withPayload(e, `{"model":"`+strings.Repeat("m", 129)+`","messages":[{}]}`) }, RuleModel},
		"messages-missing":     {"request", func(e *Envelope) { withPayload(e, `{"model":"m"}`) }, RuleMessages},
		"messages-empty":       {"request", func(e *Envelope) { withPayload(e, `{"model":"m","messages":[]}`) }, RuleMessages},
		"messages-over":        {"request", func(e *Envelope) { withPayload(e, chatWithMessages(MaxRequestMessages+1)) }, RuleMessages},
		"stream":               {"request", func(e *Envelope) { withPayload(e, `{"model":"m","messages":[{}],"stream":true}`) }, RuleStream},
		"stream-null":          {"request", func(e *Envelope) { withPayload(e, `{"model":"m","messages":[{}],"stream":null}`) }, RuleStream},
		"tool-sequence":        {"tool-request", func(e *Envelope) { e.Sequence = MaxToolCalls + 1 }, RuleSequence},
		"tool-status":          {"tool-request", func(e *Envelope) { e.Status = 200 }, RuleStatus},
		"tool-digest":          {"tool-request", func(e *Envelope) { e.RequestSHA256 = strings.Repeat("0", 64) }, RuleDigest},
		"tool-oversize":        {"tool-request", func(e *Envelope) { withPayload(e, strings.Repeat(" ", MaxToolRequestBytes+1)) }, RuleRequestSize},
		"tool-shape":           {"tool-request", func(e *Envelope) { withPayload(e, `"x"`) }, RuleRequestShape},
		"tool-field":           {"tool-request", func(e *Envelope) { withPayload(e, `{"tool":"a","target":"b","url":"x"}`) }, RuleField},
		"tool-missing-target":  {"tool-request", func(e *Envelope) { withPayload(e, `{"tool":"a"}`) }, RuleTool},
		"tool-long-tool":       {"tool-request", func(e *Envelope) { withPayload(e, `{"tool":"`+strings.Repeat("t", 65)+`","target":"b"}`) }, RuleTool},
		"response-empty":       {"response", func(e *Envelope) { e.Kind, e.Payload = "response", nil }, RuleResponse},
		"response-status":      {"response", func(e *Envelope) { e.Kind, e.Status, e.Payload = "response", 302, []byte(`{}`) }, RuleStatus},
		"tool-response-status": {"tool-response", func(e *Envelope) { e.Kind, e.Status, e.Payload = "tool-response", 401, []byte(`{}`) }, RuleStatus},
		"tool-response-size": {"tool-response", func(e *Envelope) {
			e.Kind, e.Status, e.Payload = "tool-response", 200, []byte(`"`+strings.Repeat("x", MaxToolResponseBytes)+`"`)
		}, RuleResponse},
		"unsupported-kind": {"other", func(e *Envelope) { e.Kind = "other" }, RuleVersion},
	}
	named := map[string]bool{}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := testRequest()
			if tc.kind == "tool-request" {
				e = testToolRequest()
			}
			tc.change(&e)
			err := e.Validate(testIdentity, tc.kind)
			if got := RefusalRule(err); err == nil || got != tc.want {
				t.Fatalf("got rule %q (%v), want %q", got, err, tc.want)
			}
			if strings.Contains(err.Error(), testIdentity.Attempt) || strings.Contains(err.Error(), "fixture-model") {
				t.Fatal("refusal text carries envelope content")
			}
		})
		named[tc.want] = true
	}
	// The reader's own identity is checked as identity, never accepted.
	if e := testRequest(); RefusalRule(e.Validate(Identity{Attempt: "BAD", PodUID: testIdentity.PodUID}, "request")) != RuleIdentity {
		t.Fatal("invalid reader identity not named identity")
	}
	for _, rule := range []string{RuleSize, RuleFields, RuleEncoding} {
		named[rule] = true // TestDecodeRefusalNamesEachRule
	}
	for _, rule := range Rules {
		if !named[rule] {
			t.Errorf("rule %s has no case", rule)
		}
	}
}

func chatWithMessages(n int) string {
	return `{"model":"m","messages":[` + strings.TrimSuffix(strings.Repeat(`{},`, n), ",") + `]}`
}

func TestDecodeRefusalNamesEachRule(t *testing.T) {
	raw, _ := json.Marshal(testRequest())
	for name, tc := range map[string]struct{ raw, want string }{
		"oversize":     {strings.Repeat(" ", MaxEnvelopeBytes+1), RuleSize},
		"duplicate":    {strings.Replace(string(raw), `"kind":"request"`, `"kind":"response","kind":"request"`, 1), RuleFields},
		"unknown":      {strings.Replace(string(raw), `"kind":`, `"extra":0,"kind":`, 1), RuleFields},
		"missing":      {strings.Replace(string(raw), `"status":0,`, ``, 1), RuleFields},
		"null":         {strings.Replace(string(raw), `"status":0`, `"status":null`, 1), RuleFields},
		"two-values":   {string(raw) + "{}", RuleFields},
		"not-object":   {`[]`, RuleFields},
		"wrong-type":   {strings.Replace(string(raw), `"status":0`, `"status":"0"`, 1), RuleEncoding},
		"bad-base64":   {regexp.MustCompile(`"payload":"[^"]*"`).ReplaceAllString(string(raw), `"payload":"***"`), RuleEncoding},
		"negative-seq": {strings.Replace(string(raw), `"sequence":1`, `"sequence":-1`, 1), RuleEncoding},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Decode([]byte(tc.raw))
			if got := RefusalRule(err); err == nil || got != tc.want {
				t.Fatalf("got rule %q (%v), want %q", got, err, tc.want)
			}
		})
	}
	// The explicit bound of the tool read is the one checked.
	if _, err := DecodeWithin(raw, len(raw)-1); RefusalRule(err) != RuleSize {
		t.Fatalf("DecodeWithin bound not named size: %v", err)
	}
	if _, err := DecodeWithin(raw, len(raw)); err != nil {
		t.Fatalf("DecodeWithin refused an envelope at its bound: %v", err)
	}
}

// Naming the rule never changes what is accepted: a refusal always names a
// rule, and an accepted envelope names none. Random single-member mutations
// of valid request and tool-request envelopes check both directions.
func TestEveryRefusalNamesARule(t *testing.T) {
	r := rand.New(rand.NewSource(1842))
	mutations := []func(*Envelope){
		func(e *Envelope) { e.Version = []string{Version, "v0", ""}[r.Intn(3)] },
		func(e *Envelope) { e.Kind = []string{"request", "tool-request", "response", ""}[r.Intn(4)] },
		func(e *Envelope) { e.Attempt = []string{testIdentity.Attempt, "other", ""}[r.Intn(3)] },
		func(e *Envelope) { e.Sequence = uint64(r.Intn(MaxRequests + 3)) },
		func(e *Envelope) { e.Status = []int{0, 0, 200, -1}[r.Intn(4)] },
		func(e *Envelope) {
			e.ExpiresAt = time.Now().Add(time.Duration(r.Intn(120)-60) * time.Second).UnixMilli()
		},
		func(e *Envelope) {
			e.RequestSHA256 = []string{e.RequestSHA256, strings.Repeat("0", 64), "x"}[r.Intn(3)]
		},
		func(e *Envelope) {
			withPayload(e, []string{string(e.Payload), `{"model":"m","messages":[{}]}`, `{"tool":"a","target":"b"}`, `{}`, `[]`, `{"model":"m","messages":[{}],"stream":false}`}[r.Intn(6)])
		},
	}
	accepted, refusedCount := 0, 0
	for i := 0; i < 4000; i++ {
		kind := []string{"request", "tool-request"}[r.Intn(2)]
		e := testRequest()
		if kind == "tool-request" {
			e = testToolRequest()
		}
		for n := r.Intn(3); n >= 0; n-- {
			mutations[r.Intn(len(mutations))](&e)
		}
		err := e.Validate(testIdentity, kind)
		rule := RefusalRule(err)
		if (err == nil) != (rule == "") {
			t.Fatalf("case %d: err %v named %q", i, err, rule)
		}
		if err != nil {
			refusedCount++
			if !knownRule(rule) {
				t.Fatalf("case %d: unknown rule %q", i, rule)
			}
		} else {
			accepted++
		}
	}
	if accepted == 0 || refusedCount == 0 {
		t.Fatalf("mutation mix not exercised: accepted %d refused %d", accepted, refusedCount)
	}
	if RefusalRule(errors.New("other")) != "" || RefusalRule(nil) != "" {
		t.Fatal("an unrelated error named a rule")
	}
}

func knownRule(rule string) bool {
	for _, known := range Rules {
		if known == rule {
			return true
		}
	}
	return false
}

func TestRulesAreUniqueAndBounded(t *testing.T) {
	seen := map[string]bool{}
	bounded := regexp.MustCompile(`^[a-z]+(-[a-z]+)?$`)
	for _, rule := range Rules {
		if seen[rule] || !bounded.MatchString(rule) {
			t.Fatalf("rule %q duplicated or unbounded", rule)
		}
		seen[rule] = true
	}
}

// The mailbox refuses a request beyond the message cap before publication
// (400 invalid_chat_request), never compacting it into something else.
func TestValidateRequestMessageCapIsInclusive(t *testing.T) {
	if err := ValidateRequest([]byte(chatWithMessages(MaxRequestMessages))); err != nil {
		t.Fatalf("refused %d messages: %v", MaxRequestMessages, err)
	}
	if RefusalRule(ValidateRequest([]byte(chatWithMessages(MaxRequestMessages+1)))) != RuleMessages {
		t.Fatal("over-cap messages not named messages")
	}
}
