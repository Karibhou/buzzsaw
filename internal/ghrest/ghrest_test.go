package ghrest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeBudget records the budgets a client observes.
type fakeBudget struct {
	remaining int
	reset     time.Time
	calls     int
}

func (b *fakeBudget) Observe(remaining int, reset time.Time) {
	b.remaining, b.reset, b.calls = remaining, reset, b.calls+1
}

// fakeRetries records the retries a client counts.
type fakeRetries struct {
	transport, upstream int
}

func (r *fakeRetries) ObserveTransportError() { r.transport++ }
func (r *fakeRetries) ObserveUpstreamError()  { r.upstream++ }

// recordingSleep returns a Sleep that captures wait durations instead of
// sleeping, so retry and rate-limit tests run instantly.
func recordingSleep(waits *[]time.Duration) func(context.Context, time.Duration) error {
	return func(_ context.Context, d time.Duration) error {
		*waits = append(*waits, d)
		return nil
	}
}

// newServer serves one handler and closes on test cleanup.
func newServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestDoSendsGitHubContract(t *testing.T) {
	var gotReq *http.Request
	var gotBody string
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotReq = r
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusNoContent)
	})
	cases := []struct {
		name      string
		baseURL   string
		path      string
		wantURL   string
		token     string
		wantAuth  string
		in        any
		wantBody  string
		wantCTSet bool
	}{
		{name: "path without leading slash", baseURL: srv.URL, path: "repos/o/r/issues",
			wantURL: "/repos/o/r/issues", token: "tok", wantAuth: "Bearer tok"},
		{name: "path with leading slash and query", baseURL: srv.URL + "/", path: "/repos/o/r/issues?state=open&page=2",
			wantURL: "/repos/o/r/issues", token: "tok", wantAuth: "Bearer tok"},
		{name: "body sets content type and marshals json", baseURL: srv.URL, path: "/repos/o/r/issues",
			wantURL: "/repos/o/r/issues", token: "tok", wantAuth: "Bearer tok",
			in: map[string]string{"body": "hi"}, wantBody: `{"body":"hi"}`, wantCTSet: true},
		{name: "no token sends no authorization header", baseURL: srv.URL, path: "/x",
			wantURL: "/x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{BaseURL: tc.baseURL, Token: tc.token, HTTP: srv.Client()}
			status, err := c.Do(context.Background(), http.MethodPost, tc.path, tc.in, nil)
			if err != nil || status != http.StatusNoContent {
				t.Fatalf("status=%d err=%v", status, err)
			}
			if gotReq == nil {
				t.Fatal("no request seen")
			}
			if gotReq.URL.Path != tc.wantURL {
				t.Fatalf("path=%s want %s", gotReq.URL.Path, tc.wantURL)
			}
			if tc.name == "path with leading slash and query" {
				if q := gotReq.URL.Query(); q.Get("state") != "open" || q.Get("page") != "2" {
					t.Fatalf("query=%v", q)
				}
			}
			for k, want := range map[string]string{
				"Accept":               "application/vnd.github+json",
				"X-GitHub-Api-Version": APIVersion,
				"User-Agent":           UserAgent,
			} {
				if got := gotReq.Header.Get(k); got != want {
					t.Fatalf("header %s=%q want %q", k, got, want)
				}
			}
			if got := gotReq.Header.Get("Authorization"); got != tc.wantAuth {
				t.Fatalf("Authorization=%q want %q", got, tc.wantAuth)
			}
			if got := gotReq.Header.Get("Content-Type"); (got == "application/json") != tc.wantCTSet {
				t.Fatalf("Content-Type=%q", got)
			}
			if gotBody != tc.wantBody {
				t.Fatalf("body=%q want %q", gotBody, tc.wantBody)
			}
			gotReq, gotBody = nil, ""
		})
	}
}

func TestDoTokenSourceSuppliesTokenPerRequest(t *testing.T) {
	var auth string
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	})
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), TokenSource: func(context.Context) (string, error) {
		return "fresh", nil
	}}
	if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer fresh" {
		t.Fatalf("Authorization=%q", auth)
	}
}

func TestDoDecodesResponse(t *testing.T) {
	srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"sha":"abc"}`))
	})
	var out struct {
		SHA string `json:"sha"`
	}
	status, err := (&Client{BaseURL: srv.URL, HTTP: srv.Client()}).Do(context.Background(), http.MethodGet, "/x", nil, &out)
	if err != nil || status != http.StatusOK || out.SHA != "abc" {
		t.Fatalf("status=%d out=%+v err=%v", status, out, err)
	}
}

func TestDryRunRefusesWrites(t *testing.T) {
	c := &Client{DryRun: true}
	if _, err := c.Do(context.Background(), http.MethodPost, "/x", nil, nil); !errors.Is(err, ErrDryRun) {
		t.Fatalf("want ErrDryRun, got %v", err)
	}
}

func TestAPIError(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		token     string
		wantInMsg string
		notInMsg  string
	}{
		{name: "quotes the reason", status: http.StatusUnprocessableEntity,
			body: `{"message":"Validation Failed"}`, wantInMsg: "Validation Failed"},
		{name: "empty body names the status alone", status: http.StatusBadGateway,
			wantInMsg: "502"},
		{name: "redacts the token", status: http.StatusBadGateway,
			body: "body mentions sekrit", token: "sekrit", wantInMsg: "[redacted]", notInMsg: "sekrit"},
		{name: "a short token inside a word does not mangle the reason", status: http.StatusUnprocessableEntity,
			body: `{"message":"Update is not a fast forward"}`, token: "t",
			wantInMsg: "Update is not a fast forward"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			c := &Client{BaseURL: srv.URL, Token: tc.token, HTTP: srv.Client(), MaxAttempts: 1}
			_, err := c.Do(context.Background(), http.MethodPost, "/x", nil, nil)
			if err == nil {
				t.Fatal("want an error")
			}
			var ae *APIError
			if !errors.As(err, &ae) || ae.Status != tc.status {
				t.Fatalf("err=%v", err)
			}
			if Status(err) != tc.status {
				t.Fatalf("Status(err)=%d", Status(err))
			}
			if !strings.Contains(err.Error(), tc.wantInMsg) {
				t.Fatalf("msg=%q want %q", err.Error(), tc.wantInMsg)
			}
			if tc.notInMsg != "" && strings.Contains(err.Error(), tc.notInMsg) {
				t.Fatalf("msg=%q must not contain %q", err.Error(), tc.notInMsg)
			}
			if tc.name == "empty body names the status alone" && strings.HasSuffix(err.Error(), ": ") {
				t.Fatalf("msg=%q must not end with a colon", err.Error())
			}
		})
	}
	t.Run("body is truncated to MaxErrBody", func(t *testing.T) {
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(strings.Repeat("x", MaxErrBody*10)))
		})
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxAttempts: 1}
		_, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil)
		if err == nil {
			t.Fatal("want an error")
		}
		if n := strings.Count(err.Error(), "x"); n > MaxErrBody {
			t.Fatalf("error quotes %d body bytes, want at most %d", n, MaxErrBody)
		}
	})
}

func TestRetries(t *testing.T) {
	t.Run("5xx is retried and counted as upstream", func(t *testing.T) {
		var calls int
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(`{}`))
		})
		var waits []time.Duration
		retries := &fakeRetries{}
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Retries: retries, Sleep: recordingSleep(&waits)}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
		if calls != 2 || retries.upstream != 1 || retries.transport != 0 {
			t.Fatalf("calls=%d upstream=%d transport=%d", calls, retries.upstream, retries.transport)
		}
		if len(waits) != 1 || waits[0] != baseBackoff {
			t.Fatalf("waits=%v", waits)
		}
	})
	t.Run("a lost response body is retried", func(t *testing.T) {
		var calls int
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				// A response that ends before its Content-Length is reached
				// reads as a transport failure to the client.
				w.Header().Set("Content-Length", "100")
				w.WriteHeader(http.StatusOK)
				panic(http.ErrAbortHandler)
			}
			_, _ = w.Write([]byte(`{}`))
		})
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Sleep: recordingSleep(&waits)}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
		if calls != 2 {
			t.Fatalf("calls=%d", calls)
		}
	})
	t.Run("unreachable host is retried and counted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL
		srv.Close()
		var waits []time.Duration
		retries := &fakeRetries{}
		c := &Client{BaseURL: url, Retries: retries, Sleep: recordingSleep(&waits)}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err == nil {
			t.Fatal("want an error")
		}
		if retries.transport != DefaultMaxAttempts-1 {
			t.Fatalf("transport=%d want %d", retries.transport, DefaultMaxAttempts-1)
		}
		if retries.upstream != 0 {
			t.Fatalf("upstream=%d", retries.upstream)
		}
	})
	t.Run("exhausted attempts wrap the last error", func(t *testing.T) {
		var calls int
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusInternalServerError)
		})
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Sleep: recordingSleep(&waits)}
		_, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "giving up after 3 attempts") || Status(err) != http.StatusInternalServerError {
			t.Fatalf("err=%v", err)
		}
		if calls != 3 {
			t.Fatalf("calls=%d", calls)
		}
	})
	t.Run("MaxAttempts 1 makes a single attempt", func(t *testing.T) {
		var calls int
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusInternalServerError)
		})
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxAttempts: 1, Sleep: recordingSleep(&waits)}
		_, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil)
		if err == nil || Status(err) != http.StatusInternalServerError {
			t.Fatalf("err=%v", err)
		}
		if calls != 1 || len(waits) != 0 {
			t.Fatalf("calls=%d waits=%v", calls, waits)
		}
	})
	t.Run("cancelled context is an error", func(t *testing.T) {
		var calls int
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) { calls++ })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
		if _, err := c.Do(ctx, http.MethodGet, "/x", nil, nil); err == nil {
			t.Fatal("want an error")
		}
		if calls != 0 {
			t.Fatalf("calls=%d", calls)
		}
	})
}

func TestRateLimit(t *testing.T) {
	// limited serves tc.status with the given rate-limit headers on the
	// first call, then a plain 200.
	serve := func(t *testing.T, status int, headers map[string]string, body string) (*httptest.Server, *int) {
		calls := new(int)
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			*calls++
			if *calls == 1 {
				for k, v := range headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
				return
			}
			_, _ = w.Write([]byte(`{}`))
		})
		return srv, calls
	}
	resetHeaders := func(reset time.Time) map[string]string {
		return map[string]string{
			"X-RateLimit-Remaining": "0",
			"X-RateLimit-Reset":     fmt.Sprint(reset.Unix()),
		}
	}
	t.Run("spent limit fails the call and the next call waits for the reset", func(t *testing.T) {
		reset := time.Now().Add(10 * time.Second)
		srv, calls := serve(t, http.StatusTooManyRequests, resetHeaders(reset), "")
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRateWait: DefaultMaxRateWait, Sleep: recordingSleep(&waits)}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err == nil || !strings.Contains(err.Error(), "rate limited") {
			t.Fatalf("err=%v", err)
		}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatalf("err=%v", err)
		}
		if *calls != 2 || len(waits) != 1 {
			t.Fatalf("calls=%d waits=%v", *calls, waits)
		}
		// The wait runs to the reset plus the safety slack.
		if waits[0] < 10*time.Second || waits[0] > 13*time.Second {
			t.Fatalf("wait=%s", waits[0])
		}
	})
	t.Run("Retry-After is honored", func(t *testing.T) {
		srv, calls := serve(t, http.StatusForbidden, map[string]string{"Retry-After": "7"}, "")
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRateWait: DefaultMaxRateWait, Sleep: recordingSleep(&waits)}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err == nil || !strings.Contains(err.Error(), "rate limited") {
			t.Fatalf("err=%v", err)
		}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
		if *calls != 2 || len(waits) != 1 || waits[0] < 6*time.Second || waits[0] > 8*time.Second {
			t.Fatalf("calls=%d waits=%v", *calls, waits)
		}
	})
	t.Run("an injected Now times the wait from that clock", func(t *testing.T) {
		srv, calls := serve(t, http.StatusForbidden, map[string]string{"Retry-After": "7"}, "")
		var waits []time.Duration
		fake := time.Unix(1700000000, 0)
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRateWait: DefaultMaxRateWait,
			Sleep: recordingSleep(&waits), Now: func() time.Time { return fake }}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err == nil || !strings.Contains(err.Error(), "rate limited") {
			t.Fatalf("err=%v", err)
		}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
		// The wait is measured from the injected clock, so it is exact.
		if *calls != 2 || len(waits) != 1 || waits[0] != 7*time.Second {
			t.Fatalf("calls=%d waits=%v", *calls, waits)
		}
	})
	t.Run("a 403 without rate-limit markers is a plain API error", func(t *testing.T) {
		srv, _ := serve(t, http.StatusForbidden, nil, "forbidden for you")
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Sleep: recordingSleep(&waits)}
		_, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil)
		if err == nil || Status(err) != http.StatusForbidden || !strings.Contains(err.Error(), "forbidden for you") {
			t.Fatalf("err=%v", err)
		}
		if len(waits) != 0 {
			t.Fatalf("waits=%v", waits)
		}
	})
	t.Run("secondary limit without headers waits a minute", func(t *testing.T) {
		srv, _ := serve(t, http.StatusForbidden, nil, "You have exceeded a rate limit")
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRateWait: DefaultMaxRateWait, Sleep: recordingSleep(&waits)}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err == nil || !strings.Contains(err.Error(), "rate limited") {
			t.Fatalf("err=%v", err)
		}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
		if len(waits) != 1 || waits[0] < secondaryLimitWait-time.Second || waits[0] > secondaryLimitWait+time.Second {
			t.Fatalf("waits=%v", waits)
		}
	})
	t.Run("a wait beyond MaxRateWait fails instead of stalling", func(t *testing.T) {
		reset := time.Now().Add(time.Hour)
		srv, calls := serve(t, http.StatusTooManyRequests, resetHeaders(reset), "")
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRateWait: time.Minute, Sleep: recordingSleep(&waits)}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err == nil {
			t.Fatal("first call is rate limited")
		}
		_, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil)
		if err == nil || !strings.Contains(err.Error(), "exceeds max wait") {
			t.Fatalf("err=%v", err)
		}
		if *calls != 1 || len(waits) != 0 {
			t.Fatalf("calls=%d waits=%v", *calls, waits)
		}
	})
	t.Run("MaxRateWait 0 fails a spent limit at once", func(t *testing.T) {
		reset := time.Now().Add(time.Hour)
		srv, calls := serve(t, http.StatusTooManyRequests, resetHeaders(reset), "")
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Sleep: recordingSleep(&waits)}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err == nil {
			t.Fatal("first call is rate limited")
		}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err == nil || !strings.Contains(err.Error(), "exceeds max wait") {
			t.Fatalf("err=%v", err)
		}
		if *calls != 1 || len(waits) != 0 {
			t.Fatalf("calls=%d waits=%v", *calls, waits)
		}
	})
	t.Run("a wait long enough to look like a stall is logged", func(t *testing.T) {
		reset := time.Now().Add(time.Minute)
		srv, _ := serve(t, http.StatusTooManyRequests, resetHeaders(reset), "")
		var lines []string
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRateWait: DefaultMaxRateWait,
			Sleep: recordingSleep(&waits),
			Log:   func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err == nil {
			t.Fatal("first call is rate limited")
		}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
		if len(lines) != 1 || !strings.Contains(lines[0], "rate budget spent") {
			t.Fatalf("lines=%q", lines)
		}
	})
	t.Run("short waits are normal pacing and log nothing", func(t *testing.T) {
		reset := time.Now().Add(2 * time.Second)
		srv, _ := serve(t, http.StatusTooManyRequests, resetHeaders(reset), "")
		var lines []string
		var waits []time.Duration
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), MaxRateWait: DefaultMaxRateWait,
			Sleep: recordingSleep(&waits),
			Log:   func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err == nil {
			t.Fatal("first call is rate limited")
		}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
		if len(lines) != 0 {
			t.Fatalf("lines=%q", lines)
		}
	})
}

func TestBudgetObservation(t *testing.T) {
	t.Run("core budget is recorded and reported", func(t *testing.T) {
		reset := time.Now().Add(time.Hour).Truncate(time.Second)
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "42")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(reset.Unix()))
			w.WriteHeader(http.StatusOK)
		})
		b := &fakeBudget{}
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Budget: b}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
		if b.calls != 1 || b.remaining != 42 || !b.reset.Equal(reset) {
			t.Fatalf("budget=%+v", b)
		}
		if rem, _, known := c.RateBudget(); !known || rem != 42 {
			t.Fatalf("RateBudget=%d %v", rem, known)
		}
	})
	t.Run("remaining alone marks the budget known", func(t *testing.T) {
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "7")
			w.WriteHeader(http.StatusOK)
		})
		b := &fakeBudget{}
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Budget: b}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
		if rem, _, known := c.RateBudget(); !known || rem != 7 {
			t.Fatalf("RateBudget=%d %v", rem, known)
		}
		// The shared accounting has always required both headers.
		if b.calls != 0 {
			t.Fatalf("budget=%+v", b)
		}
	})
	t.Run("other resources are not tracked", func(t *testing.T) {
		srv := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-RateLimit-Resource", "search")
			w.Header().Set("X-RateLimit-Remaining", "1")
			w.Header().Set("X-RateLimit-Reset", "1700000000")
			w.WriteHeader(http.StatusOK)
		})
		b := &fakeBudget{}
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Budget: b}
		if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
			t.Fatal(err)
		}
		if b.calls != 0 {
			t.Fatalf("budget=%+v", b)
		}
	})
}

// TestRetryRateLimited covers the opt-in that keeps a spent rate limit inside
// one call: the call waits out the reset and tries again within MaxAttempts,
// and fails with the rate-limit error once the attempts run out.
func TestRetryRateLimited(t *testing.T) {
	limited := func(w http.ResponseWriter) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", "1030")
		w.WriteHeader(http.StatusForbidden)
	}
	ok := func(w http.ResponseWriter) { fmt.Fprint(w, `{"ok":true}`) }
	for _, tc := range []struct {
		name      string
		responses []func(http.ResponseWriter)
		wantErr   bool
		wantSleep int
	}{
		{"limit then ok", []func(http.ResponseWriter){limited, ok}, false, 1},
		{"limit on every attempt", []func(http.ResponseWriter){limited}, true, DefaultMaxAttempts - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				tc.responses[min(calls, len(tc.responses)-1)](w)
				calls++
			}))
			defer srv.Close()
			var slept []time.Duration
			c := &Client{BaseURL: srv.URL, RetryRateLimited: true, MaxRateWait: DefaultMaxRateWait,
				Now:   func() time.Time { return time.Unix(1000, 0) },
				Sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }}
			var out struct{ OK bool }
			_, err := c.Do(context.Background(), http.MethodGet, "x", nil, &out)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "rate limited until") {
				t.Fatalf("err = %v, want the rate-limit error", err)
			}
			if !tc.wantErr && !out.OK {
				t.Fatal("response not decoded")
			}
			want := 30*time.Second + RateLimitSlack
			if len(slept) != tc.wantSleep || slept[0] != want {
				t.Fatalf("slept = %v, want %d waits of %s", slept, tc.wantSleep, want)
			}
		})
	}
}
