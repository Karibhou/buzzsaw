package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/panel"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

func TestPanelCacheServesWarmingThenCached(t *testing.T) {
	release := make(chan struct{})
	var calls, quick atomic.Int32
	b := Backend{Panel: func(ctx context.Context, s app.Source, _ diagnose.Options) (panel.Panel, error) {
		calls.Add(1)
		if s.JobBudget != nil && *s.JobBudget == 0 {
			quick.Add(1)
			return panel.Panel{Repo: s.Repo, MergedPRs: 3}, nil
		}
		<-release
		return panel.Panel{Repo: s.Repo, MergedPRs: 5}, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := New(b, WithPanelCache(ctx, time.Hour))
	get := func() panel.Panel {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/panel?repo=o/r", nil))
		var p panel.Panel
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || rec.Code != 200 {
			t.Fatalf("code=%d err=%v body=%s", rec.Code, err, rec.Body.String())
		}
		return p
	}
	if p := get(); p.State != "warming" {
		t.Fatalf("first request state=%q, want warming", p.State)
	}
	deadline := time.Now().Add(5 * time.Second)
	var p panel.Panel
	for p = get(); p.State == "warming" && time.Now().Before(deadline); p = get() {
		time.Sleep(10 * time.Millisecond)
	}
	if p.State != "fresh" || p.Phase != "quick" || p.MergedPRs != 3 || !p.Refreshing || p.ComputedAt == nil {
		t.Fatalf("quick pass not served while deepening: %+v", p)
	}
	close(release)
	for p = get(); p.Phase != "full" && time.Now().Before(deadline); p = get() {
		time.Sleep(10 * time.Millisecond)
	}
	if p.Phase != "full" || p.MergedPRs != 5 || p.Refreshing || calls.Load() != 2 || quick.Load() != 1 {
		t.Fatalf("full pass: %+v calls=%d", p, calls.Load())
	}
}

// failingPanelServer serves a panel cache whose every refresh fails with err.
func failingPanelServer(calls *atomic.Int32, err error) (http.Handler, context.CancelFunc) {
	b := Backend{Panel: func(context.Context, app.Source, diagnose.Options) (panel.Panel, error) {
		calls.Add(1)
		return panel.Panel{}, err
	}}
	ctx, cancel := context.WithCancel(context.Background())
	return New(b, WithPanelCache(ctx, time.Hour)), cancel
}

func TestPanelCacheDoesNotRetryFailedRefreshPerRequest(t *testing.T) {
	var calls atomic.Int32
	h, cancel := failingPanelServer(&calls, os.ErrDeadlineExceeded)
	defer cancel()
	for i := 0; i < 20; i++ {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=o/r", nil))
		time.Sleep(5 * time.Millisecond)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("backend called %d times, want 1", got)
	}
}

func TestPanelCacheReady(t *testing.T) {
	const interval = time.Minute
	now := time.Now()
	fresh := &panelEntry{p: &panel.Panel{}, computedAt: now}
	old := &panelEntry{p: &panel.Panel{}, computedAt: now.Add(-(staleAfterIntervals + 1) * interval)}
	failing := &panelEntry{p: &panel.Panel{}, computedAt: now, lastErr: "401 bad credentials", lastTry: now}
	warming := &panelEntry{}
	warmFail := &panelEntry{lastErr: "403 rate limit exceeded", lastTry: now.Add(-time.Second)}
	pin := func(e panelEntry) *panelEntry { e.configured = true; return &e }
	configured := []string{"o/r"}
	tests := []struct {
		name    string
		repos   []string
		entries map[string]*panelEntry
		ready   bool
	}{
		{"no panels requested", nil, nil, true},
		{"one fresh", nil, map[string]*panelEntry{"a": fresh}, true},
		{"warming", nil, map[string]*panelEntry{"a": warming}, true},
		{"fresh beside stale", nil, map[string]*panelEntry{"a": fresh, "b": old, "c": failing}, true},
		{"too old", nil, map[string]*panelEntry{"a": old}, false},
		{"last refresh failed", nil, map[string]*panelEntry{"a": failing}, false},
		{"first refresh failed only", nil, map[string]*panelEntry{"a": warmFail}, true},
		{"bogus repos only", nil, map[string]*panelEntry{"a": warmFail, "b": warmFail}, true},
		{"bogus repo beside stale", nil, map[string]*panelEntry{"a": warmFail, "b": failing, "c": old}, false},
		{"configured warming", configured, map[string]*panelEntry{"a": pin(*warming)}, true},
		{"configured fresh", configured, map[string]*panelEntry{"a": pin(*fresh)}, true},
		{"configured first refresh failed", configured, map[string]*panelEntry{"a": pin(*warmFail)}, false},
		{"configured first refresh failed beside fresh caller entry", configured, map[string]*panelEntry{"a": pin(*warmFail), "b": fresh}, false},
		{"configured last refresh failed", configured, map[string]*panelEntry{"a": pin(*failing)}, false},
		{"configured too old", configured, map[string]*panelEntry{"a": pin(*old)}, false},
		{"configured fresh beside bogus repos", configured, map[string]*panelEntry{"a": pin(*fresh), "b": warmFail, "c": failing, "d": old}, true},
		{"configured warming beside bogus repos", configured, map[string]*panelEntry{"a": pin(*warming), "b": warmFail, "c": old}, true},
		{"configured entry not yet seeded", configured, map[string]*panelEntry{"b": warmFail, "c": failing}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &panelCache{interval: interval, entries: tt.entries, repos: tt.repos}
			if ok := c.ready(); ok != tt.ready {
				t.Fatalf("ready() = %v; want %v", ok, tt.ready)
			}
		})
	}
}

func TestReadyzFailsWhenEveryPanelIsStale(t *testing.T) {
	const refresh = 20 * time.Millisecond
	var broken atomic.Bool
	var computed atomic.Int32
	b := Backend{Panel: func(context.Context, app.Source, diagnose.Options) (panel.Panel, error) {
		if broken.Load() {
			return panel.Panel{}, os.ErrPermission
		}
		computed.Add(1)
		return panel.Panel{}, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := New(b, WithPanelCache(ctx, refresh))
	readyz := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
		return rec
	}
	if rec := readyz(); rec.Code != http.StatusOK {
		t.Fatalf("before any panel request: code=%d, want 200", rec.Code)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=o/r", nil))
	deadline := time.Now().Add(5 * time.Second)
	for computed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if computed.Load() == 0 {
		t.Fatal("panel never computed")
	}
	broken.Store(true)
	rec := readyz()
	for rec.Code == http.StatusOK && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		rec = readyz()
	}
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "not ready") {
		t.Fatalf("code=%d body=%q, want 503 not ready", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), os.ErrPermission.Error()) {
		t.Fatalf("body=%q leaks the upstream error", rec.Body.String())
	}
	live := httptest.NewRecorder()
	h.ServeHTTP(live, httptest.NewRequest("GET", "/healthz", nil))
	if live.Code != http.StatusOK {
		t.Fatalf("/healthz code=%d, liveness must stay 200", live.Code)
	}
}

func TestReadyzIgnoresPanelsThatNeverComputed(t *testing.T) {
	var calls atomic.Int32
	h, cancel := failingPanelServer(&calls, os.ErrNotExist)
	defer cancel()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=nobody/nothing", nil))
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%q, a never-computed panel must not flip readiness", rec.Code, rec.Body.String())
	}
}

// TestReadyzConfiguredRepo drives the real cache: the configured repo is
// refreshed from startup with no caller, and only it decides /readyz.
func TestReadyzConfiguredRepo(t *testing.T) {
	const refresh = time.Hour
	tests := []struct {
		name      string
		goodRepo  string
		wantCode  int
		wantCalls string
	}{
		{"first refresh fails on configured repo", "", http.StatusServiceUnavailable, "o/r"},
		{"bogus caller repo fails beside a good configured repo", "o/r", http.StatusOK, "bogus/repo"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls sync.Map
			b := Backend{Panel: func(_ context.Context, s app.Source, _ diagnose.Options) (panel.Panel, error) {
				calls.Store(s.Repo, true)
				if s.Repo == tt.goodRepo {
					return panel.Panel{Repo: s.Repo}, nil
				}
				return panel.Panel{}, os.ErrPermission
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := New(b, WithPanelCache(ctx, refresh, "o/r"))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=bogus/repo", nil))
			deadline := time.Now().Add(5 * time.Second)
			var rec *httptest.ResponseRecorder
			for {
				rec = httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
				_, called := calls.Load(tt.wantCalls)
				if (rec.Code == tt.wantCode && called) || time.Now().After(deadline) {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if rec.Code != tt.wantCode {
				t.Fatalf("code=%d body=%q, want %d", rec.Code, rec.Body.String(), tt.wantCode)
			}
			// Ready must hold once every refresh has settled, not only early.
			time.Sleep(20 * time.Millisecond)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
			if rec.Code != tt.wantCode {
				t.Fatalf("after settling: code=%d, want %d", rec.Code, tt.wantCode)
			}
		})
	}
}

// A serve-side knob value that cannot be used keeps the default and logs
// one warning naming the variable, the rejected value and the default kept.
func TestServeKnobsWarnOnInvalidValue(t *testing.T) {
	t.Setenv(PanelRefreshEnv, "bogus")
	t.Setenv(PanelCacheMaxEnv, "bogus")
	t.Setenv(MemoCacheMaxEnv, "bogus")
	log, restore := testutil.CaptureLog()
	defer restore()
	if got := PanelRefreshInterval(); got != defaultPanelRefresh {
		t.Errorf("PanelRefreshInterval() = %v, want %v", got, defaultPanelRefresh)
	}
	if got := PanelCacheMax(); got != defaultPanelCacheMax {
		t.Errorf("PanelCacheMax() = %d, want %d", got, defaultPanelCacheMax)
	}
	if got := MemoCacheMax(); got != defaultMemoCacheMax {
		t.Errorf("MemoCacheMax() = %d, want %d", got, defaultMemoCacheMax)
	}
	testutil.WantWarns(t, log, 3,
		PanelRefreshEnv, "keeping default "+defaultPanelRefresh.String(),
		PanelCacheMaxEnv, "keeping default "+strconv.Itoa(defaultPanelCacheMax),
		MemoCacheMaxEnv, "keeping default "+strconv.Itoa(defaultMemoCacheMax))
}

// TestLastErrorsPicksMostRecentEntry covers the per-repository error the
// repo-stats document carries: when one repository has several entries (the
// same repo asked for with two windows), the most recently requested entry's
// error wins, and an exact tie falls to the later cache key, so the answer
// never depends on map iteration order.
func TestLastErrorsPicksMostRecentEntry(t *testing.T) {
	now := time.Now()
	c := &panelCache{entries: map[string]*panelEntry{
		"o/r\x00\x001":  {src: app.Source{Repo: "o/r"}, lastErr: "older", lastReq: now.Add(-time.Hour)},
		"o/r\x00\x002":  {src: app.Source{Repo: "o/r"}, lastErr: "newer", lastReq: now},
		"o/ok\x00\x001": {src: app.Source{Repo: "o/ok"}, lastReq: now},
	}}
	errs := c.lastErrors()
	if len(errs) != 1 {
		t.Fatalf("errors = %+v, want only the failing repository", errs)
	}
	if errs["o/r"] != "newer" {
		t.Errorf("o/r error = %q, want the most recently requested entry's", errs["o/r"])
	}
	// An exact tie: the later cache key wins, whatever order the map
	// iterates in.
	tie := now.Add(-30 * time.Minute)
	c = &panelCache{entries: map[string]*panelEntry{
		"o/r\x00\x001": {src: app.Source{Repo: "o/r"}, lastErr: "first", lastReq: tie},
		"o/r\x00\x002": {src: app.Source{Repo: "o/r"}, lastErr: "second", lastReq: tie},
	}}
	if errs = c.lastErrors(); errs["o/r"] != "second" {
		t.Errorf("tied error = %q, want the later cache key's", errs["o/r"])
	}
}
