package modelbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

// ReviewAuthority must revalidate the original signed verification/current issue,
// immutable candidate, behavior proof, review configuration and exclusive claim.
// Journal ownership alone is insufficient. This capability is controller-owned.
type ReviewAuthority interface {
	AuthorizeReview(context.Context, store.ReviewRun, store.ReviewClaim) (time.Time, error)
}
type ReviewDispatcher struct {
	DB                  *store.DB
	Provider            *Provider
	Mailbox             Publisher
	Authority           ReviewAuthority
	ConfigurationDigest string
}
type ReviewDelivery struct {
	FailureStage                        string
	DispatchAttempted, HandoffConfirmed bool
}

func (d ReviewDispatcher) authorizeReview(ctx context.Context, r store.ReviewRun, c store.ReviewClaim) (until time.Time, err error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	defer func() {
		if recover() != nil {
			until = time.Time{}
			err = ErrRejected
		}
	}()
	if d.DB.CheckReviewClaim(ctx, c) != nil {
		return time.Time{}, ErrRejected
	}
	until, err = d.Authority.AuthorizeReview(ctx, r, c)
	if err != nil || ctx.Err() != nil || d.DB.CheckReviewClaim(ctx, c) != nil || ctx.Err() != nil {
		return time.Time{}, ErrRejected
	}
	if c.Until.Before(until) {
		until = c.Until
	}
	if r.ExpiresAt.Before(until) {
		until = r.ExpiresAt
	}
	if !until.After(time.Now()) {
		return time.Time{}, ErrRejected
	}
	return until, nil
}

// DeliverReview never replays a call or accepts worker-authored review evidence.
// Every failed/uncertain attempt stops its own parent claim, including a lost
// successful handoff ACK. A new dispatcher process cannot turn that into retry.
// This is an inactive component until a reviewed controller/profile wires it.
func (d ReviewDispatcher) DeliverReview(ctx context.Context, c store.ReviewClaim, profileRaw []byte, request modelmailbox.Envelope) (result ReviewDelivery, err error) {
	stage := "configuration"
	defer func() {
		if err != nil {
			result.FailureStage = stage
			if d.DB != nil {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				_ = d.DB.StopReview(cleanup, c, "uncertain")
			}
		}
	}()
	if d.DB == nil || d.Provider == nil || d.Mailbox == nil || d.Authority == nil || !reviewDigest(d.ConfigurationDigest) || len(profileRaw) > executor.MaxProfileBytes || len(request.Payload) > modelmailbox.MaxRequestBytes {
		return result, ErrRejected
	}
	profileRaw = append([]byte(nil), profileRaw...)
	request.Payload = append([]byte(nil), request.Payload...)
	stage = "scope"
	run, err := d.DB.ReadReview(ctx, c.ID)
	if err != nil || run.ConfigurationDigest != d.ConfigurationDigest {
		return result, ErrRejected
	}
	stage = "request-binding"
	profile, err := executor.ParseReviewProfile(profileRaw, run.ProfileDigest)
	id := modelmailbox.Identity{Attempt: fmt.Sprintf("%s-1", run.WorkItem), PodUID: request.PodUID}
	limits := modelmailbox.RequestLimits{Model: profile.Model, MaxTokens: profile.MaxTokens}
	if err != nil || request.Validate(id, "request") != nil || limits.Validate(request.Payload) != nil {
		return result, ErrRejected
	}
	// A well-bound request beyond the signed profile's turn budget is named
	// apart from binding failures: the reviewer ran out of turns. It is
	// refused before any journal read, reservation or provider call.
	if request.Sequence > uint64(profile.MaxSteps) {
		stage = "request-turn-budget"
		return result, ErrRejected
	}
	// sent is what the provider receives and what the journal records. On the
	// last permitted turn the broker sets tool_choice "none", so the model must
	// answer; the mailbox reply still binds the worker's own request digest.
	// The journal keeps only the sent digest: the worker's digest of that turn
	// stays in the mailbox envelope, and earlier turns record it unchanged.
	sent := request.Payload
	if finalReviewTurn(request.Sequence, profile.MaxSteps) {
		sent, err = finalReviewTurnPayload(request.Payload)
		if err != nil || len(sent) > modelmailbox.MaxRequestBytes || limits.Validate(sent) != nil {
			return result, ErrRejected
		}
	}
	// Previous final verdicts end the conversation; source cannot solicit another
	// response after seeing an unfavorable answer. DB checks contiguous handoffs.
	reasked := false
	if request.Sequence > 1 {
		previous, e := d.DB.ReadReviewModelEvidence(ctx, c)
		if e != nil || len(previous) != int(request.Sequence)-1 {
			return result, ErrRejected
		}
		for _, entry := range previous {
			var o ReviewObservation
			if json.Unmarshal(entry.Observation, &o) != nil || o.Version != reviewObservationVersion || o.Verdict != "" {
				return result, ErrRejected
			}
			reasked = reasked || o.Reask != nil
		}
	}
	stage = "authorization-reservation"
	until, err := d.authorizeReview(ctx, run, c)
	if err != nil {
		return result, ErrRejected
	}
	deadline := time.UnixMilli(request.ExpiresAt).Add(-10 * time.Second)
	if until.Before(deadline) {
		deadline = until
	}
	profileEnd := time.Now().Add(time.Duration(profile.MaxSeconds) * time.Second)
	if profileEnd.Before(deadline) {
		deadline = profileEnd
	}
	if !deadline.After(time.Now()) {
		return result, ErrRejected
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	stage = "reservation"
	call, err := d.DB.BeginReviewModelCall(ctx, c, request.PodUID, int(request.Sequence), sent)
	if err != nil {
		return result, ErrUncertain
	}
	stage = "authorization-dispatch"
	until, err = d.authorizeReview(ctx, run, c)
	if err != nil {
		return result, ErrUncertain
	}
	callCtx, cancelCall := context.WithDeadline(ctx, until)
	stage = "provider"
	result.DispatchAttempted = true
	response, err := d.Provider.observedInvoke(callCtx, "reviewer", sent, 32768)
	cancelCall()
	if err != nil {
		return result, ErrUncertain
	}
	stage = "response-policy"
	final := finalReviewTurn(request.Sequence, profile.MaxSteps)
	observation, formatOnly, err := observeReviewResponse(response, profile.Model)
	// The last permitted turn must be the verdict: a tool proposal there could
	// only lead to a refused request, so it is refused now.
	refused := func(o ReviewObservation, err error) bool {
		return err != nil || (request.Sequence == 1 && o.Verdict != "") || (final && o.Verdict == "")
	}
	if refused(observation, err) {
		// One bounded re-ask, only when the signed profile permits it, no
		// earlier turn of this review was re-asked, and the answer broke only
		// the answer format: text that is not a valid verdict, or a well-formed
		// tool proposal on the last turn. The refused answer never reaches the
		// worker; the re-ask is the same request plus a fixed note.
		if !profile.VerdictReask || reasked || !(formatOnly || (err == nil && final && observation.Verdict == "")) {
			return result, ErrRejected
		}
		retry, e := reviewReaskPayload(sent)
		if e != nil || len(retry) > modelmailbox.MaxRequestBytes || limits.Validate(retry) != nil {
			return result, ErrRejected
		}
		stage = "reask-authorization"
		until, err = d.authorizeReview(ctx, run, c)
		if err != nil {
			return result, ErrUncertain
		}
		stage = "reask-reservation"
		if err = d.DB.ReserveReviewReask(ctx, call, retry); err != nil {
			return result, ErrUncertain
		}
		first := authority.Digest(response)
		// A re-ask may repair the format, never turn a refused answer into
		// an approval unless that answer was unambiguously one.
		// Only a refused text answer can have been an approval: a tool
		// proposal never qualifies, whatever text accompanies it.
		mayApprove := formatOnly && firstAnswerApproves(response)
		retryCtx, cancelRetry := context.WithDeadline(ctx, until)
		stage = "reask-provider"
		response, err = d.Provider.observedInvoke(retryCtx, "reviewer", retry, 32768)
		cancelRetry()
		if err != nil {
			return result, ErrUncertain
		}
		stage = "response-policy"
		observation, _, err = observeReviewResponse(response, profile.Model)
		if refused(observation, err) || (!mayApprove && observation.Verdict == "approve") {
			return result, ErrRejected
		}
		observation.Reask = &reviewresult.Reask{RequestSHA256: authority.Digest(retry), FirstResponseSHA256: first}
	}
	observationRaw, err := json.Marshal(observation)
	if err != nil {
		return result, ErrRejected
	}
	stage = "authorization-completion"
	until, err = d.authorizeReview(ctx, run, c)
	if err != nil {
		return result, ErrUncertain
	}
	completionCtx, stopCompletion := context.WithDeadline(ctx, until)
	defer stopCompletion()
	stage = "completion-commit"
	if err = d.DB.CompleteReviewModelCall(completionCtx, call, response, observationRaw); err != nil {
		return result, ErrUncertain
	}
	reply := request
	reply.Kind = "response"
	reply.Status = 200
	reply.Payload = append([]byte(nil), response...)
	digest := modelmailbox.Digest(response)
	stage = "response-envelope"
	if reply.Validate(id, "response") != nil {
		return result, ErrRejected
	}
	stage = "authorization-publication"
	until, err = d.authorizeReview(ctx, run, c)
	if err != nil {
		return result, ErrUncertain
	}
	publicationCtx, stop := context.WithDeadline(ctx, until)
	defer stop()
	publishCtx, stopPublish := context.WithTimeout(publicationCtx, 5*time.Second)
	stage = "publication"
	err = d.Mailbox.Publish(publishCtx, reply)
	stopPublish()
	if err != nil || modelmailbox.Digest(reply.Payload) != digest {
		return result, ErrUncertain
	}
	stage = "authorization-acknowledgement"
	until, err = d.authorizeReview(ctx, run, c)
	if err != nil {
		return result, ErrUncertain
	}
	ackCtx, stopAck := context.WithDeadline(ctx, until)
	defer stopAck()
	stage = "acknowledgement"
	if err = d.DB.AcknowledgeReviewModelCall(ackCtx, call, digest); err != nil {
		return result, ErrUncertain
	}
	result.HandoffConfirmed = true
	return result, nil
}

// ReviewFinalTurnNote is the broker's fixed instruction on the last permitted
// review turn. It carries no source, model or repository content.
const ReviewFinalTurnNote = "This is your last turn: give the final verdict now in the required format."

// ReviewReaskNote is the broker's fixed instruction for the one permitted
// re-ask of a review turn whose answer broke only the answer format. It
// carries no source, model or repository content, and restates the rules the
// verdict parser applies.
const ReviewReaskNote = "Your previous answer was refused because it did not follow the answer format, and it was discarded. Answer this turn again. If you still need to read files and this is not your last turn, request read-only tools and write no verdict. Otherwise write the final answer as plain text: no code fences, no line that starts with \"<\", and the word \"verdict\" followed by a colon only once, in the last line, which is exactly VERDICT: approve or VERDICT: request_changes."

// reviewReaskPayload appends ReviewReaskNote as a last user message to the
// request already sent for this turn. Every other field and message keeps its
// JSON value, including a final turn's tool_choice "none".
func reviewReaskPayload(sent []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if authority.DecodeStrict(sent, &fields) != nil || fields == nil {
		return nil, ErrRejected
	}
	var messages []json.RawMessage
	if authority.DecodeStrict(fields["messages"], &messages) != nil || len(messages) == 0 {
		return nil, ErrRejected
	}
	note, err := encodeVerbatim(struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{"user", ReviewReaskNote})
	if err != nil {
		return nil, ErrRejected
	}
	if fields["messages"], err = encodeVerbatim(append(messages, note)); err != nil {
		return nil, ErrRejected
	}
	return encodeVerbatim(fields)
}

// firstAnswerApproves reports whether a refused answer may be followed by a
// re-asked approval: its last non-empty line outside fence lines must be
// unambiguously an approval verdict (case, Markdown emphasis, quoting and
// surrounding fences aside), the text may contain no
// strikethrough (~~) anywhere, at most one verdict line and no non-ASCII
// letter on it (verdictLine), and nothing in it may lean the other way. Only
// the negative wording scan skips the body of a properly fenced code block
// (proseOutsideCodeFences), so quoted code such as @Blocking or reject() does
// not count as the reviewer's opinion. A tool proposal, an answer that ends
// with anything else (a retraction included) and every ambiguous answer do
// not qualify: their re-ask may only request changes.
func firstAnswerApproves(raw []byte) bool {
	var answer struct {
		Choices []struct {
			Message struct {
				Content *string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(raw, &answer) != nil || len(answer.Choices) != 1 || answer.Choices[0].Message.Content == nil {
		return false
	}
	original := *answer.Choices[0].Message.Content
	text := strings.ToLower(original)
	// Strikethrough can span lines, so any ~~ refuses.
	if strings.Contains(text, "~~") {
		return false
	}
	// Lower-casing keeps every line (and maps some non-ASCII letters, such
	// as U+0130 or the Kelvin sign, to ASCII), so non-ASCII letters are
	// checked on the original line.
	lines, originals := strings.Split(text, "\n"), strings.Split(original, "\n")
	if len(lines) != len(originals) {
		return false
	}
	fenced := fencedLines(lines)
	verdicts := 0
	for i, line := range lines {
		if !verdictLine(line, fenced[i]) {
			continue
		}
		if verdicts++; verdicts > 1 || hasNonASCIILetter(originals[i]) {
			return false
		}
	}
	if negativeVerdict.MatchString(proseOutsideCodeFences(lines, fenced)) {
		return false
	}
	last := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "```") {
			continue
		}
		last = i
	}
	// The approval line is always a verdict line, so the loop above has
	// already refused a non-ASCII letter on it.
	return last >= 0 && approvalLine.MatchString(strings.Trim(strings.TrimSpace(lines[last]), " \t\r`*_>#|"))
}

// verdictLine reports whether a lower-cased line is a verdict for the
// one-verdict rule. Outside a fenced code block every line that mentions a
// verdict (verdictMention) counts, except a bare heading or label such as
// "## Verdict" or "**Verdict**". Inside one, only a verdict statement counts:
// the line, decoration aside, starts with the word and a value
// (fencedVerdictValue), as in "VERDICT: approve", so code such as
// "verdict := check()" does not.
func verdictLine(line string, fenced bool) bool {
	if !verdictMention(line) {
		return false
	}
	stripped := strings.Trim(line, " \t\r#*_>`|")
	if stripped == "verdict" {
		return false
	}
	if !fenced {
		return true
	}
	runes := verdictRunes(stripped)
	if !verdictAt(runes, 0) {
		return false
	}
	return fencedVerdictValue.MatchString(string(runes[len(verdictWord):]))
}

// fencedVerdictValue is what follows the word in a fenced verdict statement:
// a colon (not ":="), or "=" and a single bare word, as in "VERDICT = approve",
// but not an assignment such as "verdict = check(x);" or "verdict == x".
var fencedVerdictValue = regexp.MustCompile("^[\\s*_`]*(:([^=]|$)|=[\\s*_`]*[a-z_\\-]+[\\s*_`.]*$)")

const verdictWord = "verdict"

// verdictMention reports whether a lower-cased line names a verdict: it
// contains "verdict" where up to three letters may be non-ASCII letters (a
// homoglyph such as Cyrillic е), full-width letters count as their ASCII
// forms, and invisible format characters and combining marks in between are
// ignored. At least four ASCII letters are required, so prose in another
// script is not a verdict.
func verdictMention(line string) bool {
	runes := verdictRunes(line)
	for i := 0; i+len(verdictWord) <= len(runes); i++ {
		if verdictAt(runes, i) {
			return true
		}
	}
	return false
}

// verdictRunes drops invisible format characters and combining marks and
// maps full-width ASCII forms to ASCII, lower-cased.
func verdictRunes(line string) []rune {
	runes := make([]rune, 0, len(line))
	for _, r := range line {
		if unicode.In(r, unicode.Cf, unicode.Mn, unicode.Me) {
			continue
		}
		if r >= 0xFF01 && r <= 0xFF5E {
			r = unicode.ToLower(r - 0xFEE0)
		}
		runes = append(runes, r)
	}
	return runes
}

func verdictAt(runes []rune, i int) bool {
	if i+len(verdictWord) > len(runes) {
		return false
	}
	wild := 0
	for j := 0; j < len(verdictWord); j++ {
		r := runes[i+j]
		if r == rune(verdictWord[j]) {
			continue
		}
		if r <= unicode.MaxASCII || !unicode.IsLetter(r) {
			return false
		}
		wild++
	}
	return wild <= 3
}

func hasNonASCIILetter(line string) bool {
	for _, r := range line {
		if r > unicode.MaxASCII && unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// fencedLines marks the body lines of every properly fenced code block: an
// opening line with no indentation and three or more backticks, followed by
// an info string without backticks, and a closing line with at most three
// spaces of indentation and at least as many backticks and nothing else. An
// indented opener is never a fence here (inside a list item CommonMark would
// end the block with the item), nor is a quoted one; an unclosed block marks
// nothing. Fence lines themselves are not marked.
func fencedLines(lines []string) []bool {
	fenced := make([]bool, len(lines))
	for i := 0; i < len(lines); i++ {
		ticks, ok := codeFence(lines[i], false)
		if !ok {
			continue
		}
		end := -1
		for j := i + 1; j < len(lines); j++ {
			if closing, ok := codeFence(lines[j], true); ok && closing >= ticks {
				end = j
				break
			}
		}
		if end < 0 {
			break
		}
		for j := i + 1; j < end; j++ {
			fenced[j] = true
		}
		i = end
	}
	return fenced
}

// proseOutsideCodeFences returns the lines without the fenced code block
// bodies (fencedLines), for the negative wording scan only. When a fenced
// body mentions a verdict nothing is skipped, so a fenced verdict never hides
// negative code in another block.
func proseOutsideCodeFences(lines []string, fenced []bool) string {
	kept := make([]string, 0, len(lines))
	for i, line := range lines {
		if !fenced[i] {
			kept = append(kept, line)
		} else if verdictMention(line) {
			return strings.Join(lines, "\n")
		}
	}
	return strings.Join(kept, "\n")
}

// codeFence reports whether line is a backtick code fence and its backtick
// count. An opening fence has no indentation and an info string without a
// backtick; a closing fence has at most three spaces of indentation and
// nothing after its backticks.
func codeFence(line string, closing bool) (int, bool) {
	indent := len(line) - len(strings.TrimLeft(line, " "))
	if indent > 3 || (!closing && indent > 0) {
		return 0, false
	}
	rest := line[indent:]
	ticks := len(rest) - len(strings.TrimLeft(rest, "`"))
	if ticks < 3 {
		return 0, false
	}
	info := rest[ticks:]
	if closing {
		return ticks, strings.TrimRight(info, " \t\r") == ""
	}
	return ticks, !strings.Contains(info, "`")
}

var (
	// negativeVerdict is any wording that leans away from approval:
	// request(ed) change(s) with any separator, changes requested, changes
	// (are) required, reject, deny/denied, block, not approve(d) and its
	// contractions (don't, can't, won't approve), must (be) fix(ed), need(s)
	// to be fixed, and do not / don't merge.
	negativeVerdict = regexp.MustCompile(`request[\s_\-/]*(ed[\s_\-/]*)?change|change[sd]?[\s_\-/]*requested|changes?[\s_\-/]+((are|is)[\s_\-/]+)?required|reject|\bden(y|ied|ial)|block|not[\s_\-/]*approv|n['’]t[\s_\-/]*approv|must[\s_\-/]+(be[\s_\-/]+)?fix|needs?[\s_\-/]+to[\s_\-/]+be[\s_\-/]+fixed|do[\s_\-/]*not[\s_\-/]*merge|don['’]t[\s_\-/]*merge`)
	// approvalLine is a verdict line whose value is approve, with optional
	// emphasis around the value and a trailing period.
	approvalLine = regexp.MustCompile(`^verdict[\s*_]*[:=][\s*_` + "`" + `]*approved?[\s*_` + "`" + `.]*$`)
)

// finalReviewTurn reports whether sequence is the last turn the signed review
// profile permits. The first turn never qualifies: it must read the candidate,
// and the response policy refuses a verdict there.
func finalReviewTurn(sequence uint64, maxSteps int) bool {
	return maxSteps > 1 && sequence == uint64(maxSteps)
}

// finalReviewTurnPayload sets tool_choice "none" on an already validated chat
// request and appends ReviewFinalTurnNote as a last user message. The tool
// definitions stay: the history holds tool calls and results, and providers
// such as the Messages API refuse tool blocks without tool definitions. A
// request without tools carries no tool_choice. Every other field and
// message keeps its JSON value; nothing is added beyond the note.
func finalReviewTurnPayload(raw []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if authority.DecodeStrict(raw, &fields) != nil || fields == nil {
		return nil, ErrRejected
	}
	var messages []json.RawMessage
	if authority.DecodeStrict(fields["messages"], &messages) != nil || len(messages) == 0 {
		return nil, ErrRejected
	}
	var tools []json.RawMessage
	if value, ok := fields["tools"]; ok && authority.DecodeStrict(value, &tools) != nil {
		return nil, ErrRejected
	}
	note, err := encodeVerbatim(struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}{"user", ReviewFinalTurnNote})
	if err != nil {
		return nil, ErrRejected
	}
	delete(fields, "tool_choice")
	if len(tools) > 0 {
		fields["tool_choice"] = json.RawMessage(`"none"`)
	}
	if fields["messages"], err = encodeVerbatim(append(messages, note)); err != nil {
		return nil, ErrRejected
	}
	if raw, err = encodeVerbatim(fields); err != nil {
		return nil, ErrRejected
	}
	return raw, nil
}

// encodeVerbatim is json.Marshal without HTML escaping, so embedded JSON
// values keep their text apart from insignificant whitespace.
func encodeVerbatim(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}
