package ghactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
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

// Token resolves a GitHub token from GH_TOKEN, then `gh auth token`.
// GITHUB_TOKEN is deliberately removed from the gh environment so gh uses its
// stored credentials.
func Token() (string, error) {
	if t := strings.TrimSpace(os.Getenv("GH_TOKEN")); t != "" {
		return t, nil
	}
	cmd := exec.Command("gh", "auth", "token")
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GITHUB_TOKEN=") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return "", errors.New("no GitHub token: set GH_TOKEN or run `gh auth login`")
	}
	t := strings.TrimSpace(string(out))
	if t == "" {
		return "", errors.New("no GitHub token: `gh auth token` returned nothing")
	}
	return t, nil
}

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

	mu        sync.Mutex
	remaining int
	reset     time.Time
	known     bool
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
	c.mu.Lock()
	low := c.known && c.remaining <= c.RateFloor
	wait := c.reset.Sub(c.Now()) + rateLimitSlack
	c.mu.Unlock()
	if !low || wait <= 0 {
		return nil
	}
	if wait > maxRateLimitWait {
		return fmt.Errorf("github rate limit nearly exhausted: reset in %s exceeds max wait %s", wait.Round(time.Second), maxRateLimitWait)
	}
	return c.Sleep(ctx, wait)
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
	c.mu.Lock()
	c.remaining, c.reset, c.known = rem, time.Unix(reset, 0), true
	c.mu.Unlock()
}

// NewClient builds a client for api.github.com.
func NewClient(token string) *Client {
	return &Client{BaseURL: defaultBaseURL, Token: token, HTTP: &http.Client{Timeout: requestTimeout}, Sleep: sleepCtx, Now: time.Now, RateFloor: rateFloor()}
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
			wait, limited := c.rateLimitWait(resp)
			if !limited {
				return fmt.Errorf("github %s: %d: %s", path, resp.StatusCode, trim(body))
			}
			if wait > maxRateLimitWait {
				return fmt.Errorf("github rate limit: reset in %s exceeds max wait %s", wait.Round(time.Second), maxRateLimitWait)
			}
			lastErr = fmt.Errorf("rate limited, waiting %s", wait.Round(time.Second))
			if serr := c.Sleep(ctx, wait); serr != nil {
				return serr
			}
		case resp.StatusCode >= 500:
			lastErr = fmt.Errorf("github %s: %d", path, resp.StatusCode)
			if serr := c.Sleep(ctx, backoff(attempt)); serr != nil {
				return serr
			}
		default:
			return fmt.Errorf("github %s: %d: %s", path, resp.StatusCode, trim(body))
		}
	}
	return fmt.Errorf("github %s: giving up after %d attempts: %w", path, maxAttempts, lastErr)
}

// rateLimitWait reports how long to wait when the response is a rate limit.
func (c *Client) rateLimitWait(resp *http.Response) (time.Duration, bool) {
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if s, err := strconv.Atoi(ra); err == nil {
			return time.Duration(s)*time.Second + rateLimitSlack, true
		}
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			w := time.Unix(reset, 0).Sub(c.Now())
			return max(w, 0) + rateLimitSlack, true
		}
	}
	return 0, false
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
