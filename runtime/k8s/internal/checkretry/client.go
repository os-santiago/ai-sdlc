package checkretry

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/forge"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/mergegate"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/project"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/workspacebundle"
)

// ActionsAppID is the GitHub App ID of GitHub Actions. Only a required
// check reported by it is a job whose log can be read and re-run.
const ActionsAppID = 15368

// MaxRuns bounds the failed required runs one classification reads.
const MaxRuns = 4

var (
	// ErrPermission: the forge refused a read or the re-run for the
	// credential (HTTP 401 or 403). The installation's
	// credential needs the Actions permission (read for logs, write for
	// the re-run); without it the merge controller keeps today's refusal.
	ErrPermission = errors.New("forge credential lacks the actions permission")
	// ErrUnavailable: any other failed or unexpected forge response.
	ErrUnavailable = errors.New("infrastructure retry forge call unavailable")
)

// Unknown causes of a classification without a signature, fixed values for
// the log.
const (
	CauseNoSignature = "no-signature"
	CauseNotActions  = "not-actions"
	CauseTooMany     = "too-many-checks"
)

// Classification is the bounded result of reading the failed required
// runs' logs. Signature is the matched signature ID of the first run when
// every failed required run matched one, otherwise "" and Cause names why
// (CauseNoSignature, CauseNotActions or CauseTooMany). WorkflowRuns are the
// distinct workflow runs of the failed jobs, for Rerun. CompletedAt is the
// newest completion time of the failed runs.
type Classification struct {
	Signature    string
	Cause        string
	WorkflowRuns []int64
	CompletedAt  time.Time
}

// Infrastructure reports whether every failed required run failed on
// infrastructure.
func (c Classification) Infrastructure() bool { return c.Signature != "" }

// Client reads job logs and requests re-runs with the publication
// credential the merge gate uses. It exposes no caller-controlled URL.
type Client struct {
	token, base, repository string
	table                   Table
	http                    *http.Client
	// download is the client for the log's redirect target: no
	// Authorization, no further redirect.
	download *http.Client
	// logHosts are the host suffixes a log redirect may point to.
	logHosts []string
}

// logHosts are the documented hosts of GitHub Actions log downloads.
var logHosts = []string{".actions.githubusercontent.com", ".blob.core.windows.net"}

func hardened() *http.Transport {
	return &http.Transport{Proxy: nil, DisableKeepAlives: true, DisableCompression: true,
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: -1}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 5 * time.Second, MaxResponseHeaderBytes: 16384}
}

// New returns a client for the credential's repository with the shipped
// signature table.
func New(credential forge.Credential) (*Client, error) {
	if !project.Supported(credential.Repository) {
		return nil, ErrUnavailable
	}
	if _, e := forge.New(credential, credential.Repository); e != nil {
		return nil, ErrUnavailable
	}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{token: credential.Token, base: "https://api.github.com", repository: credential.Repository, table: DefaultTable(),
		http:     &http.Client{Transport: hardened(), Timeout: 8 * time.Second, CheckRedirect: noRedirect},
		download: &http.Client{Transport: hardened(), Timeout: 20 * time.Second, CheckRedirect: noRedirect},
		logHosts: logHosts}, nil
}

// job is the documented subset of GET /repos/{o}/{r}/actions/jobs/{id}.
type job struct {
	ID          int64  `json:"id"`
	RunID       int64  `json:"run_id"`
	HeadSHA     string `json:"head_sha"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	CheckRunURL string `json:"check_run_url"`
}

// Classify reads, for each failed required run (mergegate.Client.FailedRuns),
// its job and the bounded head of its log, and matches the signature table.
// A run of another app than GitHub Actions, more than MaxRuns runs, or a log
// without a signature is no infrastructure failure. A refused read is
// ErrPermission and any other failed read ErrUnavailable; the caller then
// keeps today's refusal.
func (c *Client) Classify(ctx context.Context, e mergegate.Expected, runs []mergegate.FailedRun) (Classification, error) {
	if c == nil || e.Repository != c.repository || !workspacebundle.ValidSourceSHA(e.HeadSHA) || len(runs) == 0 {
		return Classification{}, ErrUnavailable
	}
	out := Classification{WorkflowRuns: []int64{}}
	for _, r := range runs {
		if r.CompletedAt.After(out.CompletedAt) {
			out.CompletedAt = r.CompletedAt
		}
	}
	if len(runs) > MaxRuns {
		out.Cause = CauseTooMany
		return out, nil
	}
	signature := ""
	for _, r := range runs {
		if r.AppID != ActionsAppID || r.ID <= 0 {
			out.Cause = CauseNotActions
			return out, nil
		}
		j, e := c.job(ctx, e, r.ID)
		if e != nil {
			return Classification{}, e
		}
		id, e := c.scanLog(ctx, r.ID)
		if e != nil {
			return Classification{}, e
		}
		if id == "" {
			out.Cause = CauseNoSignature
			return out, nil
		}
		if signature == "" {
			signature = id
		}
		if !slices.Contains(out.WorkflowRuns, j.RunID) {
			out.WorkflowRuns = append(out.WorkflowRuns, j.RunID)
		}
	}
	out.Signature = signature
	return out, nil
}

// Rerun requests the re-run of the failed jobs of each classified workflow
// run (POST /repos/{o}/{r}/actions/runs/{id}/rerun-failed-jobs, which needs
// the Actions write permission). The caller records the re-run in the merge
// journal before calling it, so it is requested at most once per head.
func (c *Client) Rerun(ctx context.Context, cls Classification) error {
	if c == nil || !cls.Infrastructure() || len(cls.WorkflowRuns) == 0 || len(cls.WorkflowRuns) > MaxRuns {
		return ErrUnavailable
	}
	for _, id := range cls.WorkflowRuns {
		if id <= 0 {
			return ErrUnavailable
		}
		req, e := c.request(ctx, http.MethodPost, "/actions/runs/"+strconv.FormatInt(id, 10)+"/rerun-failed-jobs")
		if e != nil {
			return ErrUnavailable
		}
		response, e := c.http.Do(req)
		if e != nil {
			return ErrUnavailable
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		response.Body.Close()
		switch {
		case response.StatusCode == http.StatusCreated:
		case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
			return ErrPermission
		default:
			return ErrUnavailable
		}
	}
	return nil
}

func (c *Client) request(ctx context.Context, method, suffix string) (*http.Request, error) {
	req, e := http.NewRequestWithContext(ctx, method, c.base+"/repos/"+c.repository+suffix, nil)
	if e != nil {
		return nil, e
	}
	req.Close = true
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return req, nil
}

func status(code int) error {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrPermission
	}
	return ErrUnavailable
}

// job reads one failed job and checks it is the failed check run on the
// expected head.
func (c *Client) job(ctx context.Context, e mergegate.Expected, id int64) (job, error) {
	req, err := c.request(ctx, http.MethodGet, "/actions/jobs/"+strconv.FormatInt(id, 10))
	if err != nil {
		return job{}, ErrUnavailable
	}
	response, err := c.http.Do(req)
	if err != nil {
		return job{}, ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return job{}, status(response.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 256<<10+1))
	if err != nil || len(raw) > 256<<10 || !utf8.Valid(raw) {
		return job{}, ErrUnavailable
	}
	var j job
	if json.Unmarshal(raw, &j) != nil || j.ID != id || j.RunID <= 0 || j.HeadSHA != e.HeadSHA || j.Status != "completed" || j.Conclusion == "success" ||
		!strings.HasSuffix(j.CheckRunURL, "/repos/"+c.repository+"/check-runs/"+strconv.FormatInt(id, 10)) {
		return job{}, ErrUnavailable
	}
	return j, nil
}

// scanLog follows the job log's redirect to a documented log host, without
// the API credential, and scans at most MaxLogBytes of it. The log is never
// kept: only the matched signature ID is returned.
func (c *Client) scanLog(ctx context.Context, id int64) (string, error) {
	req, e := c.request(ctx, http.MethodGet, "/actions/jobs/"+strconv.FormatInt(id, 10)+"/logs")
	if e != nil {
		return "", ErrUnavailable
	}
	response, e := c.http.Do(req)
	if e != nil {
		return "", ErrUnavailable
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	response.Body.Close()
	if response.StatusCode != http.StatusFound {
		return "", status(response.StatusCode)
	}
	locations := response.Header.Values("Location")
	if len(locations) != 1 {
		return "", ErrUnavailable
	}
	target, e := url.Parse(locations[0])
	if e != nil || target.Scheme != "https" || target.User != nil || !c.logHost(target.Hostname()) {
		return "", ErrUnavailable
	}
	download, e := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if e != nil {
		return "", ErrUnavailable
	}
	download.Close = true
	log, e := c.download.Do(download)
	if e != nil {
		return "", ErrUnavailable
	}
	defer log.Body.Close()
	if log.StatusCode != http.StatusOK || log.Header.Get("Content-Encoding") != "" {
		return "", ErrUnavailable
	}
	signature, e := c.table.Scan(log.Body, MaxLogBytes)
	if e != nil || ctx.Err() != nil {
		return "", ErrUnavailable
	}
	return signature, nil
}

func (c *Client) logHost(host string) bool {
	host = strings.ToLower(host)
	for _, suffix := range c.logHosts {
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return true
		}
	}
	return false
}
