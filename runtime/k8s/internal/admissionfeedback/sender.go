package admissionfeedback

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/store"
)

var (
	// ErrForge: the comment request may have reached the forge; its outcome
	// is unknown or refused. The journal records the send as uncertain.
	ErrForge = errors.New("admission feedback forge write refused or failed")
	// ErrNotSent: the write fence stopped the send before any request.
	ErrNotSent = errors.New("admission feedback stopped before the forge call")
)

// Fence is checked immediately before the forge call; an error stops it.
type Fence func(context.Context) error

// Writer has exactly one forge effect: create one comment on one issue of
// the credential's single repository, with a body Body rendered. It never
// edits, deletes or reads comments, and never touches labels or state.
type Writer struct {
	token, base, repository string
	http                    *http.Client
}

// NewWriter builds a writer for the credential's single repository. It uses
// the publication credential the release manager already holds for its
// other forge writes; it adds no credential.
func NewWriter(credential forge.Credential) (*Writer, error) {
	if _, err := forge.New(credential, credential.Repository); err != nil {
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

// Repository is the single repository the writer comments on.
func (w *Writer) Repository() string { return w.repository }

// Comment posts body as a new comment on issue number and returns the
// comment's ID. ErrNotSent means no request was made (the fence refused or
// the input was invalid); any other error means the outcome is unknown.
func (w *Writer) Comment(ctx context.Context, fence Fence, number int, body string) (int64, error) {
	if w == nil || fence == nil || number < 1 || len(body) == 0 || len(body) > MaxBody || !utf8.ValidString(body) {
		return 0, ErrNotSent
	}
	if fence(ctx) != nil || ctx.Err() != nil {
		return 0, ErrNotSent
	}
	raw, _ := json.Marshal(struct {
		Body string `json:"body"`
	}{body})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.base+"/repos/"+w.repository+"/issues/"+strconv.Itoa(number)+"/comments", bytes.NewReader(raw))
	if err != nil {
		return 0, ErrNotSent
	}
	req.GetBody = nil
	req.Close = true
	req.Header.Set("Authorization", "Bearer "+w.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	response, err := w.http.Do(req)
	if err != nil {
		return 0, ErrForge
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 256*1024+1))
	if err != nil || len(data) > 256*1024 || response.StatusCode != http.StatusCreated || response.Header.Get("Content-Encoding") != "" {
		return 0, ErrForge
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(data, &out) != nil || out.ID <= 0 {
		return 0, ErrForge
	}
	return out.ID, nil
}

// Journal is the at-most-once send journal (*store.DB).
type Journal interface {
	SweepAdmissionFeedback(context.Context, string) (int64, error)
	BeginAdmissionFeedback(context.Context, string) (store.AdmissionFeedback, bool, error)
	AdmissionFeedbackLive(context.Context, store.AdmissionFeedback) (bool, error)
	FinishAdmissionFeedback(context.Context, store.AdmissionFeedback, string, int64) error
}

// Commenter is the single forge effect (*Writer).
type Commenter interface {
	Comment(context.Context, Fence, int, string) (int64, error)
}

// Sender posts at most one journaled comment per step.
type Sender struct {
	Journal    Journal
	Writer     Commenter
	Repository string
	// Enabled re-reads the installation option before the send and again in
	// the write fence.
	Enabled func() bool
	// Known reports whether a surface name is a module or surface of the
	// project manifest this component holds (internal/scopefit). Only such
	// names are listed in a needs-split comment; nil lists none.
	Known func(string) bool
}

var errStale = errors.New("admission feedback no longer current")

// Step sweeps the journal, then sends the oldest current pending comment, if
// any. It returns a bounded outcome: disabled, idle, sent, uncertain or
// superseded. The row reaches intent before the forge call, and an intent is
// never sent again, so a comment is posted at most once per issue revision.
func (s Sender) Step(ctx context.Context) (string, error) {
	if s.Journal == nil || s.Writer == nil || s.Enabled == nil {
		return "", ErrFeedback
	}
	if !s.Enabled() {
		return "disabled", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err := s.Journal.SweepAdmissionFeedback(ctx, s.Repository); err != nil {
		return "", err
	}
	row, ok, err := s.Journal.BeginAdmissionFeedback(ctx, s.Repository)
	if err != nil || !ok {
		return "idle", err
	}
	var surfaces []string
	if s.Known != nil {
		for _, name := range SplitSurfaces(row.Reasons) {
			if s.Known(name) {
				surfaces = append(surfaces, name)
			}
		}
	}
	body, err := BodyWithSurfaces(row.Decision, row.Codes, surfaces)
	if err != nil {
		// Never sent: the journal's codes no longer render.
		return "superseded", s.Journal.FinishAdmissionFeedback(ctx, row, "superseded", 0)
	}
	fence := func(ctx context.Context) error {
		if !s.Enabled() {
			return errStale
		}
		live, err := s.Journal.AdmissionFeedbackLive(ctx, row)
		if err != nil || !live {
			return errStale
		}
		return nil
	}
	id, err := s.Writer.Comment(ctx, fence, row.IssueNumber, body)
	finish, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelFinish()
	switch {
	case errors.Is(err, ErrNotSent):
		return "superseded", s.Journal.FinishAdmissionFeedback(finish, row, "superseded", 0)
	case err != nil:
		return "uncertain", s.Journal.FinishAdmissionFeedback(finish, row, "uncertain", 0)
	}
	return "sent", s.Journal.FinishAdmissionFeedback(finish, row, "sent", id)
}
