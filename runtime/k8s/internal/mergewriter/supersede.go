package mergewriter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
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

// SupersedeFence is checked immediately before each write request: an error
// before the comment stops the supersession before anything is sent; one
// before the close leaves it uncertain.
type SupersedeFence func(context.Context) error

// SupersedeTarget is the pull request a supersession may close: its number,
// publication branch, the last head the journal proved for it (the
// published commit or the last external review round's pushed result) and
// its base branch.
//
// Replacement, when set (a retried publication, issue #1587), is the newer
// ai-sdlc pull request of the same issue the comment links: it must still be
// open or merged, from a publication branch of the same repository, before
// anything is written, so the earlier pull request is never closed in favour
// of a replacement that can no longer continue.
type SupersedeTarget struct {
	PullRequest     int
	Branch, HeadSHA string
	BaseRef         string
	Replacement     int
}

var (
	supersedeHead    = regexp.MustCompile(`^[a-f0-9]{40}$`)
	supersedeBaseRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)
)

func (t SupersedeTarget) valid() bool {
	return t.PullRequest >= 1 && branch.MatchString(t.Branch) && supersedeHead.MatchString(t.HeadSHA) && supersedeBaseRef.MatchString(t.BaseRef) &&
		t.Replacement >= 0 && t.Replacement != t.PullRequest
}

// Supersede closes one stranded ai-sdlc pull request of the credential's
// repository with one explanatory comment (issue #1508). It first reads the
// pull request: it must come from the expected publication branch of the
// same repository. A merged or already closed one is reported without any
// write. An open one is written to only while its head is still the proven
// head and its base the expected branch: a head someone moved is not the
// work the journal proved, so nothing is sent. A target with a replacement
// (a retried publication) also requires that replacement to be open or
// merged first. Otherwise, after the fence, it posts body as a comment,
// reads the pull request (and the replacement) again, checks the fence once
// more immediately before the write, and then closes it: two writes, never retried; any failure after the first was sent is
// uncertain, and a close the forge answers as merged is reported merged
// (merged must be explicitly false for a supersession). It returns the outcome and the comment
// ID (0 when nothing was written). It never reopens, edits, merges or
// deletes anything, and never touches the branch.
func (w *Writer) Supersede(ctx context.Context, target SupersedeTarget, body string, fence SupersedeFence) (string, int64, error) {
	pullRequest, branchName := target.PullRequest, target.Branch
	if w == nil || w.http == nil || fence == nil || !target.valid() || len(body) == 0 || len(body) > MaxSupersedeBody || !utf8.ValidString(body) {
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
			SHA  string `json:"sha"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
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
	case observed.State != "open" || observed.Head.SHA != target.HeadSHA || observed.Base.Ref != target.BaseRef:
		return "", 0, ErrSupersedeNotSent
	}
	if target.Replacement > 0 && !w.replacementLive(ctx, target.Replacement) {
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
	// Before the close, everything the first read checked is read again
	// (open, unmerged, the publication branch of the same repository at the
	// proven head, the expected base, and a live replacement), and only then
	// the fence: no external read sits between the last fence and the close.
	// The comment is already posted, so any refusal is uncertain (never
	// retried), not not-sent. The forge's close takes no head or base
	// precondition, so the remaining window is this read to the close.
	if !w.stillProven(ctx, path, target) || (target.Replacement > 0 && !w.replacementLive(ctx, target.Replacement)) ||
		ctx.Err() != nil || fence(ctx) != nil || ctx.Err() != nil {
		return "", comment.ID, ErrSupersedeUncertain
	}
	var closed struct {
		State  string `json:"state"`
		Merged *bool  `json:"merged"`
	}
	if w.supersedeRequest(ctx, http.MethodPatch, path, []byte(`{"state":"closed"}`), http.StatusOK, &closed) != nil {
		return "", comment.ID, ErrSupersedeUncertain
	}
	switch {
	case closed.Merged != nil && *closed.Merged:
		// Merged meanwhile: the work is done, whatever the comment says.
		return SupersedeMergedOutside, 0, nil
	case closed.Merged != nil && closed.State == "closed":
		return SupersedeClosed, comment.ID, nil
	default:
		return "", comment.ID, ErrSupersedeUncertain
	}
}

// stillProven reads the pull request again and reports whether it is still
// the open, unmerged pull request the first read accepted: the same number,
// from the target branch of the credential's repository at the proven head,
// with the target base in the same repository.
func (w *Writer) stillProven(ctx context.Context, path string, target SupersedeTarget) bool {
	var pr struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Merged *bool  `json:"merged"`
		Head   struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
	}
	if w.supersedeRequest(ctx, http.MethodGet, path, nil, http.StatusOK, &pr) != nil {
		return false
	}
	return pr.Number == target.PullRequest && pr.State == "open" && pr.Merged != nil && !*pr.Merged &&
		pr.Head.Ref == target.Branch && pr.Head.SHA == target.HeadSHA && pr.Head.Repo != nil && pr.Head.Repo.FullName == w.repository &&
		pr.Base.Ref == target.BaseRef && pr.Base.Repo != nil && pr.Base.Repo.FullName == w.repository
}

// replacementLive reports whether the replacement pull request is still
// open, or merged, and comes from a publication branch of the credential's
// repository.
func (w *Writer) replacementLive(ctx context.Context, number int) bool {
	var pr struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Merged *bool  `json:"merged"`
		Head   struct {
			Ref  string `json:"ref"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
	}
	if w.supersedeRequest(ctx, http.MethodGet, "/repos/"+w.repository+"/pulls/"+strconv.Itoa(number), nil, http.StatusOK, &pr) != nil {
		return false
	}
	return pr.Number == number && pr.Merged != nil && branch.MatchString(pr.Head.Ref) && pr.Head.Repo != nil && pr.Head.Repo.FullName == w.repository &&
		(pr.State == "open" || *pr.Merged)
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
