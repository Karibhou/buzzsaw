package ghactions

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hivecommons/buzzsaw/internal/envknob"
	"github.com/hivecommons/buzzsaw/internal/ghrest"
	"github.com/hivecommons/buzzsaw/internal/ghtoken"
	"github.com/hivecommons/buzzsaw/internal/oplog"
)

// API is the GitHub REST surface the adapter needs. Tests use a fake.
type API interface {
	// Get fetches path (relative to the API root) and decodes JSON into v.
	Get(ctx context.Context, path string, v any) error
}

const (
	defaultBaseURL   = ghrest.DefaultBaseURL
	maxRateLimitWait = ghrest.DefaultMaxRateWait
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

// Client is the GitHub REST client of the measure, diagnose and serve read
// path. The transport (headers, JSON decoding, retries, rate-limit waiting,
// budget and retry accounting, credential redaction in error bodies) is
// ghrest.Client.Do, the single owner of that contract; Client adds only the
// RateFloor pre-call wait on the shared core budget. Set the fields before
// the first Get: the ghrest client is built from them once.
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

	restOnce sync.Once
	rest     *ghrest.Client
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
	return envknob.NonNegativeInt(RateFloorEnv, defaultRateFloor)
}

// throttle waits for the rate-limit reset when the last response showed the
// remaining budget at or below the floor, or fails if the reset is too far off.
func (c *Client) throttle(ctx context.Context) error {
	remaining, reset, known := c.budget.Get()
	if !known || remaining > c.RateFloor {
		return nil
	}
	wait := reset.Sub(c.Now()) + ghrest.RateLimitSlack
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

// NewClient builds a client for api.github.com.
func NewClient(token string) *Client {
	return &Client{BaseURL: defaultBaseURL, Token: token, Sleep: sleepCtx, Now: time.Now, RateFloor: rateFloor(), Logf: oplog.Warnf, Debugf: oplog.Debugf, budget: DefaultBudget, retries: DefaultRetries}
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
	if err := c.throttle(ctx); err != nil {
		return err
	}
	_, err := c.restClient().Do(ctx, http.MethodGet, path, nil, v)
	var apiErr *ghrest.APIError
	if errors.As(err, &apiErr) && err == error(apiErr) {
		// A bare APIError does not name the request; the caller's log should.
		return fmt.Errorf("github %s: %w", path, err)
	}
	return err
}

// restClient builds, once, the ghrest client that carries every request,
// wired to this client's shared budget and retry accounting.
func (c *Client) restClient() *ghrest.Client {
	c.restOnce.Do(func() {
		c.rest = &ghrest.Client{
			BaseURL:          c.BaseURL,
			Token:            c.Token,
			HTTP:             c.HTTP,
			Budget:           c.budget,
			Retries:          c.retries,
			MaxRateWait:      maxRateLimitWait,
			RetryRateLimited: true,
			Log:              c.Logf,
			Debugf:           c.Debugf,
			Sleep:            c.Sleep,
			Now:              c.Now,
		}
	})
	return c.rest
}
