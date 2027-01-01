package mergewriter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Branch deletion outcomes of DeleteBranch (issues #1587 and #1360).
const (
	// BranchDeleted: the publication branch was deleted at the proven head.
	BranchDeleted = "deleted"
	// BranchAbsent: the branch was already gone; nothing was written.
	BranchAbsent = "absent"
	// BranchKept: the branch moved, or its pull request is open again or
	// merged; nothing was written and the branch is left alone.
	BranchKept = "kept"
)

// ErrBranchNotDeleted: no outcome is known (a read failed, the fence
// refused, or the conditional delete was refused or not confirmed). The
// delete is conditional on the proven head, so the caller may try again.
var ErrBranchNotDeleted = errors.New("branch deletion outcome unknown")

const (
	branchRepositoryQuery = `query($owner:String!,$name:String!){repository(owner:$owner,name:$name){id nameWithOwner}}`
	// deleteRefMutation removes one ref only if it still points at
	// beforeOid, checked by the server in the same write. force is needed
	// for a deletion; beforeOid keeps it a compare-and-swap.
	deleteRefMutation = `mutation($repository:ID!,$name:GitRefname!,$before:GitObjectID!){updateRefs(input:{repositoryId:$repository,refUpdates:[{name:$name,beforeOid:$before,afterOid:"0000000000000000000000000000000000000000",force:true}]}){clientMutationId}}`
)

// DeleteBranch deletes the publication branch of a retried pull request the
// release manager closed. It first reads the pull request, which must still
// come from that branch of the same repository and be closed without a
// merge (one opened again or merged is kept), then the branch: absent is
// reported without a write, and a branch whose head is not the proven head
// is kept. Otherwise, after the fence, it sends one GraphQL updateRefs that
// deletes the ref only if it still points at the proven head, and confirms
// the deletion by reading the branch again. It never touches another ref,
// the pull request or the issue.
func (w *Writer) DeleteBranch(ctx context.Context, target SupersedeTarget, fence SupersedeFence) (string, error) {
	if w == nil || w.http == nil || fence == nil || !target.valid() {
		return "", ErrBranchNotDeleted
	}
	deadline, ok := ctx.Deadline()
	if !ok || !deadline.After(time.Now()) || deadline.After(time.Now().Add(90*time.Second)) {
		return "", ErrBranchNotDeleted
	}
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
	if w.supersedeRequest(ctx, http.MethodGet, "/repos/"+w.repository+"/pulls/"+strconv.Itoa(target.PullRequest), nil, http.StatusOK, &pr) != nil ||
		pr.Number != target.PullRequest || pr.Merged == nil {
		return "", ErrBranchNotDeleted
	}
	// A head repository the forge no longer shows (a deleted fork) is never
	// ours: the publication branch is in the credential's repository.
	if pr.Head.Ref != target.Branch || pr.Head.Repo == nil || pr.Head.Repo.FullName != w.repository {
		return BranchKept, nil
	}
	if *pr.Merged || pr.State != "closed" {
		return BranchKept, nil
	}
	head, found, e := w.branchHead(ctx, target.Branch)
	switch {
	case e != nil:
		return "", ErrBranchNotDeleted
	case !found:
		return BranchAbsent, nil
	case head != target.HeadSHA:
		return BranchKept, nil
	}
	owner, name, _ := strings.Cut(w.repository, "/")
	var repository struct {
		Errors []json.RawMessage `json:"errors"`
		Data   *struct {
			Repository *struct {
				ID   string `json:"id"`
				Name string `json:"nameWithOwner"`
			} `json:"repository"`
		} `json:"data"`
	}
	if w.supersedeRequest(ctx, http.MethodPost, "/graphql", graphQL(branchRepositoryQuery, map[string]string{"owner": owner, "name": name}), http.StatusOK, &repository) != nil ||
		len(repository.Errors) != 0 || repository.Data == nil || repository.Data.Repository == nil || repository.Data.Repository.Name != w.repository ||
		repository.Data.Repository.ID == "" || len(repository.Data.Repository.ID) > 128 {
		return "", ErrBranchNotDeleted
	}
	if ctx.Err() != nil || fence(ctx) != nil {
		return "", ErrBranchNotDeleted
	}
	var deleted struct {
		Errors []json.RawMessage `json:"errors"`
		Data   *struct {
			Update *struct {
				ClientMutationID *string `json:"clientMutationId"`
			} `json:"updateRefs"`
		} `json:"data"`
	}
	sent := w.supersedeRequest(ctx, http.MethodPost, "/graphql", graphQL(deleteRefMutation, map[string]string{"repository": repository.Data.Repository.ID, "name": "refs/heads/" + target.Branch, "before": target.HeadSHA}), http.StatusOK, &deleted)
	// Whatever the answer, only a fresh read of the branch decides.
	_, found, e = w.branchHead(ctx, target.Branch)
	if e != nil || found {
		return "", ErrBranchNotDeleted
	}
	if sent != nil || len(deleted.Errors) != 0 || deleted.Data == nil || deleted.Data.Update == nil {
		// Gone, but not by an acknowledged write of ours (someone else
		// deleted it meanwhile, or the answer was lost): already absent.
		return BranchAbsent, nil
	}
	return BranchDeleted, nil
}

func graphQL(query string, variables map[string]string) []byte {
	raw, _ := json.Marshal(map[string]any{"query": query, "variables": variables})
	return raw
}

// branchHead reads refs/heads/branch: its commit, or found false when the
// forge answers 404. Any other answer is an error.
func (w *Writer) branchHead(ctx context.Context, branchName string) (string, bool, error) {
	request, e := http.NewRequestWithContext(ctx, http.MethodGet, w.base+"/repos/"+w.repository+"/git/ref/heads/"+branchName, nil)
	if e != nil {
		return "", false, ErrMerge
	}
	request.GetBody = nil
	request.Close = true
	request.Header.Set("Authorization", "Bearer "+w.token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, e := w.http.Do(request)
	if e != nil {
		return "", false, ErrMerge
	}
	defer response.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(response.Body, 64*1024+1))
	if e != nil || len(raw) > 64*1024 || !utf8.Valid(raw) || response.Header.Get("Content-Encoding") != "" || ctx.Err() != nil {
		return "", false, ErrMerge
	}
	switch response.StatusCode {
	case http.StatusNotFound:
		return "", false, nil
	case http.StatusOK:
	default:
		return "", false, ErrMerge
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			Type string `json:"type"`
			SHA  string `json:"sha"`
		} `json:"object"`
	}
	// A prefix match answers an array; only the exact ref is an object.
	if json.Unmarshal(raw, &ref) != nil || ref.Ref != "refs/heads/"+branchName || ref.Object.Type != "commit" || !supersedeHead.MatchString(ref.Object.SHA) {
		return "", false, ErrMerge
	}
	return ref.Object.SHA, true, nil
}
