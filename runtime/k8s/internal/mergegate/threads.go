package mergegate

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/externalreview"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// threadContentQuery is fixed: it reads the first comment of each review
// thread of one pull request and nothing else. It is never a mutation.
const threadContentQuery = `query($number:Int!,$owner:String!,$name:String!){repository(owner:$owner,name:$name){nameWithOwner pullRequest(number:$number){number headRefOid reviewThreads(first:100){totalCount pageInfo{hasNextPage} nodes{id isResolved isOutdated path line comments(first:1){totalCount nodes{databaseId author{login} body}}}}}}}`

// UnresolvedThreads reads the unresolved review threads of the expected pull
// request for external review repair: each thread's ID, path, line, outdated
// flag and its first comment's ID, author and raw (untrusted) body. Every
// answer field is checked; the head must still be the expected one; a pull
// request with more than 100 threads (more than one page) is refused, as is
// a body larger than externalreview.MaxRawCommentBytes. The text is not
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
									DatabaseID int64 `json:"databaseId"`
									Author     *struct{ Login string }
									Body       *string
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
	seen := map[string]bool{}
	for _, n := range t.Nodes {
		if n.ID == "" || len(n.ID) > 256 || seen[n.ID] || n.Resolved == nil || n.Outdated == nil || n.Comments == nil || n.Comments.Total == nil || *n.Comments.Total < 1 || len(n.Comments.Nodes) != 1 {
			return nil, ErrGate
		}
		seen[n.ID] = true
		if *n.Resolved {
			continue
		}
		first := n.Comments.Nodes[0]
		if first.DatabaseID <= 0 || first.Author == nil || first.Author.Login == "" || len(first.Author.Login) > 64 || first.Body == nil || len(*first.Body) > externalreview.MaxRawCommentBytes || len(n.Path) > 4096 {
			return nil, ErrGate
		}
		line := 0
		if n.Line != nil && *n.Line > 0 {
			line = *n.Line
		}
		out = append(out, externalreview.Thread{ID: n.ID, CommentID: first.DatabaseID, Author: first.Author.Login, Path: n.Path, Line: line, Outdated: *n.Outdated, Body: *first.Body})
	}
	return out, nil
}
