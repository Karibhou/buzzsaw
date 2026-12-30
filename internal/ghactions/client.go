package ghactions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/ghtoken"
	"github.com/hivecommons/buzzsaw/internal/oplog"
)

// API is the GitHub REST surface the adapter needs. Tests use a fake.
type API interface {
	// Get fetches path (relative to the API root) and decodes JSON into v.
	Get(ctx context.Context, path string, v any) error
}

const (
	defaultBaseURL    = "https://api.github.com"
	maxAttempts       = 5
	baseBackoff       = time.Second
	maxRateLimitWait  = 15 * time.Minute
	requestTimeout    = 60 * time.Second
	rateLimitSlack    = time.Second
	httpStatusLimited = 429
)

// waitLogThreshold is the shortest rate-limit wait worth a log line; below it
// a wait reads as ordinary latency.
const waitLogThreshold = 30 * time.Second

// Token resolves a GitHub token from GH_TOKEN, then `gh auth token`, through
// the shared ghtoken contract. GITHUB_TOKEN is deliberately not consulted and
// is removed from the gh environment so gh uses its stored credentials.
func Token() (string, error) {
	return TokenForURL("")
}

// TokenForURL is Token for callers that name the API base URL they will call
// (unstick's and loop's GitHub Enterprise --api-url): the gh fallback asks
// for that URL's host credential, so it cannot hand back one stored for a
// different instance. An empty URL means github.com.
func TokenForURL(apiURL string) (string, error) {
	return ghtoken.ResolveForURL(apiURL, ghtoken.GHTokenEnv)
}

// Budget is the GitHub core rate-limit budget as last observed: the remaining
// request count and the reset time. The budget belongs to the token, not to
// any one client, so clients built by NewClient share DefaultBudget instead
// of discarding their view after each computation; tests isolate with a
// private Budget.
type Budget struct {
	mu        sync.Mutex
	remaining int
	reset     time.Time
	known     bool
}

// Observe records the latest observed core budget.
func (b *Budget) Observe(remaining int, reset time.Time) {
	b.mu.Lock()
	b.remaining, b.reset, b.known = remaining, reset, true
	b.mu.Unlock()
}

// Get returns the last observed core budget: the remaining request count, the
// reset time, and whether any budget has been observed at all.
func (b *Budget) Get() (remaining int, reset time.Time, known bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.remaining, b.reset, b.known
}

// DefaultBudget is the process-wide core rate-limit budget every client
// NewClient builds reads and writes; serve exposes it at /metrics.
var DefaultBudget = &Budget{}

// Retries is the GitHub retry accounting as cumulatively observed: how many
// transport errors and upstream 5xx responses clients have retried. Like the
// core budget, the counters belong to the process, not to any one client, so
// clients built by NewClient share DefaultRetries; tests isolate with a
// private Retries.
type Retries struct {
	transport atomic.Uint64
	upstream  atomic.Uint64
}

// ObserveTransportError counts one retried transport-level failure.
func (r *Retries) ObserveTransportError() { r.transport.Add(1) }

// ObserveUpstreamError counts one retried upstream 5xx response.
func (r *Retries) ObserveUpstreamError() { r.upstream.Add(1) }

// Snapshot returns the cumulative counts of transport-error and upstream-5xx
// retries.
func (r *Retries) Snapshot() (transport, upstream uint64) {
	return r.transport.Load(), r.upstream.Load()
}

// DefaultRetries is the process-wide GitHub retry accounting every client
// NewClient builds counts into; serve exposes it at /metrics.
var DefaultRetries = &Retries{}

// Client is a minimal authenticated GitHub REST client with retry and
// rate-limit handling.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	// Sleep is replaceable in tests.
	Sleep func(ctx context.Context, d time.Duration) error
	// Now is replaceable in tests.
	Now func() time.Time
	// RateFloor is the remaining-request count at or below which calls wait for the reset.
	RateFloor int
	// Logf reports rate-limit waits longer than waitLogThreshold; tests may
	// replace or silence it.
	Logf func(format string, args ...any)
	// Debugf logs each retried transport error or upstream 5xx response, so
	// raising BUZZSAW_LOG_LEVEL=debug names the degradation as it happens;
	// tests may replace or silence it.
	Debugf func(format string, args ...any)

	// budget is the shared rate-limit view this client reads and writes.
	budget *Budget
	// retries is the shared retry accounting this client counts into.
	retries *Retries
}

// RateLimit returns the core rate-limit budget this client shares: the
// remaining request count, the reset time, and whether any budget has been
// observed at all.
func (c *Client) RateLimit() (remaining int, reset time.Time, known bool) {
	return c.budget.Get()
}

// RateFloorEnv overrides the default rate-limit floor.
const RateFloorEnv = "BUZZSAW_RATE_FLOOR"

const defaultRateFloor = 100

// RateFloor is the configured rate-limit floor.
func RateFloor() int { return rateFloor() }

func rateFloor() int {
	if n, err := strconv.Atoi(os.Getenv(RateFloorEnv)); err == nil && n >= 0 {
		return n
	}
	return defaultRateFloor
}

// throttle waits for the rate-limit reset when the last response showed the
// remaining budget at or below the floor, or fails if the reset is too far off.
func (c *Client) throttle(ctx context.Context) error {
	remaining, reset, known := c.budget.Get()
	if !known || remaining > c.RateFloor {
		return nil
	}
	wait := reset.Sub(c.Now()) + rateLimitSlack
	if wait <= 0 {
		return nil
	}
	if wait > maxRateLimitWait {
		return fmt.Errorf("github rate limit nearly exhausted: reset in %s exceeds max wait %s", wait.Round(time.Second), maxRateLimitWait)
	}
	c.logWait("github rate limit low", wait, reset)
	return c.Sleep(ctx, wait)
}

// logWait reports a rate-limit wait above waitLogThreshold, naming the wait
// duration and the reset time, so a slow or hung-looking call is not mistaken
// for an upstream outage.
func (c *Client) logWait(reason string, wait time.Duration, reset time.Time) {
	if c.Logf == nil || wait <= waitLogThreshold {
		return
	}
	if reset.IsZero() {
		c.Logf("%s: waiting %s", reason, wait.Round(time.Second))
		return
	}
	c.Logf("%s: waiting %s, rate limit resets at %s", reason, wait.Round(time.Second), reset.UTC().Format(time.RFC3339))
}

// logRetry reports one retried attempt at debug verbosity, naming the path,
// the failure and the backoff, so raising BUZZSAW_LOG_LEVEL=debug shows an
// upstream degradation as it happens instead of only as slow requests or
// 502s. The retry is always counted regardless of the log level.
func (c *Client) logRetry(path string, attempt int, cause string) {
	if c.Debugf == nil {
		return
	}
	c.Debugf("github %s: attempt %d of %d failed: %s; retrying in %s", path, attempt+1, maxAttempts, cause, backoff(attempt))
}

func (c *Client) observe(resp *http.Response) {
	// Search and other resources have their own small budgets; tracking them
	// here would make every core call wait for a reset it does not need.
	if res := resp.Header.Get("X-RateLimit-Resource"); res != "" && res != "core" {
		return
	}
	rem, err1 := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining"))
	reset, err2 := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64)
	if err1 != nil || err2 != nil {
		return
	}
	c.budget.Observe(rem, time.Unix(reset, 0))
}

// NewClient builds a client for api.github.com.
func NewClient(token string) *Client {
	return &Client{BaseURL: defaultBaseURL, Token: token, HTTP: &http.Client{Timeout: requestTimeout}, Sleep: sleepCtx, Now: time.Now, RateFloor: rateFloor(), Logf: oplog.Warnf, Debugf: oplog.Debugf, budget: DefaultBudget, retries: DefaultRetries}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Get implements API.
func (c *Client) Get(ctx context.Context, path string, v any) error {
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := c.throttle(ctx); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/"+strings.TrimPrefix(path, "/"), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", "buzzsaw")
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = err
			c.retries.ObserveTransportError()
			c.logRetry(path, attempt, err.Error())
			if serr := c.Sleep(ctx, backoff(attempt)); serr != nil {
				return serr
			}
			continue
		}
		body, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr != nil {
			lastErr = rerr
			continue
		}
		switch {
		case resp.StatusCode == http.StatusOK:
			c.observe(resp)
			return json.Unmarshal(body, v)
		case resp.StatusCode == http.StatusForbidden || resp.StatusCode == httpStatusLimited:
			wait, reset, limited := c.rateLimitWait(resp)
			if !limited {
				return fmt.Errorf("github %s: %d: %s", path, resp.StatusCode, trim(body))
			}
			if wait > maxRateLimitWait {
				return fmt.Errorf("github rate limit: reset in %s exceeds max wait %s", wait.Round(time.Second), maxRateLimitWait)
			}
			c.logWait("github rate limited", wait, reset)
			lastErr = fmt.Errorf("rate limited, waiting %s", wait.Round(time.Second))
			if serr := c.Sleep(ctx, wait); serr != nil {
				return serr
			}
		case resp.StatusCode >= 500:
			lastErr = fmt.Errorf("github %s: %d", path, resp.StatusCode)
			c.retries.ObserveUpstreamError()
			c.logRetry(path, attempt, resp.Status)
			if serr := c.Sleep(ctx, backoff(attempt)); serr != nil {
				return serr
			}
		default:
			return fmt.Errorf("github %s: %d: %s", path, resp.StatusCode, trim(body))
		}
	}
	return fmt.Errorf("github %s: giving up after %d attempts: %w", path, maxAttempts, lastErr)
}

// rateLimitWait reports how long to wait when the response is a rate limit,
// and the reset time the response named, if any.
func (c *Client) rateLimitWait(resp *http.Response) (wait time.Duration, reset time.Time, limited bool) {
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if s, err := strconv.Atoi(ra); err == nil {
			return time.Duration(s)*time.Second + rateLimitSlack, time.Time{}, true
		}
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if r, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			w := time.Unix(r, 0).Sub(c.Now())
			return max(w, 0) + rateLimitSlack, time.Unix(r, 0), true
		}
	}
	return 0, time.Time{}, false
}

func backoff(attempt int) time.Duration { return baseBackoff << attempt }

func trim(b []byte) string {
	const maxLen = 200
	s := strings.TrimSpace(string(b))
	if len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}
