// Package ghrest is the single owner of the GitHub REST access contract:
// request headers, JSON bodies, the error shape, retries, rate-limit waiting
// and the shared core rate budget. Every caller of the GitHub REST API (the
// merge queue forge, the capacity issue filer, the workflow-dispatch trigger
// and the ghactions read path) goes through Client.Do, so a contract change (an auth header, an
// API version bump, a retry policy, a different API root, rate-budget
// participation) lands in one place instead of being repeated per caller.
//
// The package is a leaf: its only dependency in this repository is the
// internal/redact credential redactor, which the forge REST client shares so
// both clients keep one redaction contract. It takes the budget and retry
// accounting it reports to through the small BudgetObserver and RetryObserver
// interfaces, which the ghactions process-wide accounting implements.
package ghrest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/redact"
)

// Defaults every caller shares.
const (
	// DefaultBaseURL is the github.com REST root. GitHub Enterprise
	// deployments pass their own root instead, for example
	// https://ghe.example.com/api/v3.
	DefaultBaseURL = "https://api.github.com"
	// APIVersion is the REST contract version GitHub documents for the
	// X-GitHub-Api-Version header.
	APIVersion = "2022-11-28"
	// UserAgent names the client; GitHub requires one.
	UserAgent = "buzzsaw"
	// MaxErrBody bounds how much of an error response body an APIError
	// quotes, so a bloated error page cannot flood the caller's log.
	MaxErrBody = 300

	httpTimeout = 30 * time.Second
	// DefaultMaxAttempts is how many attempts one call makes on a transport
	// error or a 5xx response when MaxAttempts is unset.
	DefaultMaxAttempts = 3
	baseBackoff        = time.Second
	// DefaultMaxRateWait is the longest rate-limit reset a caller waits out
	// before the call fails. It is the merge queue's policy: a reset further
	// off than a quarter hour fails the call rather than stalling it.
	DefaultMaxRateWait = 15 * time.Minute
	// secondaryLimitWait is how long to wait when GitHub's secondary limits
	// answer without a machine-readable header.
	secondaryLimitWait = time.Minute
	// RateLimitSlack is added to an advertised reset time before a call
	// resumes, so it does not land a moment before the budget refills.
	RateLimitSlack = 2 * time.Second
	// rateWaitLogThreshold is how long a rate-limit wait must run before it
	// is logged; shorter waits are normal pacing and would only add noise.
	rateWaitLogThreshold = 30 * time.Second
)

// ErrDryRun is returned for a write attempted on a dry-run client.
var ErrDryRun = errors.New("github: dry run, write refused")

// APIError is a non-2xx GitHub response, quoting a bounded prefix of the body
// so the host's reason reaches the caller's log instead of only the status.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("github: HTTP %d", e.Status)
	}
	return fmt.Sprintf("github: HTTP %d: %s", e.Status, e.Body)
}

// Status returns the HTTP status carried by err, or 0.
func Status(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// BudgetObserver receives the core rate budget a response advertised. The
// ghactions process-wide budget implements it, so every GitHub caller can
// report into the one budget /metrics exposes.
type BudgetObserver interface {
	Observe(remaining int, reset time.Time)
}

// RetryObserver counts retried requests: transport errors and upstream 5xx
// responses. The ghactions process-wide accounting implements it, so
// /metrics counts every caller's retries.
type RetryObserver interface {
	ObserveTransportError()
	ObserveUpstreamError()
}

// Client is one GitHub REST API root. The zero value works: it targets
// DefaultBaseURL with no token, no retries beyond the default and no budget
// reporting. A Client is safe for concurrent use.
type Client struct {
	// BaseURL is the API root; empty means DefaultBaseURL.
	BaseURL string
	Token   string
	// TokenSource, when set, supplies the token per request (GitHub App
	// installation tokens that refresh); it replaces Token.
	TokenSource func(context.Context) (string, error)
	HTTP        *http.Client
	// DryRun refuses every non-GET request, so an adapter can watch a live
	// repository without any chance of writing to it.
	DryRun bool
	// Budget, when set, receives every observed core rate budget.
	Budget BudgetObserver
	// Retries, when set, counts retried transport errors and 5xx responses.
	Retries RetryObserver
	// MaxAttempts caps the attempts one call makes on a transport error or a
	// 5xx response; 0 means DefaultMaxAttempts, 1 means no retry.
	MaxAttempts int
	// RetryRateLimited makes a call that hits a spent rate limit wait out the
	// reset (up to MaxRateWait) and try again within its MaxAttempts, instead
	// of failing and leaving the wait to the next call. The ghactions read
	// path sets it, so one spent budget does not abort a whole measurement.
	RetryRateLimited bool
	// MaxRateWait caps how long a spent rate limit is waited out before the
	// call fails. 0 fails at once, for callers that retry on their own
	// schedule (the capacity filer's tick); DefaultMaxRateWait waits out any
	// reset due within a quarter hour (the merge queue).
	MaxRateWait time.Duration
	// Log, when set, receives one line when a rate-limit wait long enough to
	// look like a stall begins, so an operator can tell a spent budget from
	// an unreachable host.
	Log func(format string, args ...any)
	// Debugf, when set, logs each retried transport error or upstream 5xx
	// response, so raising the log level names the degradation as it happens.
	Debugf func(format string, args ...any)
	// Sleep and Now are replaceable in tests.
	Sleep func(ctx context.Context, d time.Duration) error
	Now   func() time.Time

	mu        sync.Mutex
	until     time.Time // do not call the API before this: the rate limit is spent
	remaining int       // last X-RateLimit-Remaining seen
	reset     time.Time // last X-RateLimit-Reset seen
	known     bool      // a budget has been observed at all
}

// Do sends one REST call: method and path relative to BaseURL (the path may
// carry a leading slash and a query), in marshalled as a JSON request body
// and out, when non-nil, filled from a 2xx response body. It returns the HTTP
// status.
//
// Writes are refused on a dry-run client. A spent rate limit fails the call
// once noted (or, with RetryRateLimited, is retried), and the next attempt
// waits out the reset up to MaxRateWait.
// Transport errors and 5xx responses are retried up to MaxAttempts times
// with exponential backoff.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) (int, error) {
	if c.DryRun && method != http.MethodGet {
		return 0, ErrDryRun
	}
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return 0, err
		}
	}
	u := strings.TrimRight(c.baseURL(), "/") + "/" + strings.TrimPrefix(path, "/")
	attempts := c.maxAttempts()
	var lastErr error
	var lastStatus int
	for attempt := 0; attempt < attempts; attempt++ {
		if err := c.waitRateLimit(ctx); err != nil {
			return lastStatus, err
		}
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, rd)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", APIVersion)
		req.Header.Set("User-Agent", UserAgent)
		tok := c.Token
		if c.TokenSource != nil {
			t, err := c.TokenSource(ctx)
			if err != nil {
				return 0, err
			}
			tok = t
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http().Do(req)
		if err != nil {
			lastErr, lastStatus = err, 0
			if attempt == attempts-1 {
				break
			}
			c.countTransport()
			c.logRetry(path, attempts, attempt, err.Error())
			if serr := c.sleep(ctx, backoff(attempt)); serr != nil {
				return 0, serr
			}
			continue
		}
		b, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr != nil {
			lastErr, lastStatus = rerr, resp.StatusCode
			continue
		}
		lastStatus = resp.StatusCode
		c.noteBudget(resp)
		switch {
		case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests:
			until, limited := c.noteRateLimit(resp, b)
			if !limited {
				return resp.StatusCode, newAPIError(resp.StatusCode, b, tok)
			}
			// The limit is spent: fail this call, or with RetryRateLimited try
			// again; either way the next attempt waits out the reset instead of
			// burning requests that can only fail.
			limitErr := fmt.Errorf("github %s: rate limited until %s: %w",
				path, until.Format(time.RFC3339), newAPIError(resp.StatusCode, b, tok))
			if c.RetryRateLimited && attempt < attempts-1 {
				lastErr = limitErr
				continue
			}
			return resp.StatusCode, limitErr
		case resp.StatusCode >= 500:
			lastErr = newAPIError(resp.StatusCode, b, tok)
			if attempt < attempts-1 {
				c.countUpstream()
				c.logRetry(path, attempts, attempt, resp.Status)
				if serr := c.sleep(ctx, backoff(attempt)); serr != nil {
					return lastStatus, serr
				}
			}
		case resp.StatusCode >= 300:
			return resp.StatusCode, newAPIError(resp.StatusCode, b, tok)
		default:
			if out != nil && len(b) > 0 {
				if err := json.Unmarshal(b, out); err != nil {
					return resp.StatusCode, err
				}
			}
			return resp.StatusCode, nil
		}
	}
	if attempts > 1 && lastErr != nil {
		lastErr = fmt.Errorf("github %s: giving up after %d attempts: %w", path, attempts, lastErr)
	}
	return lastStatus, lastErr
}

// RateBudget is the latest core budget this client observed: the remaining
// request count, the reset time, and whether any budget was observed at all.
func (c *Client) RateBudget() (remaining int, reset time.Time, known bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remaining, c.reset, c.known
}

// noteBudget records the core rate budget the response advertised, both on
// this client (RateBudget) and on the shared Budget observer when set.
// Search and other resources have their own small budgets; tracking them
// here would make every core call wait for a reset it does not need.
// The remaining count alone marks the budget known, and the reset time is
// recorded only when the response carries it; the shared observer is told
// only when both were present, which is what the process-wide accounting
// has always required.
func (c *Client) noteBudget(resp *http.Response) {
	if res := resp.Header.Get("X-RateLimit-Resource"); res != "" && res != "core" {
		return
	}
	rem, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining"))
	if err != nil {
		return
	}
	reset, resetErr := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64)
	c.mu.Lock()
	c.remaining, c.known = rem, true
	if resetErr == nil {
		c.reset = time.Unix(reset, 0)
	}
	c.mu.Unlock()
	if c.Budget != nil && resetErr == nil {
		c.Budget.Observe(rem, time.Unix(reset, 0))
	}
}

// noteRateLimit records when a spent limit resets, so every later call waits
// instead of burning requests that can only fail. It reports whether the
// response means a spent limit at all, and when that limit resets.
func (c *Client) noteRateLimit(resp *http.Response, body []byte) (time.Time, bool) {
	var until time.Time
	if ra, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
		until = c.now().Add(time.Duration(ra) * time.Second)
	} else if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			until = time.Unix(reset, 0).Add(RateLimitSlack)
		}
	}
	if until.IsZero() && strings.Contains(strings.ToLower(string(body)), "rate limit") {
		until = c.now().Add(secondaryLimitWait) // secondary limit without headers
	}
	if until.IsZero() {
		return time.Time{}, false
	}
	c.mu.Lock()
	if until.After(c.until) {
		c.until = until
	}
	c.mu.Unlock()
	return until, true
}

// waitRateLimit blocks until the recorded reset, so a spent budget is not
// burned on requests that can only fail. A reset further off than MaxRateWait
// fails the call instead of stalling it.
func (c *Client) waitRateLimit(ctx context.Context) error {
	c.mu.Lock()
	until := c.until
	c.mu.Unlock()
	d := until.Sub(c.now())
	if d <= 0 {
		return nil
	}
	if d > c.MaxRateWait {
		return fmt.Errorf("github rate limit spent: reset in %s exceeds max wait %s (measured from response headers)",
			d.Round(time.Second), c.MaxRateWait)
	}
	if d > rateWaitLogThreshold {
		c.logf("github: rate budget spent, waiting %s until reset at %s (measured from response headers)",
			d.Round(time.Second), until.UTC().Format(time.RFC3339))
	}
	return c.sleep(ctx, d)
}

// logf writes one diagnostic when Log is set.
func (c *Client) logf(format string, args ...any) {
	if c.Log != nil {
		c.Log(format, args...)
	}
}

// logRetry reports one retried attempt at debug verbosity, naming the path,
// the failure and the backoff, so raising the log level shows an upstream
// degradation as it happens instead of only as slow requests or 502s. The
// retry is always counted regardless of the log level.
func (c *Client) logRetry(path string, attempts, attempt int, cause string) {
	if c.Debugf == nil {
		return
	}
	c.Debugf("github %s: attempt %d of %d failed: %s; retrying in %s", path, attempt+1, attempts, cause, backoff(attempt))
}

func (c *Client) countTransport() {
	if c.Retries != nil {
		c.Retries.ObserveTransportError()
	}
}

func (c *Client) countUpstream() {
	if c.Retries != nil {
		c.Retries.ObserveUpstreamError()
	}
}

// newAPIError builds the error for a non-2xx response, quoting a bounded
// prefix of the body. tok, when set, is redacted first, because a
// misbehaving endpoint can echo what it was given.
func newAPIError(status int, body []byte, tok string) *APIError {
	msg := strings.TrimSpace(string(body[:min(len(body), MaxErrBody)]))
	msg = redact.Cred(msg, tok)
	return &APIError{Status: status, Body: msg}
}

func (c *Client) baseURL() string {
	if c.BaseURL == "" {
		return DefaultBaseURL
	}
	return c.BaseURL
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return defaultHTTPClient
}

var defaultHTTPClient = &http.Client{Timeout: httpTimeout}

func (c *Client) maxAttempts() int {
	if c.MaxAttempts > 0 {
		return c.MaxAttempts
	}
	return DefaultMaxAttempts
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func backoff(attempt int) time.Duration { return baseBackoff << attempt }
