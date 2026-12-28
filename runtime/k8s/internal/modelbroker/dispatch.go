package modelbroker

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/executor"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/intake"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

var (
	ErrRejected   = errors.New("model dispatch binding or profile rejected")
	ErrNotClaimed = errors.New("model dispatch has no new committed claim")
	ErrUncertain  = errors.New("model dispatch or handoff outcome is uncertain")
	ErrStorage    = errors.New("model dispatch storage unavailable")
)

// Publisher is a trusted, bounded controller capability. It must check the
// actual Pod UID and confirm exclusive publication of these exact bytes through
// the mailbox helper, respecting ctx. It must never execute repository code.
// A worker-supplied callback or a successful socket write is not this capability.
type Publisher interface {
	Publish(context.Context, modelmailbox.Envelope) error
}

// CurrentAuthority is a trusted controller capability, never model or issue
// content. It must revalidate current signed execution ownership/configuration
// and return its nonrenewable deadline. Ledger scope alone is not authority.
// Implementations must honor ctx; the broker does not sandbox callbacks.
type CurrentAuthority interface {
	Authorize(context.Context, store.ModelScope) (time.Time, error)
}

type Dispatcher struct {
	DB        *store.DB
	Provider  *Provider
	Mailbox   Publisher
	Authority CurrentAuthority
}
type Result struct {
	Call                                store.ModelCallRef
	Outcome, FailureStage               string
	DispatchAttempted, HandoffConfirmed bool
	// TruncatedTurn: the model's answer was cut at its token limit and the
	// fixed truncated turn (modelmailbox.TruncatedTurn) was handed to the
	// engine in its place, within MaxTruncatedTurns (issue #1846).
	TruncatedTurn bool
}

// MaxTruncatedTurns bounds the truncated turns one generation allocation is
// handed (issue #1846). An answer the upstream cut at its token limit
// (ErrAnswerTruncated) is completed with the fixed, content-free truncated
// turn and handed to the engine as an ordinary response, so the engine can
// answer again in smaller steps, while the allocation has handed fewer than
// this; the next one stops the generation as answer-truncated. Small on
// purpose: each turn spends one of the allocation's model calls, and a model
// that keeps writing past its token limit will not converge.
const MaxTruncatedTurns = 2

// staleEvidenceRetry is the pause between checks while current authority is
// refused only because its issue evidence is stale.
var staleEvidenceRetry = 3 * time.Second

// minimumProviderTime is the provider time the broker keeps before a call is
// reserved or dispatched: 30 seconds, the provider's default completion
// timeout and the smallest one an installation may select. It is fixed rather
// than the gateway's configured timeout, which is a maximum: a fast model
// answers well within it, and using it as a minimum would refuse most calls.
// A request with less left (for example one that aged in the mailbox while
// authority waited for fresh evidence) is refused before reservation, and a
// stale-evidence wait that would leave less refuses instead of reserving or
// claiming a call that cannot be answered in time.
const minimumProviderTime = 30 * time.Second

// authorizationBound bounds one authorization check. A wait that ends at a
// deadline less minimumProviderTime and this bound still leaves the provider
// minimumProviderTime after its last check.
const authorizationBound = 5 * time.Second

// providerReserve is the time before a deadline that a stale-evidence wait
// and the reservation keep for the last authorization check and the provider.
const providerReserve = minimumProviderTime + authorizationBound

// authorizeWaiting is authorize, except that a refusal at snapshot-stale (the
// issue evidence is unchanged but older than its window, for example after one
// incomplete intake scan) is checked again until the refusal's own bound, the
// latest useful time, the scope or ctx ends, whichever is first. Every check is
// a complete authorization; the first that is not snapshot-stale decides. When
// the wait ends the refusal keeps its snapshot-stale name. Stale evidence never
// authorizes, and a changed snapshot is refused at once by its own name.
func (d Dispatcher) authorizeWaiting(ctx context.Context, scope store.ModelScope, latest time.Time) (time.Time, error) {
	var waitUntil time.Time
	for {
		until, wait, err := d.authorizeOnce(ctx, scope)
		if err == nil || wait <= 0 {
			return until, err
		}
		if waitUntil.IsZero() {
			waitUntil = time.Now().Add(min(wait, intake.MaxEvidenceRefreshWait))
			if latest.Before(waitUntil) {
				waitUntil = latest
			}
			if scope.ExpiresAt.Before(waitUntil) {
				waitUntil = scope.ExpiresAt
			}
		}
		if !time.Now().Add(staleEvidenceRetry).Before(waitUntil) {
			return time.Time{}, err
		}
		timer := time.NewTimer(staleEvidenceRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return time.Time{}, err
		case <-timer.C:
		}
	}
}

// authorizeOnce is one bounded authorization. It also returns how long a
// snapshot-stale refusal may be waited for, as the authority bounds it; that
// is zero for every other result.
func (d Dispatcher) authorizeOnce(ctx context.Context, scope store.ModelScope) (until time.Time, wait time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, authorizationBound)
	defer cancel()
	defer func() {
		if recover() != nil {
			until, wait = time.Time{}, 0
			err = ErrRejected
		}
	}()
	until, err = d.Authority.Authorize(ctx, scope)
	switch {
	case err != nil:
		step := "authority"
		var named interface{ AuthorityStep() string }
		if errors.As(err, &named) && authorizationRefusalStage.MatchString("authorization-dispatch-"+named.AuthorityStep()) {
			step = named.AuthorityStep()
		}
		var stale interface{ EvidenceWait() time.Duration }
		if step == "snapshot-stale" && errors.As(err, &stale) {
			wait = stale.EvidenceWait()
		}
		return time.Time{}, wait, authorizationRefusal(step)
	case ctx.Err() != nil:
		return time.Time{}, 0, authorizationRefusal("deadline")
	case !until.After(time.Now()):
		return time.Time{}, 0, authorizationRefusal("claim-expired")
	case !scope.ExpiresAt.After(time.Now()):
		return time.Time{}, 0, authorizationRefusal("scope-expired")
	}
	if scope.ExpiresAt.Before(until) {
		until = scope.ExpiresAt
	}
	return until, 0, nil
}

func (d Dispatcher) abandon(ctx context.Context, ref store.ModelCallRef) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	// Failure remains uncertain. Started or unhanded completion cannot grant a
	// replay; ledger expiry/recovery remains necessary if storage is unavailable.
	_, _ = d.DB.StopModelCall(cleanup, ref)
}

// Deliver is for a future trusted controller with current signed execution
// authority. Ledger scope is necessary but does not itself confer that authority.
// It never provisions a budget/allocation, returns provider bodies to a caller,
// replays an uncertain call or interprets generated tools as control-plane work.
func (d Dispatcher) Deliver(ctx context.Context, allocation string, profileRaw []byte, request modelmailbox.Envelope) (result Result, err error) {
	stage := "configuration"
	defer func() {
		if err != nil {
			result.FailureStage = SafeFailureStage(stage)
		}
	}()
	if d.DB == nil || d.Provider == nil || d.Mailbox == nil || d.Authority == nil {
		return result, ErrRejected
	}
	// A request no call can admit is named apart from configuration: the
	// same bytes are refused every time, before anything is read or reserved.
	if len(request.Payload) > modelmailbox.MaxRequestBytes {
		stage = "request-too-large"
		return result, ErrRejected
	}
	if len(request.Payload) == 0 || len(profileRaw) == 0 || len(profileRaw) > executor.MaxProfileBytes {
		return result, ErrRejected
	}
	// Own the exact bytes before validation/reservation; caller-owned slices must
	// not be substituted between a committed claim and the provider request.
	request.Payload = append([]byte(nil), request.Payload...)
	profileRaw = append([]byte(nil), profileRaw...)
	stage = "scope"
	scope, err := d.DB.ReadModelScope(ctx, allocation)
	if err != nil {
		return result, ErrStorage
	}
	stage = "request-binding"
	profile, err := executor.ParseProfile(profileRaw, scope.PolicyDigest)
	identity := modelmailbox.Identity{Attempt: fmt.Sprintf("%s-%d", scope.WorkItem, scope.Attempt), PodUID: scope.PodUID}
	if err != nil || profile.Model != scope.Model || request.Validate(identity, "request") != nil || (modelmailbox.RequestLimits{Model: profile.Model, MaxTokens: profile.MaxTokens}).Validate(request.Payload) != nil {
		return result, ErrRejected
	}
	stage = "authorization-reservation"
	mailboxDeadline := time.UnixMilli(request.ExpiresAt).Add(-15 * time.Second)
	until, err := d.authorizeWaiting(ctx, scope, mailboxDeadline.Add(-providerReserve))
	if err != nil {
		stage = refusedStage(stage, err)
		return result, ErrRejected
	}
	// A request that aged in the mailbox (for example while the generation
	// loop waited for fresh issue evidence) is refused before anything is
	// reserved when the provider would be left less than minimumProviderTime.
	stage = "provider-time"
	if time.Until(mailboxDeadline) < providerReserve {
		return result, ErrRejected
	}
	ctx, cancelAuthority := context.WithDeadline(ctx, until)
	defer cancelAuthority()
	// Retain the deterministic reference even if COMMIT succeeds but its reply
	// is lost. No database error proves that reservation or claim rolled back.
	ref := store.ModelCallRef{AllocationID: allocation, PodUID: scope.PodUID, Sequence: int(request.Sequence), RequestSHA256: modelmailbox.Digest(request.Payload)}
	result.Call = ref
	stage = "reservation"
	decision, err := d.DB.ReserveModelCallWithin(ctx, allocation, scope.PodUID, int(request.Sequence), request.Payload, profile.CallWindow())
	if err != nil {
		// A deterministic refusal (store.ModelRefusal) reserved nothing and
		// no retry of these bytes can pass, so it is rejected by its reason
		// (reservation-request-too-large, reservation-model-policy). Any
		// other error may have committed and stays uncertain.
		if reason := store.ModelRefusalReason(err); reason != "" {
			stage = "reservation-" + reason
			return result, ErrRejected
		}
		d.abandon(ctx, ref)
		return result, ErrUncertain
	}
	if decision.Reason != "reserved" && decision.Reason != "existing" {
		result.Outcome = decision.Reason
		// The ledger's own bounded decision names the stop, for example
		// reservation-budget-exhausted; an unexpected one keeps reservation.
		if reservationRefusalStage.MatchString("reservation-" + decision.Reason) {
			stage = "reservation-" + decision.Reason
		}
		return result, ErrNotClaimed
	}
	ref = decision.Call.ModelCallRef
	result.Call = ref
	if decision.Call.State == "completed" && decision.Call.ResponseHandedOff {
		result.Outcome = "already-handed-off"
		result.HandoffConfirmed = true
		return result, nil
	}
	stage = "claim"
	claim, err := d.DB.ClaimModelCall(ctx, ref)
	if err != nil {
		d.abandon(ctx, ref)
		return result, ErrUncertain
	}
	if !claim.Invoke {
		result.Outcome = claim.Reason
		return result, ErrNotClaimed
	}
	stage = "authorization-dispatch"
	// A stale-evidence wait leaves the last check and the provider
	// providerReserve before the call's own deadline below.
	callDeadline := claim.Call.ExpiresAt.Add(-15 * time.Second)
	if mailboxDeadline.Before(callDeadline) {
		callDeadline = mailboxDeadline
	}
	until, err = d.authorizeWaiting(ctx, scope, callDeadline.Add(-providerReserve))
	if err != nil {
		stage = refusedStage(stage, err)
		d.abandon(ctx, ref)
		return result, ErrUncertain
	}
	currentCtx, stopAuthority := context.WithDeadline(ctx, until)
	defer stopAuthority()
	ctx = currentCtx
	stage = "deadline"
	deadline := callDeadline
	if profileDeadline := time.Now().Add(time.Duration(profile.MaxSeconds) * time.Second); profileDeadline.Before(deadline) {
		deadline = profileDeadline
	}
	if !time.Now().Before(deadline) || ctx.Err() != nil {
		d.abandon(ctx, ref)
		return result, ErrUncertain
	}
	callCtx, stopCall := context.WithDeadline(ctx, deadline)
	result.DispatchAttempted = true
	stage = "provider"
	response, err := d.Provider.observedInvoke(callCtx, "generator", request.Payload, claim.Call.ResponseLimit)
	stopCall()
	if err != nil {
		stage = generatorCallStage(err)
		if !errors.Is(err, ErrAnswerTruncated) || !d.truncatedTurnLeft(ctx, ref) {
			d.abandon(ctx, ref)
			return result, ErrUncertain
		}
		// A cut answer within the budget: the call completes with the fixed
		// truncated turn instead, through the same commit, publication and
		// acknowledgement as any answer (issue #1846). Nothing is re-sent.
		response = modelmailbox.TruncatedTurn()
		result.TruncatedTurn = true
	}
	stage = "completion-commit"
	completed, err := d.DB.FinishModelCall(ctx, ref, 200, response)
	if err != nil || completed.Reason != "completed" || completed.Call.State != "completed" {
		d.abandon(ctx, ref)
		return result, ErrUncertain
	}
	responseDigest := modelmailbox.Digest(response)
	reply := request
	reply.Kind = "response"
	reply.Status = 200
	reply.Payload = append([]byte(nil), response...)
	stage = "response-envelope"
	if reply.Validate(identity, "response") != nil {
		d.abandon(ctx, ref)
		return result, ErrUncertain
	}
	stage = "authorization-publication"
	// A stale-evidence wait leaves the publication's first attempts (10
	// seconds) before the mailbox stops waiting; a repeated pod observation
	// then has no room and is not made (see PublicationBound).
	until, err = d.authorizeWaiting(ctx, scope, time.UnixMilli(request.ExpiresAt).Add(-10*time.Second))
	if err != nil {
		stage = refusedStage(stage, err)
		d.abandon(ctx, ref)
		return result, ErrUncertain
	}
	// Never publish after the mailbox stopped waiting: SCC has already seen a
	// failure (and may retry), so a late handoff would never be received. The
	// mailbox still rejects expired replies itself (clocks may differ).
	if mailboxEnd := time.UnixMilli(request.ExpiresAt); mailboxEnd.Before(until) {
		until = mailboxEnd
	}
	if !time.Now().Before(until) {
		stage = "publication-expired"
		d.abandon(ctx, ref)
		return result, ErrUncertain
	}
	publicationCtx, stopPublicationAuthority := context.WithDeadline(ctx, until)
	defer stopPublicationAuthority()
	publishCtx, stopPublish := context.WithTimeout(publicationCtx, PublicationBound)
	stage = "publication"
	err = d.Mailbox.Publish(publishCtx, reply)
	stopPublish()
	if err != nil || modelmailbox.Digest(reply.Payload) != responseDigest {
		var diagnostic interface{ PublicationStage() string }
		if errors.As(err, &diagnostic) {
			stage = "publication-" + safePublicationStage(diagnostic.PublicationStage())
		}
		// The worker had already exited, for example killed (124) when its run
		// budget ended while this call was in flight: name its exit code.
		var exited interface{ WorkerExitCode() (int32, bool) }
		if errors.As(err, &exited) {
			if code, ok := exited.WorkerExitCode(); ok {
				stage = fmt.Sprintf("publication-worker-exit-%d", code)
			}
		}
		if modelmailbox.Digest(reply.Payload) != responseDigest {
			stage = "publication-response-mutation"
		}
		d.abandon(ctx, ref)
		return result, ErrUncertain
	}
	ackCtx, stopAck := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	stage = "acknowledgement"
	ack, err := d.DB.AcknowledgeModelResponse(ackCtx, ref, responseDigest, 200, len(response))
	stopAck()
	if err != nil || !ack.Call.ResponseHandedOff || (ack.Reason != "handed-off" && ack.Reason != "existing") {
		d.abandon(ctx, ref)
		return result, ErrUncertain
	}
	result.Outcome = "handed-off"
	result.HandoffConfirmed = true
	return result, nil
}

// truncatedTurnLeft reports whether ref's allocation has handed fewer than
// MaxTruncatedTurns truncated turns, counted in the durable ledger by their
// fixed digest. A count it cannot read is no turn left (fail closed: the
// generation stops as answer-truncated, as past the budget).
func (d Dispatcher) truncatedTurnLeft(ctx context.Context, ref store.ModelCallRef) bool {
	used, err := d.DB.CountModelResponses(ctx, ref.AllocationID, modelmailbox.TruncatedTurnDigest)
	return err == nil && used < MaxTruncatedTurns
}

// generatorCallStage names a failed generator call's stop. The call is
// abandoned like any failed call either way, so the generation's candidate
// is still salvaged (ModelFailureStage).
func generatorCallStage(err error) string {
	switch {
	// Not the provider's (issue #1747): the gateway refused the call before
	// forwarding it, or the request never reached the gateway, so no model
	// call was made and the gateway logged no failed one.
	case errors.Is(err, ErrGatewayRefused), errors.Is(err, ErrGatewayUnreached):
		return "gateway"
	// Named apart from any other provider failure (issue #1015): the
	// request does not fit the upstream.
	case errors.Is(err, ErrUpstreamRequestTooLarge):
		return "provider-request-too-large"
	// Named apart too (issue #1634): the provider rate-limited the call past
	// the gateway's retry window, with time still left.
	case errors.Is(err, ErrUpstreamRateLimited):
		return "provider-rate-limited"
	// Named apart too (issue #1846): the model's answer was cut at its token
	// limit, and the generation had no truncated turn left (or the call is
	// handed one, and the stage is then unused).
	case errors.Is(err, ErrAnswerTruncated):
		return "answer-truncated"
	}
	return "provider"
}

// PublicationBound bounds one mailbox publication (Publisher.Publish): the
// pod observation before it (one 5-second GET) and its repeats after a
// transient failure, the respond exchange (5 s), the observation after it
// (5 s) and the pauses between attempts. The executor transport starts
// another before-observation attempt while its 3-second retry window lasts
// or until three attempts were made, so a quick failure can repeat several
// times, and only while at least 15.25 s remain for the new attempt, the
// pause and the 10 s the exchange and the after-observation keep, so with
// the 5-second bound used before #1016 it never could: one slow or refused
// pod GET right after a completed model call stopped the call uncertain
// (model-publication-before-observation). The bound never extends a
// publication past the mailbox window or the current authority (until); a
// call that ran to the broker's cut-off (the window end minus 15 s) has
// 15 s left and gets no repeat. A publication that succeeds early returns
// as early as before.
const PublicationBound = 21 * time.Second

// SafeFailureStage is an allowlist, never exception text, provider output,
// request content or a command. It can safely be emitted by the controller.
func SafeFailureStage(stage string) string {
	switch stage {
	case "configuration", "request-too-large", "scope", "request-binding", "authorization-reservation", "provider-time", "reservation", "claim", "authorization-dispatch", "deadline", "provider", "provider-request-too-large", "provider-rate-limited", "answer-truncated", "gateway", "completion-commit", "response-envelope", "authorization-publication", "publication", "acknowledgement", "publication-envelope", "publication-encoding", "publication-before-observation", "publication-before-observation-unavailable", "publication-helper-transport", "publication-helper-exit", "publication-receipt", "publication-after-observation", "publication-response-mutation", "publication-expired", "publication-unknown":
		return stage
	}
	if publicationWorkerExit.MatchString(stage) || publicationHelperExit.MatchString(stage) || authorizationRefusalStage.MatchString(stage) || reservationRefusalStage.MatchString(stage) {
		return stage
	}
	return "unknown"
}

// ModelFailureStage reports a failed model call whose generation may still be
// salvaged (#1054): the provider call failed or exceeded its deadline
// ("provider": a gateway deadline, a backend failure after the gateway's
// own retry, or a forwarded call the broker gave up on, which the gateway
// logs as abandoned; "provider-request-too-large" when the gateway answered
// that the request does not fit the upstream, issue #1015;
// "provider-rate-limited" when the upstream still answered 429 once the
// gateway's retry window or the call's budget was spent, issue #1634;
// "answer-truncated" when the model's answer was cut at its token limit and
// the generation had no truncated turn left, issue #1846), the
// call never reached the model provider ("gateway": the gateway refused it
// before forwarding it, or the request was never written to the gateway,
// issue #1747), or the call's deadline left no time to dispatch it
// ("deadline"). In each the broker abandoned the
// call before any response existed, so nothing is, or ever will be,
// published to the worker for it.
// Every other stop (authorization, reservation, storage, any publication
// step, where a response may already have reached the worker) is not.
// Deliver still stops uncertain either way; this names only which stops the
// controller may follow by ending the worker and exporting its workspace.
func ModelFailureStage(stage string) bool {
	return stage == "provider" || stage == "provider-request-too-large" || stage == "provider-rate-limited" || stage == "answer-truncated" || stage == "gateway" || stage == "deadline"
}

// A bounded container exit code (0-255), without leading zeros.
var publicationWorkerExit = regexp.MustCompile(`^publication-worker-exit-(0|[1-9][0-9]?|1[0-9][0-9]|2[0-4][0-9]|25[0-5])$`)

// A bounded nonzero exit code (1-255) of the mailbox publication helper.
var publicationHelperExit = regexp.MustCompile(`^publication-helper-exit-([1-9][0-9]?|1[0-9][0-9]|2[0-4][0-9]|25[0-5])$`)

// authorizationRefusal names the bounded check that refused current authority
// before a model call step. It unwraps to ErrRejected.
type authorizationRefusal string

func (e authorizationRefusal) Error() string { return "model call authorization refused" }
func (e authorizationRefusal) Unwrap() error { return ErrRejected }

func refusedStage(stage string, err error) string {
	var refused authorizationRefusal
	if errors.As(err, &refused) {
		return stage + "-" + string(refused)
	}
	return stage
}

// The refusal steps of Dispatcher.authorize and the execution lifecycle's
// Authorize; any other text stays unknown.
var authorizationRefusalStage = regexp.MustCompile(`^authorization-(reservation|dispatch|publication)-(authority|deadline|claim-expired|scope-expired|busy|stopped|scope|panic|phase|model-proof|model-policy|prepared|binding|claim|claim-read|inputs|record|repair|external-review|snapshot|snapshot-stale|reload|manifest|context-pack)$`)

// reservationRefusalStage names a reservation that was refused rather than
// uncertain: a deterministic store.ModelRefusal (request-too-large,
// model-policy, budget-exhausted) or a committed ledger decision that
// reserved nothing. A bare "reservation" stays the uncertain storage outcome.
var reservationRefusalStage = regexp.MustCompile(`^reservation-(request-too-large|model-policy|budget-exhausted|pod-mismatch|model-mismatch|inactive|replay-mismatch|response-handoff-pending|sequence-mismatch|pending)$`)

func safePublicationStage(stage string) string {
	switch stage {
	case "envelope", "encoding", "before-observation", "before-observation-unavailable", "helper-transport", "helper-exit", "receipt", "after-observation":
		return stage
	}
	if publicationHelperExit.MatchString("publication-" + stage) {
		return stage
	}
	return "unknown"
}
