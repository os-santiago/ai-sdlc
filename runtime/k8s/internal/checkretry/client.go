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
	"sync"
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
	// credential: HTTP 401, a 403 whose message names a missing permission
	// ("Resource not accessible by ...", "Must have admin rights"), or a
	// 404 of a failed job whose check run the credential can read (a
	// private repository hides the job from a credential without Actions
	// read). The installation's credential needs the Actions permission
	// (read for logs, write for the re-run); without it the merge
	// controller keeps today's refusal.
	ErrPermission = errors.New("forge credential lacks the actions permission")
	// ErrRateLimited: the forge's primary or secondary rate limit refused
	// the call (HTTP 429, or 403 with an exhausted X-RateLimit-Remaining, a
	// Retry-After header or a rate limit message). Transient: never a
	// permission diagnostic.
	ErrRateLimited = errors.New("forge rate limit refused the infrastructure retry call")
	// ErrRefused: the forge refused the call for another reason (HTTP 403
	// or 409 without a permission or rate limit cause), such as a re-run
	// of a workflow run that has not completed.
	ErrRefused = errors.New("forge refused the infrastructure retry call")
	// ErrNotRetryable: the forge answered that the workflow run cannot be
	// re-run at all (HTTP 403 "This workflow run cannot be retried"), as it
	// does for a dynamic run such as CodeQL default setup (issue #1502) or
	// a run too old to re-run. Waiting never changes it, so it is not
	// transient and never a permission diagnostic.
	ErrNotRetryable = errors.New("forge cannot re-run the workflow run")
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
// distinct workflow run attempts the failed jobs ran on, for Rerun and for
// the re-run record. RunsCompleted reports whether every one of those
// workflow runs has completed (GitHub refuses rerun-failed-jobs of a run
// with a job still in progress). CompletedAt is the newest completion time
// of the failed runs.
//
// Current is the current attempt of each of those workflow runs as GitHub
// reports it: once it is newer than the attempt the failed jobs ran on, a
// re-run of the run has started (NotAdvanced). A classification returned with
// an error carries only CompletedAt (zero when the failed runs were not
// listed).
//
// ChecksSHA256 is the checks digest of the gate snapshot the failed runs
// were listed from (mergegate.Client.FailedRuns), set by the caller that
// listed them; Classify never sets it. The merge controller decides on a
// classification only when it equals the digest of the observation it
// decides on (issue #1589): otherwise the runs it read are not that
// observation's evidence.
type Classification struct {
	Signature     string
	Cause         string
	Runs          []mergegate.RunAttempt
	Current       []mergegate.RunAttempt
	RunsCompleted bool
	CompletedAt   time.Time
	ChecksSHA256  string
}

// NotAdvanced returns, in record order, the recorded workflow run attempts
// whose re-run has not started: GitHub still reports each one's current
// attempt (Current) equal to the recorded one. Sending the re-run of those
// is not a second one. A recorded run whose current attempt is newer (its
// re-run started) or unknown (it is no longer among the classification's
// failed workflow runs, such as an accepted re-run that already passed) is
// never returned. Progress is judged per workflow run: when the forge
// accepted the re-run of one recorded run and refused the next one
// transiently (Client.Rerun stops at the first refusal), the refused run
// stays pending here while the accepted one is never sent again.
func (c Classification) NotAdvanced(recorded []mergegate.RunAttempt) []mergegate.RunAttempt {
	out := []mergegate.RunAttempt{}
	for _, r := range recorded {
		if slices.Contains(c.Current, r) && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	return out
}

// Infrastructure reports whether every failed required run failed on
// infrastructure.
func (c Classification) Infrastructure() bool { return c.Signature != "" }

// After reports whether every failed job of the classification ran on a
// newer attempt than the one recorded for its workflow run (or on a
// workflow run the record does not name): the re-run's own failure, read
// from GitHub's run attempts rather than from any clock. A failed job still
// on a recorded attempt is the run that was re-run.
func (c Classification) After(recorded []mergegate.RunAttempt) bool {
	if len(c.Runs) == 0 {
		return false
	}
	for _, run := range c.Runs {
		for _, r := range recorded {
			if r.RunID == run.RunID && run.Attempt <= r.Attempt {
				return false
			}
		}
	}
	return true
}

// workflowRuns lists the distinct workflow run IDs of the classification.
func (c Classification) workflowRuns() []int64 {
	out := []int64{}
	for _, r := range c.Runs {
		if !slices.Contains(out, r.RunID) {
			out = append(out, r.RunID)
		}
	}
	return out
}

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
	RunAttempt  int64  `json:"run_attempt"`
	HeadSHA     string `json:"head_sha"`
	Status      string `json:"status"`
	Conclusion  string `json:"conclusion"`
	CheckRunURL string `json:"check_run_url"`
}

// Classify reads, for each failed required run (mergegate.Client.FailedRuns),
// its job and the bounded head of its log, and matches the signature table.
// A run of another app than GitHub Actions, more than MaxRuns runs, or a log
// without a signature is no infrastructure failure. When every run has a
// signature, the workflow run of each is read for its status
// (RunsCompleted). A refused read is ErrPermission, ErrRateLimited or
// ErrRefused and any other failed read ErrUnavailable; the caller then
// keeps today's refusal or waits.
func (c *Client) Classify(ctx context.Context, e mergegate.Expected, runs []mergegate.FailedRun) (Classification, error) {
	if c == nil || e.Repository != c.repository || !workspacebundle.ValidSourceSHA(e.HeadSHA) || len(runs) == 0 {
		return Classification{}, ErrUnavailable
	}
	out := Classification{Runs: []mergegate.RunAttempt{}}
	for _, r := range runs {
		if r.CompletedAt.After(out.CompletedAt) {
			out.CompletedAt = r.CompletedAt
		}
	}
	if len(runs) > MaxRuns {
		out.Cause = CauseTooMany
		return out, nil
	}
	failed := Classification{CompletedAt: out.CompletedAt}
	signature := ""
	for _, r := range runs {
		if r.AppID != ActionsAppID || r.ID <= 0 {
			out.Cause = CauseNotActions
			return out, nil
		}
		j, id, e := c.classified(ctx, e, r.ID)
		if e != nil {
			return failed, e
		}
		if id == "" {
			out.Cause = CauseNoSignature
			return out, nil
		}
		if signature == "" {
			signature = id
		}
		if attempt := (mergegate.RunAttempt{RunID: j.RunID, Attempt: j.RunAttempt}); !slices.Contains(out.Runs, attempt) {
			out.Runs = append(out.Runs, attempt)
		}
	}
	out.RunsCompleted = true
	out.Current = []mergegate.RunAttempt{}
	for _, id := range out.workflowRuns() {
		completed, attempt, err := c.runCompleted(ctx, e, id)
		if err != nil {
			return failed, err
		}
		out.RunsCompleted = out.RunsCompleted && completed
		out.Current = append(out.Current, mergegate.RunAttempt{RunID: id, Attempt: attempt})
	}
	out.Signature = signature
	return out, nil
}

// workflowRun is the documented subset of GET /repos/{o}/{r}/actions/runs/{id}.
type workflowRun struct {
	ID         int64  `json:"id"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	RunAttempt int64  `json:"run_attempt"`
}

// runCompleted reads one workflow run of the expected head and reports
// whether it has completed, and its current attempt.
func (c *Client) runCompleted(ctx context.Context, e mergegate.Expected, id int64) (bool, int64, error) {
	var run workflowRun
	if err := c.getJSON(ctx, "/actions/runs/"+strconv.FormatInt(id, 10), &run); err != nil {
		return false, 0, err
	}
	if run.ID != id || run.HeadSHA != e.HeadSHA || run.RunAttempt <= 0 || run.Status == "" {
		return false, 0, ErrUnavailable
	}
	return run.Status == "completed", run.RunAttempt, nil
}

// scanned is the cached classification of one completed failed job: its
// job record and the signature its log matched. A completed job and its
// log never change, so while the controller waits (a workflow run still in
// progress, a re-run not shown yet) a poll reads only the workflow runs.
type scanned struct {
	job       job
	signature string
}

// maxScanned bounds the cache; when full it is emptied.
const maxScanned = 256

var scans = struct {
	sync.Mutex
	byJob map[string]scanned
}{byJob: map[string]scanned{}}

// classified reads one failed job and matches its log, or returns the
// cached result for the job on the expected head.
func (c *Client) classified(ctx context.Context, e mergegate.Expected, id int64) (job, string, error) {
	key := c.repository + "/" + e.HeadSHA + "/" + strconv.FormatInt(id, 10)
	scans.Lock()
	hit, ok := scans.byJob[key]
	scans.Unlock()
	if ok {
		return hit.job, hit.signature, nil
	}
	j, err := c.job(ctx, e, id)
	if err != nil {
		return job{}, "", err
	}
	signature, err := c.scanLog(ctx, id)
	if err != nil {
		return job{}, "", err
	}
	scans.Lock()
	if len(scans.byJob) >= maxScanned {
		scans.byJob = map[string]scanned{}
	}
	scans.byJob[key] = scanned{job: j, signature: signature}
	scans.Unlock()
	return j, signature, nil
}

// getJSON reads one bounded JSON object of the repository's API.
func (c *Client) getJSON(ctx context.Context, suffix string, v any) error {
	req, err := c.request(ctx, http.MethodGet, suffix)
	if err != nil {
		return ErrUnavailable
	}
	response, err := c.http.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return refusal(response)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 256<<10+1))
	if err != nil || len(raw) > 256<<10 || !utf8.Valid(raw) || json.Unmarshal(raw, v) != nil {
		return ErrUnavailable
	}
	return nil
}

// Rerun requests the re-run of the failed jobs of each classified workflow
// run (POST /repos/{o}/{r}/actions/runs/{id}/rerun-failed-jobs, which needs
// the Actions write permission). The caller records the re-run in the merge
// journal before calling it, so it is requested at most once per head.
func (c *Client) Rerun(ctx context.Context, cls Classification) error {
	ids := cls.workflowRuns()
	if c == nil || !cls.Infrastructure() || !cls.RunsCompleted || len(ids) == 0 || len(ids) > MaxRuns {
		return ErrUnavailable
	}
	for _, id := range ids {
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
		if response.StatusCode != http.StatusCreated {
			e = refusal(response)
			response.Body.Close()
			return e
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		response.Body.Close()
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

// refusal classifies a forge response that is not the expected success:
// 401 and a 403 naming a missing permission are ErrPermission; 429, and a
// 403 of the primary or secondary rate limit (an exhausted
// X-RateLimit-Remaining, a Retry-After header or a rate limit message), are
// ErrRateLimited; a 403 of a run that cannot be re-run ("cannot be
// retried") is ErrNotRetryable; any other 403, and 409, are ErrRefused; the rest is
// ErrUnavailable. It reads at most 4 KiB of the body for the message, which
// is only matched, never returned or logged.
func refusal(response *http.Response) error {
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return ErrPermission
	case http.StatusTooManyRequests:
		return ErrRateLimited
	case http.StatusConflict:
		return ErrRefused
	case http.StatusForbidden:
	default:
		return ErrUnavailable
	}
	var body struct {
		Message string `json:"message"`
	}
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	_ = json.Unmarshal(raw, &body)
	message := strings.ToLower(body.Message)
	switch {
	case response.Header.Get("X-RateLimit-Remaining") == "0" || response.Header.Get("Retry-After") != "" || strings.Contains(message, "rate limit"):
		return ErrRateLimited
	case strings.Contains(message, "not accessible by") || strings.Contains(message, "must have admin rights") || strings.Contains(message, "permission"):
		return ErrPermission
	case strings.Contains(message, "cannot be retried"):
		return ErrNotRetryable
	}
	return ErrRefused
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
	if response.StatusCode == http.StatusNotFound {
		return job{}, c.hiddenJob(ctx, id)
	}
	if response.StatusCode != http.StatusOK {
		return job{}, refusal(response)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 256<<10+1))
	if err != nil || len(raw) > 256<<10 || !utf8.Valid(raw) {
		return job{}, ErrUnavailable
	}
	var j job
	if json.Unmarshal(raw, &j) != nil || j.ID != id || j.RunID <= 0 || j.RunAttempt <= 0 || j.HeadSHA != e.HeadSHA || j.Status != "completed" || j.Conclusion == "success" ||
		!strings.HasSuffix(j.CheckRunURL, "/repos/"+c.repository+"/check-runs/"+strconv.FormatInt(id, 10)) {
		return job{}, ErrUnavailable
	}
	return j, nil
}

// hiddenJob tells a job the credential may not read from a missing one,
// after GET .../actions/jobs/{id} answered 404: on a private repository a
// credential without Actions read gets 404, not 403. When the job's check
// run (the same ID) is readable with the merge gate's checks permission and
// reported by GitHub Actions, the job exists and is hidden: ErrPermission.
// Otherwise it is missing: ErrUnavailable.
func (c *Client) hiddenJob(ctx context.Context, id int64) error {
	var run struct {
		ID  int64 `json:"id"`
		App struct {
			ID int64 `json:"id"`
		} `json:"app"`
	}
	if c.getJSON(ctx, "/check-runs/"+strconv.FormatInt(id, 10), &run) != nil || run.ID != id || run.App.ID != ActionsAppID {
		return ErrUnavailable
	}
	return ErrPermission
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
	if response.StatusCode != http.StatusFound {
		e = refusal(response)
		response.Body.Close()
		return "", e
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	response.Body.Close()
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
