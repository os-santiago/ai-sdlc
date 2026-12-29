package modelbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewresult"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/reviewview"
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
	// Changes is the verified candidate's changed hunks (issue #1026): a
	// compressed whole-file read of a changed file reaches the model with
	// them first (reviewview.Changes.Rewrite). The zero value changes
	// nothing.
	Changes reviewview.Changes
}
type ReviewDelivery struct {
	FailureStage                        string
	DispatchAttempted, HandoffConfirmed bool
	// Refusal is the rule (one of ResponseRefusals) that refused the answer
	// of a response-policy stop, "" for any other outcome. When a re-ask was
	// sent it refused the re-asked answer, and FirstRefusal names the rule
	// that refused the first one. Neither carries model text.
	Refusal, FirstRefusal string
	// ArgumentCheck is the read tool argument check (one of
	// ReviewArgumentChecks) that refused the answer when Refusal is
	// tool-arguments, and FirstArgumentCheck the one that refused the first
	// answer of a re-asked turn when FirstRefusal is (issue #1860). Neither
	// carries an argument value.
	ArgumentCheck, FirstArgumentCheck string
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
	// modelStop is the model call stop (store.ModelStops) of a provider
	// failure of this turn's call or its re-ask, "" otherwise.
	modelStop := ""
	// refusal is the rule that refused this turn's answer at a
	// response-policy stop (ResponseRefusals); firstRefusal the rule that
	// refused the first answer of a re-asked turn.
	refusal, firstRefusal := "", ""
	// argument and firstArgument are the argument checks of a tool-arguments
	// refusal and firstRefusal (ReviewArgumentChecks), "" otherwise.
	argument, firstArgument := "", ""
	// unsentArguments marks a tool-arguments re-ask that was never sent
	// (too large, or refused by the input budget before any reservation):
	// the stop keeps the refusal it was to repair.
	unsentArguments := false
	defer func() {
		if err != nil {
			result.FailureStage = stage
			if stage == "response-policy" || unsentArguments {
				result.Refusal, result.FirstRefusal = refusal, firstRefusal
				result.ArgumentCheck, result.FirstArgumentCheck = argument, firstArgument
			}
			if d.DB != nil {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				defer cancel()
				// A review that ended at its step budget without a verdict
				// stops with its own enumerated reason. A schema without
				// that reason (before migration 0057) refuses it, and the
				// review then stops as uncertain, as before. So does a
				// review whose model call failed at the model provider or
				// its deadline (issue #1650): it names that model call stop
				// (model-provider-rate-limited, ...; migration 0093), never
				// a rejection. A review whose answer the response policy
				// refused names the rule that refused it
				// (response-policy-<rule>, migration 0109, issue #1856);
				// a schema without that reason stops it as uncertain.
				reason := "uncertain"
				if stage == ReviewBudgetExhausted {
					reason = store.ReviewBudgetExhausted
				} else if modelStop != "" {
					reason = store.ReviewModelStopReason(modelStop)
				} else if named := store.ReviewResponsePolicyReason(refusal); stage == "response-policy" && named != "" {
					reason = named
				}
				if d.DB.StopReview(cleanup, c, reason) != nil && reason != "uncertain" {
					_ = d.DB.StopReview(cleanup, c, "uncertain")
				}
			}
		}
	}()
	if d.DB == nil || d.Provider == nil || d.Mailbox == nil || d.Authority == nil || !reviewDigest(d.ConfigurationDigest) || len(profileRaw) > executor.MaxProfileBytes {
		return result, ErrRejected
	}
	if len(request.Payload) > modelmailbox.MaxRequestBytes {
		stage = "request-too-large"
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
	// The journal keeps only the sent digest: the worker's digest of a turn
	// stays in the mailbox envelope. A turn that is neither a final turn nor
	// a rewritten compressed read records the worker's own request bytes.
	// A compressed read of a file the candidate changed is sent with the
	// candidate's changed hunks first, never larger (issue #1026); the
	// hunks come from the verified delta, not from the worker or model.
	sent := request.Payload
	if rewritten, n := d.Changes.Rewrite(request.Payload); n > 0 && limits.Validate(rewritten) == nil {
		sent = rewritten
	}
	// Every turn's read tools are sent with the broker's own definitions
	// (reviewToolSchemas, issue #1860), which state exactly the arguments
	// the response policy accepts. They change what the model is told, not
	// what the broker accepts. They are larger than SCC's, so a worker
	// request near the cap can outgrow it: that is named request-too-large,
	// as on the final turn, apart from binding failures.
	sent, err = reviewToolSchemasPayload(sent)
	if err == nil && len(sent) > modelmailbox.MaxRequestBytes {
		stage = "request-too-large"
		return result, ErrRejected
	}
	if err != nil || limits.Validate(sent) != nil {
		return result, ErrRejected
	}
	if finalReviewTurn(request.Sequence, profile.MaxSteps) {
		sent, err = finalReviewTurnPayload(sent)
		if err == nil && len(sent) > modelmailbox.MaxRequestBytes {
			stage = "request-too-large"
			return result, ErrRejected
		}
		if err != nil || limits.Validate(sent) != nil {
			return result, ErrRejected
		}
	}
	// Previous final verdicts end the conversation; source cannot solicit another
	// response after seeing an unfavorable answer. DB checks contiguous handoffs.
	// used counts the read tool calls handed to the worker so far. SCC's
	// --max-steps (the profile's maxSteps) bounds tool dispatches, not model
	// turns (docs/operations/review-model-guard.md, Step budget).
	reasked, used := false, 0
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
			used += reviewToolCalls(o)
		}
	}
	// The broker never hands the worker more reads than its tool budget
	// holds, so a larger count is a journal the broker did not write.
	if used > profile.MaxSteps {
		return result, ErrRejected
	}
	toolFinal := used == profile.MaxSteps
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
		// A deterministic refusal (store.ModelRefusal) reserved nothing:
		// reservation-request-too-large, reservation-model-policy or
		// reservation-budget-exhausted. Any other error stays uncertain.
		if reason := store.ModelRefusalReason(err); reason != "" {
			stage = "reservation-" + reason
			return result, ErrRejected
		}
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
		if errors.Is(err, ErrUpstreamRequestTooLarge) {
			stage = "provider-request-too-large"
		}
		if errors.Is(err, ErrUpstreamRateLimited) {
			stage = "provider-rate-limited"
		}
		modelStop = stage
		return result, ErrUncertain
	}
	stage = "response-policy"
	// The last turn is the signed profile's last model turn, or SCC's own
	// verdict turn once the worker has dispatched exactly its tool budget
	// (toolFinal): SCC then sends one request without tools and ends with
	// exit 22 unless the answer is a verdict it accepts.
	final := finalReviewTurn(request.Sequence, profile.MaxSteps) || toolFinal
	observe := func(raw []byte) (ReviewObservation, bool, error) {
		o, formatOnly, err := observeReviewResponse(raw, profile.Model)
		// SCC's verdict turn also refuses any code fence, so a fenced
		// verdict there is a format refusal here, which the re-ask covers.
		if err == nil && toolFinal && o.Verdict != "" && answerHasFence(raw) {
			return ReviewObservation{}, true, ResponseRefusal(RefusalFencedVerdictToolFinal)
		}
		return o, formatOnly, err
	}
	observation, formatOnly, err := observe(response)
	// The last permitted turn must be the verdict: a tool proposal there could
	// only lead to a refused request, so it is refused now.
	refused := func(o ReviewObservation, err error) bool {
		return err != nil || (request.Sequence == 1 && o.Verdict != "") || (final && o.Verdict == "")
	}
	// refusedBy names the rule that refused an answer (refused): its
	// observation refusal or the first-turn rule. A final turn without a
	// verdict names none: it stops as review-budget-exhausted.
	refusedBy := func(o ReviewObservation, err error) string {
		var rule ResponseRefusal
		switch {
		case errors.As(err, &rule):
			return string(rule)
		case err == nil && request.Sequence == 1 && o.Verdict != "":
			return RefusalVerdictOnFirstTurn
		}
		return ""
	}
	// argumentBy is the argument check of a tool-arguments refusal, "" for
	// any other outcome.
	argumentBy := func(err error) string {
		var check ArgumentRefusal
		if errors.As(err, &check) {
			return string(check)
		}
		return ""
	}
	// overflowing is a well-formed read request that the worker's remaining
	// tool budget cannot hold: SCC refuses the whole batch before running any
	// of it and ends with exit 22, so it would never reach a verdict.
	overflowing := func(o ReviewObservation, err error) bool {
		return err == nil && o.Verdict == "" && !final && used+reviewToolCalls(o) > profile.MaxSteps
	}
	// resend dispatches the one bounded extra request a review may make for
	// a worker turn (a format re-ask or a forced verdict): after a fresh
	// authority check, with its bytes reserved in the review's 1 MiB input
	// budget, inside the same claim, expiry and profile deadline. A forced
	// verdict the budget cannot hold stops as review-budget-exhausted.
	// unsent is set when resend refuses a retry deterministically before
	// any reservation: it is over the request cap, or the review's input
	// budget refused it (store.RefusalBudgetExhausted, rolled back). Any
	// other reservation error may have reserved bytes and stays uncertain.
	unsent := false
	resend := func(retry []byte, forced bool) ([]byte, error) {
		if len(retry) > modelmailbox.MaxRequestBytes {
			unsent = true
			stage = "request-too-large"
			if forced {
				stage = ReviewBudgetExhausted
			}
			return nil, ErrRejected
		}
		if limits.Validate(retry) != nil {
			refusal, argument = RefusalReaskRequest, ""
			if forced {
				refusal = RefusalForcedRequest
			}
			return nil, ErrRejected
		}
		stage = "reask-authorization"
		until, err := d.authorizeReview(ctx, run, c)
		if err != nil {
			return nil, ErrUncertain
		}
		stage = "reask-reservation"
		if err = d.DB.ReserveReviewReask(ctx, call, retry); err != nil {
			budget := store.ModelRefusalReason(err) == store.RefusalBudgetExhausted
			unsent = budget
			if forced && budget {
				stage = ReviewBudgetExhausted
				return nil, ErrRejected
			}
			return nil, ErrUncertain
		}
		retryCtx, cancelRetry := context.WithDeadline(ctx, until)
		defer cancelRetry()
		stage = "reask-provider"
		answer, err := d.Provider.observedInvoke(retryCtx, "reviewer", retry, 32768)
		if err != nil {
			modelStop = providerStop(err)
			return nil, ErrUncertain
		}
		stage = "response-policy"
		return answer, nil
	}
	switch {
	case overflowing(observation, err):
		// One forced verdict turn, only when the signed profile permits a
		// re-ask, no earlier turn of this review used it, and the reviewer
		// has read at least once. The read request never reaches the worker;
		// the forced request is the sent one with tool_choice "none" and a
		// fixed note. Its answer must be a verdict, and may approve: the
		// discarded answer held no verdict for the forced turn to overturn.
		if !profile.VerdictReask || reasked || request.Sequence == 1 {
			stage = ReviewBudgetExhausted
			return result, ErrRejected
		}
		retry, e := forcedVerdictPayload(sent)
		if e != nil {
			refusal = RefusalForcedRequest
			return result, ErrRejected
		}
		first := authority.Digest(response)
		if response, err = resend(retry, true); err != nil {
			return result, err
		}
		observation, _, err = observe(response)
		if err != nil || observation.Verdict == "" {
			stage = ReviewBudgetExhausted
			return result, ErrRejected
		}
		observation.Reask = &reviewresult.Reask{RequestSHA256: authority.Digest(retry), FirstResponseSHA256: first}
	case refused(observation, err):
		// One bounded re-ask, only when the signed profile permits it, no
		// earlier turn of this review was re-asked, and the answer broke only
		// the answer format: text that is not a valid verdict, or a well-formed
		// tool proposal on the last turn. The refused answer never reaches the
		// worker; the re-ask is the same request plus a fixed note. A last
		// turn that ends without a verdict stops as review-budget-exhausted.
		atLimit := err == nil && final && observation.Verdict == ""
		refusal, argument = refusedBy(observation, err), argumentBy(err)
		// A read tool call whose arguments the policy refuses, on a turn that
		// may still read, is re-asked once with the accepted argument shapes
		// (issue #1860). It shares the review's one re-ask; a tool proposal
		// is never an approval (mayApprove).
		argumentsOnly := argument != "" && !final
		if !profile.VerdictReask || reasked || !(formatOnly || atLimit || argumentsOnly) {
			if atLimit {
				stage = ReviewBudgetExhausted
			}
			return result, ErrRejected
		}
		firstRefusal, firstArgument = refusal, argument
		note := ReviewReaskNote
		if argumentsOnly {
			note = ReviewArgumentsReaskNote
		}
		retry, e := reviewReaskPayload(sent, note)
		if e != nil {
			refusal, argument = RefusalReaskRequest, ""
			return result, ErrRejected
		}
		first := authority.Digest(response)
		// A re-ask may repair the format, never turn a refused answer into
		// an approval unless that answer was unambiguously one.
		// Only a refused text answer can have been an approval: a tool
		// proposal never qualifies, whatever text accompanies it.
		mayApprove := formatOnly && firstAnswerApproves(response)
		if response, err = resend(retry, false); err != nil {
			// A tool-arguments re-ask that was never sent leaves the refusal
			// it was to repair, with its check: over the cap the stop stays
			// request-too-large, refused by the input budget it is the
			// response-policy stop the re-ask would have avoided. No re-ask
			// was sent, so there is no first refusal.
			if argumentsOnly && unsent {
				unsentArguments = true
				firstRefusal, firstArgument = "", ""
				if stage != "request-too-large" {
					stage = "response-policy"
				}
				return result, ErrRejected
			}
			return result, err
		}
		observation, _, err = observe(response)
		if refused(observation, err) || overflowing(observation, err) {
			if atLimit || (err == nil && observation.Verdict == "") {
				stage = ReviewBudgetExhausted
			}
			refusal, argument = refusedBy(observation, err), argumentBy(err)
			return result, ErrRejected
		}
		if !mayApprove && observation.Verdict == "approve" {
			refusal, argument = RefusalReaskApproval, ""
			return result, ErrRejected
		}
		observation.Reask = &reviewresult.Reask{RequestSHA256: authority.Digest(retry), FirstResponseSHA256: first}
	}
	observationRaw, err := json.Marshal(observation)
	if err != nil {
		refusal, argument = RefusalObservationEncoding, ""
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
	publishCtx, stopPublish := context.WithTimeout(publicationCtx, PublicationBound)
	stage = "publication"
	err = d.Mailbox.Publish(publishCtx, reply)
	stopPublish()
	if err != nil || modelmailbox.Digest(reply.Payload) != digest {
		return result, ErrUncertain
	}
	stage = "authorization-acknowledgement"
	// The acknowledgement keeps its own reserve, like the generator path: a
	// publication that used the whole shared ExpiresAt-10s deadline must not
	// leave the ack under a second and turn a confirmed handoff into a
	// post-handoff uncertain stop. Live authority (the claim and the run's
	// expiry) still bounds the check and the write; the store bounds the
	// write itself.
	ackBase := context.WithoutCancel(ctx)
	until, err = d.authorizeReview(ackBase, run, c)
	if err != nil {
		return result, ErrUncertain
	}
	ackCtx, stopAck := context.WithDeadline(ackBase, until)
	defer stopAck()
	stage = "acknowledgement"
	if err = d.DB.AcknowledgeReviewModelCall(ackCtx, call, digest); err != nil {
		return result, ErrUncertain
	}
	result.HandoffConfirmed = true
	return result, nil
}

// providerStop names a failed provider call's model call stop
// (store.ModelStops): provider-request-too-large, provider-rate-limited, or
// provider for any other provider failure. It never names "deadline": the
// review stop reason model-deadline (migration 0093) is admitted for the
// whole fixed set, but no review provider call produces it today.
func providerStop(err error) string {
	switch {
	case errors.Is(err, ErrUpstreamRequestTooLarge):
		return "provider-request-too-large"
	case errors.Is(err, ErrUpstreamRateLimited):
		return "provider-rate-limited"
	}
	return "provider"
}

// ReviewBudgetExhausted is the failure stage, and the review's stop reason
// (store.ReviewBudgetExhausted), of a review that reached its step budget
// without a verdict: a read request beyond the worker's remaining tool budget
// that no forced verdict turn could answer, or a last turn without a verdict.
const ReviewBudgetExhausted = "review-budget-exhausted"

// ReviewForcedVerdictNote is the broker's fixed instruction for the one forced
// verdict turn of a reviewer whose read request exceeds its remaining tool
// budget. It carries no source, model or repository content, and restates the
// rules the verdict parser applies.
const ReviewForcedVerdictNote = "Your read budget is spent: the reads you just requested cannot run, and no tools remain. Return your verdict now from what you have read. If that is not enough to approve, request changes. Write the final answer as plain text: no code fences, no line that starts with \"<\", and the word \"verdict\" followed by a colon only once, in the last line, which is exactly VERDICT: approve or VERDICT: request_changes."

// reviewToolCalls is the number of read tool calls an observation records.
func reviewToolCalls(o ReviewObservation) int {
	n := 0
	for _, count := range o.Tools {
		n += count
	}
	return n
}

// answerHasFence reports whether a text answer holds a code fence marker
// (``` or ~~~), which SCC refuses on its verdict turn.
func answerHasFence(raw []byte) bool {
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
	text := *answer.Choices[0].Message.Content
	return strings.Contains(text, "```") || strings.Contains(text, "~~~")
}

// ReviewFinalTurnNote is the broker's fixed instruction on the last permitted
// review turn. It carries no source, model or repository content.
const ReviewFinalTurnNote = "This is your last turn: give the final verdict now in the required format."

// ReviewReaskNote is the broker's fixed instruction for the one permitted
// re-ask of a review turn whose answer broke only the answer format. It
// carries no source, model or repository content, and restates the rules the
// verdict parser applies.
const ReviewReaskNote = "Your previous answer was refused because it did not follow the answer format, and it was discarded. Answer this turn again. If you still need to read files and this is not your last turn, request read-only tools and write no verdict. Otherwise write the final answer as plain text: no code fences, no line that starts with \"<\", and the word \"verdict\" followed by a colon only once, in the last line, which is exactly VERDICT: approve or VERDICT: request_changes."

// ReviewArgumentsReaskNote is the broker's fixed instruction for the one
// permitted re-ask of a review turn whose read tool call arguments the
// response policy refused (issue #1860). It carries no source, model,
// argument or repository content, and restates the shapes reviewArguments
// accepts.
const ReviewArgumentsReaskNote = "Your previous answer was refused because the arguments of a read tool call were outside the accepted shapes, and it was discarded. Request the read-only tool calls again using only these shapes, with no other keys: read_file {\"path\": a file, and optionally \"offset\" and \"limit\", integers from 1 to 100000}; list_dir {\"path\": a directory}, or {} for the root; code_query {\"path\": a file}; search_text {\"pattern\": literal text, and exactly one of \"path\": a file or \"glob\": a file glob such as src/**/*.py}, where \"regex\" may only be false. Every path and glob is relative to the workspace root, with no leading ./ or /, no .. or .git segment, no trailing slash and no braces, and only a glob may hold * ? [ or ]."

// reviewReaskPayload appends text (ReviewReaskNote or
// ReviewArgumentsReaskNote) as a last user message to the request already
// sent for this turn. Every other field and message keeps its
// JSON value, including a final turn's tool_choice "none".
func reviewReaskPayload(sent []byte, text string) ([]byte, error) {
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
	}{"user", text})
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
// letter on it (verdictLines), and nothing in it may lean the other way, with
// homoglyphs and invisible characters folded (foldConfusables). Only the
// negative wording scan skips the body of a properly fenced code block
// (proseOutsideCodeFences), so quoted code such as @Blocking or reject() does
// not count as the reviewer's opinion; HTML outside those bodies can change
// how a renderer pairs fences, so it voids every fence (htmlOutsideFences). A
// tool proposal, an answer that ends with anything else (a retraction
// included) and every ambiguous answer do not qualify: their re-ask may only
// request changes.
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
	if htmlOutsideFences(lines, fenced) {
		fenced = make([]bool, len(lines))
	}
	verdicts := 0
	for i, counted := range verdictLines(lines, fenced) {
		if !counted {
			continue
		}
		if verdicts++; verdicts > 1 || hasNonASCIILetter(originals[i]) {
			return false
		}
	}
	if negativeVerdict.MatchString(foldConfusables(proseOutsideCodeFences(lines, fenced))) {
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

// verdictLines marks the lower-cased lines that are verdicts for the
// one-verdict rule. Outside a fenced code block every line that mentions a
// verdict (verdictMention) counts, except a bare heading or label such as
// "## Verdict" or "**Verdict**" that introduces the verdict: the next line
// that is neither blank nor a fence line is itself a counted verdict line.
// A label above anything else ("## Verdict", "Needs work.", then an
// approval) counts. Inside a fenced block only a verdict statement counts
// (fencedVerdictStatement), so code such as "verdict := check()" does not.
func verdictLines(lines []string, fenced []bool) []bool {
	counted, label := make([]bool, len(lines)), make([]bool, len(lines))
	for i, line := range lines {
		switch {
		case !verdictMention(line):
		case fenced[i]:
			counted[i] = fencedVerdictStatement(line)
		case strings.Trim(line, " \t\r#*_>`|") == verdictWord:
			label[i] = true
		default:
			counted[i] = true
		}
	}
	for i := range lines {
		if !label[i] {
			continue
		}
		counted[i] = true
		for j := i + 1; j < len(lines); j++ {
			if trimmed := strings.TrimSpace(lines[j]); trimmed == "" || strings.HasPrefix(trimmed, "```") {
				continue
			}
			counted[i] = !counted[j]
			break
		}
	}
	return counted
}

// fencedVerdictStatement reports whether a fenced, lower-cased line states a
// verdict: anywhere in it, a verdict mention (identifier letters may follow,
// as in "verdicts" or "verdict_text") is followed by ":", "=", a spaced "-",
// a dash, an arrow, a spaced "(" or " is", and a value, as in "VERDICT:
// approve", "Overall verdict: needs work", "Verdict - needs work", "Verdict
// → needs work", "Verdict (needs work)" or "My verdict is: needs work".
// Only code-shaped forms are excluded (fencedVerdictCode): the operators
// ":=", "==", "=>", "->", "-=" and "--"; a joined "-" ("verdict-free") or
// "(" (a call such as "verdict(x)"); a comparison after "is" ("verdict is
// None", "if verdict is x:"); and after "=", a dash, an arrow, "(" or "is" a
// missing value, a value that is a call or a parenthesis ("check(x)",
// "Verdict.of(x);") or a single token closed by ";" ("verdict = x;").
// Whatever follows a colon counts, nothing and "::" included, as it always
// did: "Overall verdict:" may introduce a value on the next line.
func fencedVerdictStatement(line string) bool {
	runes := verdictRunes(line)
	for i := 0; i+len(verdictWord) <= len(runes); i++ {
		if !verdictAt(runes, i) {
			continue
		}
		rest := runes[i+len(verdictWord):]
		for len(rest) > 0 && (rest[0] == '_' || rest[0] <= unicode.MaxASCII && (unicode.IsLetter(rest[0]) || unicode.IsDigit(rest[0]))) {
			rest = rest[1:]
		}
		m := fencedVerdictSeparator.FindStringSubmatch(string(rest))
		if m == nil || fencedVerdictCode(m[1], m[2], m[3]) {
			continue
		}
		return true
	}
	return false
}

// fencedVerdictSeparator splits what follows a fenced verdict mention into
// decoration, separator (longest operator first) and the rest of the line.
var fencedVerdictSeparator = regexp.MustCompile("^([\\s*_`\"']*)(:=|==|=>|->|-=|--|:|=|-|—|–|→|\\(|is\\b[\\s*_`]*:?)(.*)$")

var (
	fencedValueCall  = regexp.MustCompile(`^(\(|[\w.$]+\s*\()`)
	fencedValueToken = regexp.MustCompile("^[\\w.$\"'`<>\\[\\]]+\\s*;")
	// fencedValueIsCode is what follows "is" in a comparison, not a value.
	fencedValueIsCode = regexp.MustCompile(`^(not\s+)?(none|null|nil|true|false|undefined)\b|[:{]$`)
)

func fencedVerdictCode(before, separator, value string) bool {
	switch separator {
	case ":=", "==", "=>", "->", "-=", "--":
		return true
	case "-":
		// "verdict-free" is a word, "verdict - needs work" a statement.
		if !strings.ContainsAny(before, " \t") && !strings.HasPrefix(value, " ") && !strings.HasPrefix(value, "\t") {
			return true
		}
	case "(":
		// "verdict(x)" is a call, "Verdict (needs work)" a statement.
		if !strings.ContainsAny(before, " \t") {
			return true
		}
	}
	if strings.HasPrefix(separator, "is") {
		// A comparison such as "verdict is None" or "if verdict is
		// not null:" is code.
		if fencedValueIsCode.MatchString(strings.TrimSpace(value)) {
			return true
		}
	}
	value = strings.TrimLeft(value, " \t*_`\"'")
	if separator == ":" {
		// Whatever follows a colon is a value, nothing included:
		// "Overall verdict:" may introduce one on the next line.
		return false
	}
	return strings.TrimSpace(value) == "" || fencedValueCall.MatchString(value) || fencedValueToken.MatchString(value)
}

const verdictWord = "verdict"

// verdictMention reports whether a lower-cased line names a verdict
// (verdictAt): full-width letters count as their ASCII forms, invisible
// format characters and combining marks in between are ignored, and
// homoglyphs stand in for letters, so prose in another script is not a
// verdict but a word spelled in look-alike letters is.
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

// verdictAt reports whether "verdict" starts at runes[i]. A mismatched
// ASCII character never matches. Every other letter is either a known
// look-alike of the expected letter (confusables, such as Cyrillic е for e)
// or an unknown non-ASCII letter. Up to three non-ASCII letters of any kind
// match, as before; beyond that the word still matches when at most one is
// unknown, so "vеrԁісt" (five Cyrillic look-alikes) is a verdict while
// "вердикт" is not.
func verdictAt(runes []rune, i int) bool {
	if i+len(verdictWord) > len(runes) {
		return false
	}
	lookalike, unknown := 0, 0
	for j := 0; j < len(verdictWord); j++ {
		r := runes[i+j]
		switch {
		case r == rune(verdictWord[j]):
		case r <= unicode.MaxASCII || !unicode.IsLetter(r):
			return false
		case confusables[r] == rune(verdictWord[j]):
			lookalike++
		default:
			unknown++
		}
	}
	return lookalike+unknown <= 3 || unknown <= 1
}

// confusables maps lower-case non-ASCII letters to the ASCII letter they
// render like (Cyrillic, Greek, Latin small capitals and variants).
var confusables = map[rune]rune{
	'а': 'a', 'α': 'a', 'ɑ': 'a', 'ᴀ': 'a',
	'ϲ': 'c', 'с': 'c', 'ᴄ': 'c',
	'ԁ': 'd',
	'е': 'e', 'ҽ': 'e', 'ᴇ': 'e', 'ε': 'e', 'ϵ': 'e', 'Ε': 'e',
	'ɡ': 'g',
	'һ': 'h',
	'і': 'i', 'ı': 'i', 'ι': 'i', 'ɪ': 'i',
	'ј': 'j',
	'κ': 'k', 'к': 'k', 'ᴋ': 'k',
	'ӏ': 'l',
	'ο': 'o', 'Ο': 'o', 'ό': 'o', 'ὸ': 'o', 'о': 'o', 'ᴏ': 'o', 'ᴼ': 'o', 'ᵒ': 'o',
	'р': 'p', 'ρ': 'p', 'ᴘ': 'p',
	'ԛ': 'q',
	'ʀ': 'r', 'ᴿ': 'r', 'ʳ': 'r',
	'ѕ': 's',
	'т': 't', 'τ': 't', 'ᴛ': 't',
	'υ': 'u', 'ᴜ': 'u',
	'ν': 'v', 'ѵ': 'v', 'ᴠ': 'v',
	'ԝ': 'w', 'ᴡ': 'w',
	'х': 'x', 'χ': 'x',
	'у': 'y', 'ү': 'y',
	'ᴢ': 'z',
}

// foldConfusables prepares lower-cased text for the negative wording scan:
// verdictRunes, then every known look-alike letter as its ASCII form, so
// "I rеject" with a Cyrillic е reads "i reject".
func foldConfusables(text string) string {
	runes := verdictRunes(text)
	for i, r := range runes {
		if ascii, ok := confusables[r]; ok {
			runes[i] = ascii
		}
	}
	return string(runes)
}

// htmlOutsideFences reports whether a line outside the fenced bodies starts
// with "<" or holds "<!--". An HTML block or comment changes where a
// renderer sees fences (a fence line inside it is HTML), so fencedLines'
// pairing can no longer be trusted and no fenced body is skipped.
func htmlOutsideFences(lines []string, fenced []bool) bool {
	for i, line := range lines {
		if !fenced[i] && (strings.HasPrefix(strings.TrimLeft(line, " \t"), "<") || strings.Contains(line, "<!--")) {
			return true
		}
	}
	return false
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
	// (are) required or needed, reject, deny/denied, block, not approve(d) and its
	// contractions (don't, can't, won't approve), must (be) fix(ed), need(s)
	// to be fixed, need(s) (more/some) work, and do not / don't merge.
	negativeVerdict = regexp.MustCompile(`request[\s_\-/]*(ed[\s_\-/]*)?change|change[sd]?[\s_\-/]*requested|changes?[\s_\-/]+((are|is)[\s_\-/]+)?(required|needed)|reject|\bden(y|ied|ial)|block|not[\s_\-/]*approv|n['’]t[\s_\-/]*approv|must[\s_\-/]+(be[\s_\-/]+)?fix|needs?[\s_\-/]+to[\s_\-/]+be[\s_\-/]+fixed|needs?[\s_\-/]+(more[\s_\-/]+|some[\s_\-/]+)?work(ing)?([^a-z]|$)|do[\s_\-/]*not[\s_\-/]*merge|don['’]t[\s_\-/]*merge`)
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
	return noToolTurnPayload(raw, ReviewFinalTurnNote)
}

// forcedVerdictPayload is the forced verdict request: the request already
// sent for the turn, as a last turn (finalReviewTurnPayload) with
// ReviewForcedVerdictNote instead of ReviewFinalTurnNote.
func forcedVerdictPayload(sent []byte) ([]byte, error) {
	return noToolTurnPayload(sent, ReviewForcedVerdictNote)
}

func noToolTurnPayload(raw []byte, text string) ([]byte, error) {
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
	}{"user", text})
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
