package mergewriter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"
)

// Supersession outcomes of Supersede.
const (
	// SupersedeClosed: the pull request was commented on and closed.
	SupersedeClosed = "closed"
	// SupersedeAlreadyClosed: a person had closed it; nothing was written.
	SupersedeAlreadyClosed = "already-closed"
	// SupersedeMergedOutside: it was merged outside; nothing was written.
	SupersedeMergedOutside = "merged-outside"
)

var (
	// ErrSupersedeNotSent: no write request was made (the observation
	// failed, the pull request is not the expected one, or the fence
	// refused). The journal returns the publication to stranded.
	ErrSupersedeNotSent = errors.New("supersession stopped before any forge write")
	// ErrSupersedeUncertain: a write request may have reached the forge and
	// its outcome is unknown or refused. The journal records it uncertain.
	ErrSupersedeUncertain = errors.New("supersession forge write outcome unknown")
)

// MaxSupersedeBody bounds the supersession comment.
const MaxSupersedeBody = 2048

// SupersedeFence is checked immediately before the first write request; an
// error stops the supersession before anything is sent.
type SupersedeFence func(context.Context) error

// Supersede closes one stranded ai-sdlc pull request of the credential's
// repository with one explanatory comment (issue #1508). It first reads the
// pull request: it must come from the expected publication branch of the
// same repository. A merged or already closed one is reported without any
// write. Otherwise, after the fence, it posts body as a comment and then
// closes the pull request: two requests, never retried; any failure after
// the first was sent is uncertain. It returns the outcome and the comment
// ID (0 when nothing was written). It never reopens, edits, merges or
// deletes anything, and never touches the branch.
func (w *Writer) Supersede(ctx context.Context, pullRequest int, branchName, body string, fence SupersedeFence) (string, int64, error) {
	if w == nil || w.http == nil || fence == nil || pullRequest < 1 || !branch.MatchString(branchName) || len(body) == 0 || len(body) > MaxSupersedeBody || !utf8.ValidString(body) {
		return "", 0, ErrSupersedeNotSent
	}
	deadline, ok := ctx.Deadline()
	if !ok || !deadline.After(time.Now()) || deadline.After(time.Now().Add(90*time.Second)) {
		return "", 0, ErrSupersedeNotSent
	}
	path := "/repos/" + w.repository + "/pulls/" + strconv.Itoa(pullRequest)
	var observed struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Merged *bool  `json:"merged"`
		Head   struct {
			Ref  string `json:"ref"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
	}
	if w.supersedeRequest(ctx, http.MethodGet, path, nil, http.StatusOK, &observed) != nil || observed.Number != pullRequest || observed.Merged == nil ||
		observed.Head.Ref != branchName || observed.Head.Repo == nil || observed.Head.Repo.FullName != w.repository || observed.Base.Repo == nil || observed.Base.Repo.FullName != w.repository {
		return "", 0, ErrSupersedeNotSent
	}
	switch {
	case *observed.Merged:
		return SupersedeMergedOutside, 0, nil
	case observed.State == "closed":
		return SupersedeAlreadyClosed, 0, nil
	case observed.State != "open":
		return "", 0, ErrSupersedeNotSent
	}
	if ctx.Err() != nil || fence(ctx) != nil {
		return "", 0, ErrSupersedeNotSent
	}
	raw, _ := json.Marshal(struct {
		Body string `json:"body"`
	}{body})
	var comment struct {
		ID int64 `json:"id"`
	}
	if w.supersedeRequest(ctx, http.MethodPost, "/repos/"+w.repository+"/issues/"+strconv.Itoa(pullRequest)+"/comments", raw, http.StatusCreated, &comment) != nil || comment.ID <= 0 {
		return "", 0, ErrSupersedeUncertain
	}
	var closed struct {
		State string `json:"state"`
	}
	if w.supersedeRequest(ctx, http.MethodPatch, path, []byte(`{"state":"closed"}`), http.StatusOK, &closed) != nil || closed.State != "closed" {
		return "", comment.ID, ErrSupersedeUncertain
	}
	return SupersedeClosed, comment.ID, nil
}

// supersedeRequest sends one request and decodes a JSON object answered
// with status. Pull request objects carry repository objects and the body,
// so the bound is wider than the merge transport's.
func (w *Writer) supersedeRequest(ctx context.Context, method, path string, body []byte, status int, out any) error {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, e := http.NewRequestWithContext(ctx, method, w.base+path, reader)
	if e != nil {
		return ErrMerge
	}
	request.GetBody = nil
	request.Close = true
	request.Header.Set("Authorization", "Bearer "+w.token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, e := w.http.Do(request)
	if e != nil {
		return ErrMerge
	}
	defer response.Body.Close()
	const limit = 512 * 1024
	if response.StatusCode != status || response.Header.Get("Content-Encoding") != "" {
		return ErrMerge
	}
	raw, e := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if e != nil || len(raw) == 0 || len(raw) > limit || !utf8.Valid(raw) || ctx.Err() != nil {
		return ErrMerge
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil || json.Unmarshal(raw, out) != nil {
		return ErrMerge
	}
	return nil
}
