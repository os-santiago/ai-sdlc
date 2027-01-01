package externalreview

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/authority"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
)

var (
	ErrForge = errors.New("external review forge write refused or failed")
	// ErrMoved: the branch no longer points at the expected parent, so the
	// repaired commit is not pushed (and nothing on the branch is replaced).
	ErrMoved = errors.New("external review branch moved")
)

// WriteFence is checked immediately before each write. It must re-check the
// caller's current authority (enabled policy, unchanged publication, live
// round) and return an error to stop; a nil fence refuses every write.
type WriteFence func(context.Context) error

// Writer has exactly three forge effects, all with the publication identity
// and fixed queries: fast-forward the published pull request branch to a
// verified, reviewed commit (conditioned on its current head), reply on a
// thread with a fixed template, and resolve a thread. It never force-updates
// a ref, edits or deletes comments, approves, merges or touches another
// branch.
type Writer struct {
	token, base, repository string
	http                    *http.Client
}

// NewWriter builds a writer for the credential's single repository.
func NewWriter(credential forge.Credential) (*Writer, error) {
	if !project.Supported(credential.Repository) {
		return nil, ErrForge
	}
	if _, e := forge.New(credential, credential.Repository); e != nil {
		return nil, ErrForge
	}
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: -1}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 8 * time.Second, MaxResponseHeaderBytes: 8192}
	return &Writer{token: credential.Token, base: "https://api.github.com", repository: credential.Repository,
		http: &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

var branchName = regexp.MustCompile(`^ai-sdlc/issue-[1-9][0-9]{0,9}-[a-f0-9]{32}$`)

func (w *Writer) do(ctx context.Context, method, path string, body any, want int, out any) error {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req, e := http.NewRequestWithContext(ctx, method, w.base+path, bytes.NewReader(raw))
	if e != nil {
		return ErrForge
	}
	req.GetBody = nil
	req.Close = true
	req.Header.Set("Authorization", "Bearer "+w.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, e := w.http.Do(req)
	if e != nil {
		return ErrForge
	}
	defer response.Body.Close()
	data, e := io.ReadAll(io.LimitReader(response.Body, 256*1024+1))
	if e != nil || len(data) > 256*1024 || !utf8.Valid(data) {
		return ErrForge
	}
	if response.StatusCode != want || response.Header.Get("Content-Encoding") != "" {
		return ErrForge
	}
	var untyped any
	if authority.DecodeStrict(data, &untyped) != nil || json.Unmarshal(data, out) != nil {
		return ErrForge
	}
	return nil
}

type ref struct {
	Ref    string
	Object struct{ SHA, Type string }
}

func (w *Writer) ref(ctx context.Context, branch string) (string, error) {
	var r ref
	if w.do(ctx, http.MethodGet, "/repos/"+w.repository+"/git/ref/heads/"+branch, nil, 200, &r) != nil || r.Ref != "refs/heads/"+branch || r.Object.Type != "commit" || !sha1Hex.MatchString(r.Object.SHA) {
		return "", ErrForge
	}
	return r.Object.SHA, nil
}

const (
	repositoryQuery = `query($owner:String!,$name:String!){repository(owner:$owner,name:$name){id nameWithOwner}}`
	// updateRefsMutation moves one ref only if it still points at beforeOid
	// (checked by the server in the same write) and only forward.
	updateRefsMutation = `mutation($repository:ID!,$name:GitRefname!,$before:GitObjectID!,$after:GitObjectID!){updateRefs(input:{repositoryId:$repository,refUpdates:[{name:$name,beforeOid:$before,afterOid:$after,force:false}]}){clientMutationId}}`
)

func (w *Writer) repositoryID(ctx context.Context) (string, error) {
	owner, name, _ := strings.Cut(w.repository, "/")
	var out struct {
		Errors []json.RawMessage
		Data   *struct {
			Repository *struct {
				ID   string
				Name string `json:"nameWithOwner"`
			}
		}
	}
	if w.do(ctx, http.MethodPost, "/graphql", map[string]any{"query": repositoryQuery, "variables": map[string]string{"owner": owner, "name": name}}, 200, &out) != nil ||
		len(out.Errors) != 0 || out.Data == nil || out.Data.Repository == nil || out.Data.Repository.Name != w.repository || out.Data.Repository.ID == "" || len(out.Data.Repository.ID) > 128 {
		return "", ErrForge
	}
	return out.Data.Repository.ID, nil
}

// FastForward moves the pull request branch from parent to commit, which
// must already exist with parent as its only parent. The server applies the
// update only if the branch still points at parent (beforeOid) and only
// forward (force false), in the same write, so a branch moved by anyone else
// between the read and the write (even back to an ancestor of parent) is
// never overwritten. A refused update is ErrMoved when the branch no longer
// points at parent and ErrForge otherwise; the branch is re-read after a
// success.
func (w *Writer) FastForward(ctx context.Context, fence WriteFence, branch, parent, commit string) error {
	if w == nil || fence == nil || !branchName.MatchString(branch) || !sha1Hex.MatchString(parent) || !sha1Hex.MatchString(commit) || parent == commit {
		return ErrForge
	}
	current, e := w.ref(ctx, branch)
	if e != nil {
		return e
	}
	if current != parent {
		return ErrMoved
	}
	repository, e := w.repositoryID(ctx)
	if e != nil {
		return e
	}
	if fence(ctx) != nil {
		return ErrForge
	}
	var out struct {
		Errors []json.RawMessage
		Data   *struct {
			Update *struct {
				ClientMutationID *string `json:"clientMutationId"`
			} `json:"updateRefs"`
		}
	}
	e = w.do(ctx, http.MethodPost, "/graphql", map[string]any{"query": updateRefsMutation, "variables": map[string]string{"repository": repository, "name": "refs/heads/" + branch, "before": parent, "after": commit}}, 200, &out)
	if e != nil || len(out.Errors) != 0 || out.Data == nil || out.Data.Update == nil {
		// Refused or unknown: report a moved branch only when the forge shows
		// one; nothing is retried here.
		if after, re := w.ref(ctx, branch); re == nil && after != parent && after != commit {
			return ErrMoved
		}
		return ErrForge
	}
	if after, e := w.ref(ctx, branch); e != nil || after != commit {
		return ErrForge
	}
	return nil
}

const (
	replyMutation   = `mutation($thread:ID!,$body:String!){addPullRequestReviewThreadReply(input:{pullRequestReviewThreadId:$thread,body:$body}){comment{id}}}`
	resolveMutation = `mutation($thread:ID!){resolveReviewThread(input:{threadId:$thread}){thread{id isResolved}}}`
)

// commentNodeID is the shape of a review comment node ID the forge returns.
var commentNodeID = regexp.MustCompile(`^[A-Za-z0-9_=-]{1,200}$`)

// ValidCommentID reports whether id has the shape of a review comment node
// ID (as Reply returns and the reply journal records).
func ValidCommentID(id string) bool { return commentNodeID.MatchString(id) }

// Reply posts one fixed-template reply (ValidReply) on a thread and returns
// the posted comment's node ID, which the reply journal records: only that
// comment, unedited, is ever taken as ai-sdlc's own (Config.OwnThread).
func (w *Writer) Reply(ctx context.Context, fence WriteFence, thread, body string) (string, error) {
	if w == nil || fence == nil || !threadID.MatchString(thread) || !ValidReply(body) {
		return "", ErrForge
	}
	if fence(ctx) != nil {
		return "", ErrForge
	}
	var out struct {
		Errors []json.RawMessage
		Data   *struct {
			Reply *struct {
				Comment *struct{ ID string }
			} `json:"addPullRequestReviewThreadReply"`
		}
	}
	if w.do(ctx, http.MethodPost, "/graphql", map[string]any{"query": replyMutation, "variables": map[string]string{"thread": thread, "body": body}}, 200, &out) != nil ||
		len(out.Errors) != 0 || out.Data == nil || out.Data.Reply == nil || out.Data.Reply.Comment == nil || !commentNodeID.MatchString(out.Data.Reply.Comment.ID) {
		return "", ErrForge
	}
	return out.Data.Reply.Comment.ID, nil
}

// Resolve resolves one thread and checks the forge reports it resolved.
func (w *Writer) Resolve(ctx context.Context, fence WriteFence, thread string) error {
	if w == nil || fence == nil || !threadID.MatchString(thread) {
		return ErrForge
	}
	if fence(ctx) != nil {
		return ErrForge
	}
	var out struct {
		Errors []json.RawMessage
		Data   *struct {
			Resolve *struct {
				Thread *struct {
					ID       string
					Resolved bool `json:"isResolved"`
				}
			} `json:"resolveReviewThread"`
		}
	}
	if w.do(ctx, http.MethodPost, "/graphql", map[string]any{"query": resolveMutation, "variables": map[string]string{"thread": thread}}, 200, &out) != nil ||
		len(out.Errors) != 0 || out.Data == nil || out.Data.Resolve == nil || out.Data.Resolve.Thread == nil || out.Data.Resolve.Thread.ID != thread || !out.Data.Resolve.Thread.Resolved {
		return ErrForge
	}
	return nil
}
