package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
)

// The authorship reads of the dependency disposition gate (issue #1732 stage
// 3 part 2b): who wrote and who last edited an issue body, and when its
// authorizing label was applied. The intake reads them only for an eligible
// issue whose body carries a reported finding, with the gate on, between the
// two REST reads of its snapshot.

// Account is the GraphQL actor of an issue's author or last editor: its
// __typename (User, Bot, Mannequin, ...) and, for a User, its databaseId (the
// REST user id). A nil *Account is a null actor.
type Account struct {
	Type       string
	DatabaseID int64
}

// Authorship is one GraphQL read of an issue: its identity, raw body,
// updatedAt, lastEditedAt (nil when the body was never edited), author and
// last editor.
type Authorship struct {
	Number       int
	DatabaseID   int64
	Body         string
	UpdatedAt    time.Time
	LastEditedAt *time.Time
	Author       *Account
	Editor       *Account
}

// authorshipQuery is the one fixed read: variables only, never a mutation.
const authorshipQuery = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){nameWithOwner issue(number:$number){number databaseId body updatedAt lastEditedAt author{__typename ... on User{databaseId}} editor{__typename ... on User{databaseId}}}}}`

// maxAuthorshipBytes bounds an authorship response: an issue body is at most
// 128 KiB (Issue.Validate), JSON-escaped at most six bytes per byte for
// control characters, plus the fixed fields.
const maxAuthorshipBytes = 6*128*1024 + 4096

// RateLimited reports whether err is GitHub's rate limit, primary or
// secondary, on a REST or GraphQL read: every later read of the scan would
// meet the same limit, so the intake backs off the whole scan
// (APIError.RetryAfter is the floor) instead of skipping one issue.
func RateLimited(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.RateLimited
}

// rateLimitDelay is the backoff floor GitHub asks for: Retry-After (a
// secondary limit), or the primary limit's x-ratelimit-reset minus now when
// no request remains, else one minute. now is the caller's clock.
func rateLimitDelay(header http.Header, now time.Time) time.Duration {
	delay := time.Minute
	if seconds, err := strconv.ParseInt(header.Get("Retry-After"), 10, 64); err == nil && seconds > 0 && seconds <= 86400 {
		delay = time.Duration(seconds) * time.Second
	}
	if reset, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil && header.Get("X-RateLimit-Remaining") == "0" {
		until := time.Unix(reset, 0).Sub(now)
		if until > delay && until <= 24*time.Hour {
			delay = until
		}
	}
	return delay
}

// rateLimitedStatus reports a refusal that is GitHub's rate limit: 429, or
// 403 with no request remaining or with Retry-After (a secondary limit). A
// 403 without either is a permission refusal.
func rateLimitedStatus(status int, header http.Header) bool {
	return status == http.StatusTooManyRequests || (status == http.StatusForbidden && (header.Get("X-RateLimit-Remaining") == "0" || header.Get("Retry-After") != ""))
}

// secondaryLimitMessage is the documented message of GitHub's secondary
// rate limit ("You have exceeded a secondary rate limit"), which a 403 may
// carry without Retry-After.
const secondaryLimitMessage = "secondary rate limit"

// refusal is the APIError of a non-200 answer. A 403 without rate-limit
// headers is a rate limit only when its body (at most 4 KiB read, never
// kept) names the secondary rate limit; it then waits at least the
// one-minute floor.
func refusal(response *http.Response, now time.Time) *APIError {
	limited := rateLimitedStatus(response.StatusCode, response.Header)
	if !limited && response.StatusCode == http.StatusForbidden {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		limited = strings.Contains(strings.ToLower(string(body)), secondaryLimitMessage)
	}
	return &APIError{Status: response.StatusCode, RetryAfter: rateLimitDelay(response.Header, now), RateLimited: limited}
}

// clock is the client's time source for rate-limit resets (tests fix it).
func (c *Client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// accountTypes are the REST account types GitHub reports for an actor; any
// other value (or none) is an invalid response.
var accountTypes = []string{"User", "Bot", "Organization", "Mannequin"}

// LabelEvent reads one issue event by id, the authorizing labeled event the
// snapshot's LabelActor returned, for its created_at and its labeler's
// account type. It must be that event: the same id, a labeled event of label
// on issue number by actor, with a known actor type; anything else is an
// invalid response.
func (c *Client) LabelEvent(ctx context.Context, number int, id int64, label string, actor int64) (LabelEvent, error) {
	if number < 1 || id < 1 || label == "" || len(label) > 100 || actor < 1 {
		return LabelEvent{}, errors.New("invalid label event lookup")
	}
	var raw json.RawMessage
	if err := c.get(ctx, "/issues/events/"+strconv.FormatInt(id, 10), nil, &raw); err != nil {
		return LabelEvent{}, err
	}
	var event struct {
		LabelEvent
		Issue *struct {
			Number int `json:"number"`
		} `json:"issue"`
	}
	var typed struct {
		Actor *struct {
			Type string `json:"type"`
		} `json:"actor"`
	}
	if json.Unmarshal(raw, &event) != nil || json.Unmarshal(raw, &typed) != nil {
		return LabelEvent{}, ErrInvalidResponse
	}
	if event.ID != id || event.Event != "labeled" || event.Label.Name != label || event.Actor.ID != actor || event.Issue == nil || event.Issue.Number != number || event.CreatedAt.IsZero() ||
		typed.Actor == nil || !slices.Contains(accountTypes, typed.Actor.Type) {
		return LabelEvent{}, classify("label event identity mismatch", ErrInvalidResponse)
	}
	event.ActorType = typed.Actor.Type
	return event.LabelEvent, nil
}

// Authorship reads an issue's author, last editor, lastEditedAt, updatedAt
// and raw body in one fixed GraphQL query. Top-level errors, a null
// repository or issue, another repository or issue, or a response over the
// bound is an invalid response; a RATE_LIMITED error is a rate limit.
// A null author or editor is returned as nil: the caller decides it.
func (c *Client) Authorship(ctx context.Context, number int) (Authorship, error) {
	if number < 1 {
		return Authorship{}, errors.New("invalid issue number")
	}
	owner, name, _ := strings.Cut(c.repository, "/")
	request, _ := json.Marshal(map[string]any{"query": authorshipQuery, "variables": map[string]any{"owner": owner, "name": name, "number": number}})
	type account struct {
		Type       string `json:"__typename"`
		DatabaseID int64  `json:"databaseId"`
	}
	var response struct {
		Errors []struct {
			Type string `json:"type"`
		} `json:"errors"`
		Data *struct {
			Repository *struct {
				Name  string `json:"nameWithOwner"`
				Issue *struct {
					Number       int        `json:"number"`
					DatabaseID   int64      `json:"databaseId"`
					Body         *string    `json:"body"`
					UpdatedAt    time.Time  `json:"updatedAt"`
					LastEditedAt *time.Time `json:"lastEditedAt"`
					Author       *account   `json:"author"`
					Editor       *account   `json:"editor"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
	}
	header, err := c.post(ctx, "/graphql", request, maxAuthorshipBytes, &response)
	if err != nil {
		return Authorship{}, err
	}
	for _, e := range response.Errors {
		if e.Type == "RATE_LIMITED" {
			return Authorship{}, &APIError{Status: http.StatusOK, RetryAfter: rateLimitDelay(header, c.clock()), RateLimited: true}
		}
	}
	if len(response.Errors) != 0 || response.Data == nil || response.Data.Repository == nil || response.Data.Repository.Name != c.repository || response.Data.Repository.Issue == nil {
		return Authorship{}, classify("invalid authorship response", ErrInvalidResponse)
	}
	issue := response.Data.Repository.Issue
	if issue.Number != number || issue.DatabaseID <= 0 || issue.Body == nil || issue.UpdatedAt.IsZero() || (issue.LastEditedAt != nil && issue.LastEditedAt.IsZero()) {
		return Authorship{}, classify("invalid authorship response", ErrInvalidResponse)
	}
	out := Authorship{Number: issue.Number, DatabaseID: issue.DatabaseID, Body: *issue.Body, UpdatedAt: issue.UpdatedAt, LastEditedAt: issue.LastEditedAt}
	for _, a := range []struct {
		in  *account
		out **Account
	}{{issue.Author, &out.Author}, {issue.Editor, &out.Editor}} {
		if a.in == nil {
			continue
		}
		if a.in.Type == "" || len(a.in.Type) > 64 || a.in.DatabaseID < 0 || (a.in.Type != "User" && a.in.DatabaseID != 0) {
			return Authorship{}, classify("invalid authorship response", ErrInvalidResponse)
		}
		*a.out = &Account{Type: a.in.Type, DatabaseID: a.in.DatabaseID}
	}
	return out, nil
}

// post sends one fixed GraphQL query (never retried: the intake skips the
// issue on any failure but a rate limit, which backs off the scan) and
// decodes a response of at most limit bytes. It returns the response
// headers for a rate limit carried in the body.
func (c *Client) post(ctx context.Context, path string, body []byte, limit int64, out any) (http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("GitHub request unavailable")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := c.http.Do(req)
	if err != nil {
		return nil, transportClass(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, refusal(response, c.clock())
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, transportClass(err)
	}
	if int64(len(raw)) > limit {
		return nil, ErrBound
	}
	var untyped any
	if authority.DecodeStrict(raw, &untyped) != nil || json.Unmarshal(raw, out) != nil {
		return nil, ErrInvalidResponse
	}
	return response.Header, nil
}
