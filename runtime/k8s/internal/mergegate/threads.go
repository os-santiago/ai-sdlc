package mergegate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// threadContentQuery is fixed: it reads the review threads of one pull
// request and the identity, author and edit time of each thread's first
// externalreview.MaxThreadComments comments, without bodies
// (commentBodyQuery reads the first comment's). It is never a mutation.
const threadContentQuery = `query($number:Int!,$owner:String!,$name:String!){repository(owner:$owner,name:$name){nameWithOwner pullRequest(number:$number){number headRefOid reviewThreads(first:100){totalCount pageInfo{hasNextPage} nodes{id isResolved isOutdated path line comments(first:20){totalCount nodes{id databaseId author{login} lastEditedAt}}}}}}}`

// commentBodyQuery is fixed: it reads the bodies of the given review
// comments and nothing else. It is never a mutation.
const commentBodyQuery = `query($ids:[ID!]!){nodes(ids:$ids){... on PullRequestReviewComment{id body}}}`

// bodyBatch is the comments one body read asks for first. A response over
// the response bound is split in halves; a single comment over it is
// oversized.
const bodyBatch = 10

// UnresolvedThreads reads the unresolved review threads of the expected pull
// request for external review repair: each thread's ID, path, line, outdated
// flag, its first comment's ID, author and raw (untrusted) body, its comment
// count and the author of each of its first MaxThreadComments comments (an
// account the forge no longer names reads as ""). Every
// answer field is checked; the head must still be the expected one; a pull
// request with more than 100 threads (more than one page) is refused. The
// bodies are read in bounded batches: a comment larger than
// externalreview.MaxRawCommentBytes, or alone larger than the response bound,
// is returned Oversized with an empty body (Triage answers it unreadable)
// instead of failing the read, so at most 100 comments of
// MaxRawCommentBytes and one bounded response are ever held. The text is not
// interpreted here: externalreview.Triage sanitizes and fences it.
func (c *Client) UnresolvedThreads(ctx context.Context, e Expected) ([]externalreview.Thread, error) {
	if c == nil || c.http == nil || e.Repository != c.repository || e.PullRequest < 1 || !workspacebundle.ValidSourceSHA(e.HeadSHA) {
		return nil, ErrGate
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	raw, _ := json.Marshal(map[string]any{"query": threadContentQuery, "variables": map[string]any{"number": e.PullRequest, "owner": strings.Split(c.repository, "/")[0], "name": strings.Split(c.repository, "/")[1]}})
	var response struct {
		Errors []json.RawMessage
		Data   *struct {
			Repository *struct {
				Name string `json:"nameWithOwner"`
				Pull *struct {
					Number  int
					Head    string `json:"headRefOid"`
					Threads *struct {
						Total *int `json:"totalCount"`
						Page  *struct {
							Next *bool `json:"hasNextPage"`
						} `json:"pageInfo"`
						Nodes []struct {
							ID       string
							Resolved *bool `json:"isResolved"`
							Outdated *bool `json:"isOutdated"`
							Path     string
							Line     *int
							Comments *struct {
								Total *int `json:"totalCount"`
								Nodes []struct {
									ID         string
									DatabaseID int64 `json:"databaseId"`
									Author     *struct{ Login string }
									Edited     *string `json:"lastEditedAt"`
								}
							}
						}
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			}
		}
	}
	if c.read(ctx, "/graphql", raw, &response) != nil || len(response.Errors) != 0 || response.Data == nil || response.Data.Repository == nil || response.Data.Repository.Name != c.repository || response.Data.Repository.Pull == nil {
		return nil, ErrGate
	}
	p := response.Data.Repository.Pull
	t := p.Threads
	if p.Number != e.PullRequest || p.Head != e.HeadSHA || t == nil || t.Total == nil || *t.Total < 0 || *t.Total > 100 || t.Page == nil || t.Page.Next == nil || *t.Page.Next || t.Nodes == nil || len(t.Nodes) != *t.Total {
		return nil, ErrGate
	}
	out := []externalreview.Thread{}
	comments := []string{}
	seen := map[string]bool{}
	for _, n := range t.Nodes {
		if n.ID == "" || len(n.ID) > 256 || seen[n.ID] || n.Resolved == nil || n.Outdated == nil || n.Comments == nil || n.Comments.Total == nil || *n.Comments.Total < 1 ||
			len(n.Comments.Nodes) != min(*n.Comments.Total, externalreview.MaxThreadComments) {
			return nil, ErrGate
		}
		seen[n.ID] = true
		if *n.Resolved {
			continue
		}
		first := n.Comments.Nodes[0]
		if first.ID == "" || len(first.ID) > 256 || seen[first.ID] || first.DatabaseID <= 0 || first.Author == nil || first.Author.Login == "" || len(first.Author.Login) > 64 || len(n.Path) > 4096 {
			return nil, ErrGate
		}
		seen[first.ID] = true
		line := 0
		if n.Line != nil && *n.Line > 0 {
			line = *n.Line
		}
		authors, ids, edited := make([]string, 0, len(n.Comments.Nodes)), make([]string, 0, len(n.Comments.Nodes)), make([]bool, 0, len(n.Comments.Nodes))
		for _, c := range n.Comments.Nodes {
			login := ""
			if c.Author != nil && len(c.Author.Login) <= 64 {
				login = c.Author.Login
			}
			id := ""
			if len(c.ID) <= 256 {
				id = c.ID
			}
			authors, ids, edited = append(authors, login), append(ids, id), append(edited, c.Edited != nil)
		}
		out = append(out, externalreview.Thread{ID: n.ID, CommentID: first.DatabaseID, Author: first.Author.Login, Path: n.Path, Line: line, Outdated: *n.Outdated,
			Comments: *n.Comments.Total, Authors: authors, CommentIDs: ids, Edited: edited})
		comments = append(comments, first.ID)
	}
	for i := 0; i < len(out); i += bodyBatch {
		end := min(i+bodyBatch, len(out))
		if c.commentBodies(ctx, comments[i:end], out[i:end]) != nil {
			return nil, ErrGate
		}
	}
	return out, nil
}

// commentBodies fills the bodies of threads from their first comments ids.
// A response over the bound is split; a single comment that alone exceeds
// it, or whose body exceeds MaxRawCommentBytes, is marked Oversized.
func (c *Client) commentBodies(ctx context.Context, ids []string, threads []externalreview.Thread) error {
	raw, _ := json.Marshal(map[string]any{"query": commentBodyQuery, "variables": map[string]any{"ids": ids}})
	var response struct {
		Errors []json.RawMessage
		Data   *struct {
			Nodes []*struct {
				ID   string
				Body *string
			}
		}
	}
	switch e := c.readBounded(ctx, "/graphql", raw, &response); {
	case errors.Is(e, errTooLarge) && len(ids) == 1:
		threads[0].Oversized = true
		return nil
	case errors.Is(e, errTooLarge):
		half := len(ids) / 2
		if e := c.commentBodies(ctx, ids[:half], threads[:half]); e != nil {
			return e
		}
		return c.commentBodies(ctx, ids[half:], threads[half:])
	case e != nil:
		return ErrGate
	}
	if len(response.Errors) != 0 || response.Data == nil || len(response.Data.Nodes) != len(ids) {
		return ErrGate
	}
	for i, n := range response.Data.Nodes {
		if n == nil || n.ID != ids[i] || n.Body == nil {
			return ErrGate
		}
		if len(*n.Body) > externalreview.MaxRawCommentBytes {
			threads[i].Oversized = true
			continue
		}
		threads[i].Body = *n.Body
	}
	return nil
}

// threadParticipantsQuery is fixed: it reads one review thread's resolution,
// its pull request and the node ID, author and edit time of each of its first
// externalreview.MaxThreadComments comments, without bodies. It is never a
// mutation.
const threadParticipantsQuery = `query($id:ID!){node(id:$id){... on PullRequestReviewThread{id isResolved pullRequest{number headRefOid repository{nameWithOwner}} comments(first:20){totalCount nodes{id author{login} lastEditedAt}}}}}}`

// ThreadParticipants re-reads one review thread of the expected pull request
// immediately before an external review reply or resolution: whether it is
// resolved, its comment count and the author, node ID and edit flag of each
// of its first MaxThreadComments comments ("" for an account the forge no
// longer names), as UnresolvedThreads reads them. The thread must belong to
// the expected pull request, still at the expected head. The returned Thread
// carries only ID, Author (the first comment's), Comments, Authors,
// CommentIDs and Edited.
func (c *Client) ThreadParticipants(ctx context.Context, e Expected, id string) (externalreview.Thread, bool, error) {
	if c == nil || c.http == nil || e.Repository != c.repository || e.PullRequest < 1 || !workspacebundle.ValidSourceSHA(e.HeadSHA) || id == "" || len(id) > 256 {
		return externalreview.Thread{}, false, ErrGate
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, _ := json.Marshal(map[string]any{"query": threadParticipantsQuery, "variables": map[string]any{"id": id}})
	var response struct {
		Errors []json.RawMessage
		Data   *struct {
			Node *struct {
				ID       string
				Resolved *bool `json:"isResolved"`
				Pull     *struct {
					Number     int
					Head       string `json:"headRefOid"`
					Repository *struct {
						Name string `json:"nameWithOwner"`
					}
				} `json:"pullRequest"`
				Comments *struct {
					Total *int `json:"totalCount"`
					Nodes []struct {
						ID     string
						Author *struct{ Login string }
						Edited *string `json:"lastEditedAt"`
					}
				}
			}
		}
	}
	if c.read(ctx, "/graphql", raw, &response) != nil || len(response.Errors) != 0 || response.Data == nil || response.Data.Node == nil {
		return externalreview.Thread{}, false, ErrGate
	}
	n := response.Data.Node
	if n.ID != id || n.Resolved == nil || n.Pull == nil || n.Pull.Repository == nil || n.Pull.Repository.Name != c.repository || n.Pull.Number != e.PullRequest || n.Pull.Head != e.HeadSHA ||
		n.Comments == nil || n.Comments.Total == nil || *n.Comments.Total < 1 || len(n.Comments.Nodes) != min(*n.Comments.Total, externalreview.MaxThreadComments) {
		return externalreview.Thread{}, false, ErrGate
	}
	authors, ids, edited := make([]string, 0, len(n.Comments.Nodes)), make([]string, 0, len(n.Comments.Nodes)), make([]bool, 0, len(n.Comments.Nodes))
	for _, comment := range n.Comments.Nodes {
		login := ""
		if comment.Author != nil && len(comment.Author.Login) <= 64 {
			login = comment.Author.Login
		}
		commentID := ""
		if len(comment.ID) <= 256 {
			commentID = comment.ID
		}
		authors, ids, edited = append(authors, login), append(ids, commentID), append(edited, comment.Edited != nil)
	}
	return externalreview.Thread{ID: id, Author: authors[0], Comments: *n.Comments.Total, Authors: authors, CommentIDs: ids, Edited: edited}, *n.Resolved, nil
}

// Current reports whether the expected pull request is still open, not a
// draft, unmerged and at the expected head and base: the head re-check an
// external review write fence makes immediately before each forge write.
func (c *Client) Current(ctx context.Context, e Expected) error {
	if c == nil || c.http == nil || e.Repository != c.repository || e.PullRequest < 1 || e.PullRequest > 2147483647 || !workspacebundle.ValidSourceSHA(e.HeadSHA) || !workspacebundle.ValidSourceSHA(e.BaseSHA) || !branch.MatchString(e.Branch) {
		return ErrGate
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var current pull
	if c.read(ctx, c.repoPath("/pulls/"+number(e.PullRequest)), nil, &current) != nil || !current.matches(e, c.repository) {
		return ErrGate
	}
	return nil
}
