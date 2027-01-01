package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// authorshipJSON is a GraphQL answer for issue 3 of example/project with
// the given body JSON (already encoded), lastEditedAt, author and editor.
func authorshipJSON(body, edited, author, editor string) string {
	return `{"data":{"repository":{"nameWithOwner":"example/project","issue":{"number":3,"databaseId":7,"body":` + body +
		`,"updatedAt":"2026-01-01T00:00:00Z","lastEditedAt":` + edited + `,"author":` + author + `,"editor":` + editor + `}}}}`
}

const userAuthor = `{"__typename":"User","databaseId":42}`

func TestAuthorshipSendsTheFixedQueryAndReadsTheFacts(t *testing.T) {
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var request struct {
			Query     string
			Variables map[string]any
		}
		if r.Method != http.MethodPost || r.URL.Path != "/graphql" || r.Header.Get("Authorization") != "Bearer "+fixtureCredential().Token || json.Unmarshal(raw, &request) != nil ||
			request.Query != authorshipQuery || request.Variables["owner"] != "example" || request.Variables["name"] != "project" || request.Variables["number"] != float64(3) || len(request.Variables) != 3 {
			t.Error("authorship request is not the fixed query", r.Method, r.URL.Path, string(raw))
		}
		fmt.Fprint(w, authorshipJSON(`"test"`, `"2026-01-01T00:00:00Z"`, userAuthor, `{"__typename":"Bot"}`))
	})
	a, err := c.Authorship(context.Background(), 3)
	if err != nil {
		t.Fatal(err)
	}
	edited := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if a.Number != 3 || a.DatabaseID != 7 || a.Body != "test" || !a.UpdatedAt.Equal(edited) || a.LastEditedAt == nil || !a.LastEditedAt.Equal(edited) ||
		a.Author == nil || *a.Author != (Account{Type: "User", DatabaseID: 42}) || a.Editor == nil || *a.Editor != (Account{Type: "Bot"}) {
		t.Fatalf("authorship facts not read: %+v", a)
	}
}

func TestAuthorshipReturnsNullActorsForTheCallerToDecide(t *testing.T) {
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, authorshipJSON(`"test"`, `null`, `null`, `null`))
	})
	a, err := c.Authorship(context.Background(), 3)
	if err != nil || a.Author != nil || a.Editor != nil || a.LastEditedAt != nil {
		t.Fatalf("null actors not kept null: %+v %v", a, err)
	}
}

// Every incomplete or foreign answer is an invalid response, never facts.
func TestAuthorshipRefusesIncompleteAnswers(t *testing.T) {
	for name, answer := range map[string]string{
		"errors":             `{"errors":[{"type":"NOT_FOUND"}],"data":null}`,
		"errors with data":   strings.TrimSuffix(authorshipJSON(`"test"`, `null`, userAuthor, `null`), "}") + `,"errors":[{"type":"SOMETHING"}]}`,
		"null data":          `{"data":null}`,
		"null repository":    `{"data":{"repository":null}}`,
		"other repository":   strings.Replace(authorshipJSON(`"test"`, `null`, userAuthor, `null`), "example/project", "example/other", 1),
		"null issue":         `{"data":{"repository":{"nameWithOwner":"example/project","issue":null}}}`,
		"other issue":        strings.Replace(authorshipJSON(`"test"`, `null`, userAuthor, `null`), `"number":3`, `"number":4`, 1),
		"no database id":     strings.Replace(authorshipJSON(`"test"`, `null`, userAuthor, `null`), `"databaseId":7`, `"databaseId":0`, 1),
		"null body":          authorshipJSON(`null`, `null`, userAuthor, `null`),
		"no updatedAt":       strings.Replace(authorshipJSON(`"test"`, `null`, userAuthor, `null`), `"updatedAt":"2026-01-01T00:00:00Z",`, ``, 1),
		"untyped author":     authorshipJSON(`"test"`, `null`, `{"databaseId":42}`, `null`),
		"bot with an id":     authorshipJSON(`"test"`, `null`, `{"__typename":"Bot","databaseId":42}`, `null`),
		"negative user id":   authorshipJSON(`"test"`, `null`, `{"__typename":"User","databaseId":-1}`, `null`),
		"duplicate body key": strings.Replace(authorshipJSON(`"test"`, `null`, userAuthor, `null`), `"body":"test"`, `"body":"test","body":"other"`, 1),
		"malformed":          `{"data":`,
	} {
		t.Run(name, func(t *testing.T) {
			c := serverClient(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, answer) })
			if _, err := c.Authorship(context.Background(), 3); !errors.Is(err, ErrInvalidResponse) || RateLimited(err) {
				t.Fatal("incomplete authorship answer accepted", err)
			}
		})
	}
}

func TestAuthorshipResponseIsBounded(t *testing.T) {
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, authorshipJSON(`"`+strings.Repeat("x", maxAuthorshipBytes)+`"`, `null`, userAuthor, `null`))
	})
	if _, err := c.Authorship(context.Background(), 3); !errors.Is(err, ErrBound) {
		t.Fatal("oversized authorship answer accepted", err)
	}
}

// A rate limit, primary or secondary, REST or GraphQL, is classified as
// one, with the floor GitHub asks for on a fixed clock; a plain 403 or a 5xx
// is not, and a GraphQL read is never repeated.
func TestRateLimitsAreClassifiedWithTheirReset(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	reset := strconv.FormatInt(now.Add(17*time.Minute).Unix(), 10)
	for _, tc := range []struct {
		name    string
		status  int
		headers map[string]string
		body    string
		limited bool
		delay   time.Duration
	}{
		{"primary 403", 403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, "", true, 17 * time.Minute},
		{"primary 429", 429, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, "", true, 17 * time.Minute},
		{"secondary", 403, map[string]string{"Retry-After": "120"}, "", true, 2 * time.Minute},
		{"graphql RATE_LIMITED", 200, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, `{"errors":[{"type":"RATE_LIMITED"}],"data":null}`, true, 17 * time.Minute},
		{"no headers", 429, nil, "", true, time.Minute},
		{"permission 403", 403, nil, `{"message":"Resource not accessible by integration"}`, false, time.Minute},
		{"secondary 403 without headers", 403, nil, `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`, true, time.Minute},
		{"5xx", 502, nil, "", false, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			c.now = func() time.Time { return now }
			_, err := c.Authorship(context.Background(), 3)
			var api *APIError
			if !errors.As(err, &api) || RateLimited(err) != tc.limited || api.RetryAfter != tc.delay || calls != 1 {
				t.Fatalf("rate limit misclassified: %v %+v calls=%d", err, api, calls)
			}
			if tc.status == 200 {
				return
			}
			noRetryPause(t)
			calls = 0
			if _, err := c.Issue(context.Background(), 3); !errors.As(err, &api) || RateLimited(err) != tc.limited || api.RetryAfter != tc.delay {
				t.Fatalf("REST rate limit misclassified: %v %+v", err, api)
			}
		})
	}
}

// The REST and GraphQL bodies of one issue decode to the same string: CRLF
// line endings, a no-break space, non-ASCII text, <>& escaped by one encoder
// and literal in the other, and a trailing newline (design v1.2, L1: the
// comparison is byte for byte, with no normalization).
func TestRESTAndGraphQLBodiesDecodeEqual(t *testing.T) {
	rest := `{"id":7,"number":3,"title":"fixture issue","body":"Advisory\r\n> m: CVE-2022-22965 critical über <b>&\r\n","state":"open","user":{"id":42,"login":"fixture"},"labels":[],"updated_at":"2026-01-01T00:00:00Z"}`
	graphql := authorshipJSON(`"Advisory\r\n> m: CVE-2022-22965 critical`+" über <b>&"+`\r\n"`, `null`, userAuthor, `null`)
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/graphql" {
			fmt.Fprint(w, graphql)
			return
		}
		fmt.Fprint(w, rest)
	})
	issue, err := c.Issue(context.Background(), 3)
	if err != nil {
		t.Fatal(err)
	}
	a, err := c.Authorship(context.Background(), 3)
	if err != nil {
		t.Fatal(err)
	}
	if issue.Body != a.Body || !strings.HasSuffix(a.Body, "\r\n") || !strings.Contains(a.Body, " über <b>&") {
		t.Fatalf("REST and GraphQL bodies differ: %q %q", issue.Body, a.Body)
	}
}

func TestLabelEventMustBeTheAuthorizingEvent(t *testing.T) {
	event := `{"id":9,"event":"labeled","actor":{"id":42,"login":"fixture","type":"User"},"label":{"name":"ready"},"created_at":"2026-01-01T00:00:05Z","issue":{"number":3}}`
	c := serverClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/example/project/issues/events/9" {
			t.Error("label event read is not the fixed route", r.URL.Path)
		}
		fmt.Fprint(w, event)
	})
	got, err := c.LabelEvent(context.Background(), 3, 9, "ready", 42)
	if err != nil || got.ID != 9 || got.ActorType != "User" || !got.CreatedAt.Equal(time.Date(2026, 1, 1, 0, 0, 5, 0, time.UTC)) {
		t.Fatalf("label event not read: %+v %v", got, err)
	}
	original := event
	for name, mutated := range map[string]string{
		"other id":      strings.Replace(event, `"id":9`, `"id":8`, 1),
		"unlabeled":     strings.Replace(event, `"labeled"`, `"unlabeled"`, 1),
		"other label":   strings.Replace(event, `"name":"ready"`, `"name":"other"`, 1),
		"other actor":   strings.Replace(event, `"id":42`, `"id":43`, 1),
		"other issue":   strings.Replace(event, `"number":3`, `"number":4`, 1),
		"no issue":      strings.Replace(event, `,"issue":{"number":3}`, ``, 1),
		"no timestamp":  strings.Replace(event, `"created_at":"2026-01-01T00:00:05Z",`, ``, 1),
		"no actor type": strings.Replace(event, `,"type":"User"`, ``, 1),
		"unknown type":  strings.Replace(event, `"type":"User"`, `"type":"Robot"`, 1),
	} {
		event = mutated
		if _, err := c.LabelEvent(context.Background(), 3, 9, "ready", 42); !errors.Is(err, ErrInvalidResponse) {
			t.Fatal(name, "accepted", err)
		}
	}
	event = strings.Replace(original, `"type":"User"`, `"type":"Bot"`, 1)
	if got, err := c.LabelEvent(context.Background(), 3, 9, "ready", 42); err != nil || got.ActorType != "Bot" {
		t.Fatal("a Bot labeler's event not read with its type", got, err)
	}
}
