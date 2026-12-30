package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/oplog"
	"github.com/hivecommons/buzzsaw/internal/panel"
	"github.com/hivecommons/buzzsaw/internal/panics"
	"github.com/hivecommons/buzzsaw/internal/reviewtime"
	"github.com/hivecommons/buzzsaw/internal/testutil"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

// TestMetricsExpositionValidAcrossPanels covers the /metrics handler end to
// end: two cached repos plus one repo requested with two different windows
// must still produce a scrape the Prometheus parser accepts, with one HELP
// and TYPE line per metric family and one sample per label set.
func TestMetricsExpositionValidAcrossPanels(t *testing.T) {
	const earlyWindow, laterWindow = "2026-01-01", "2026-02-01"
	share := 0.1
	rt := reviewtime.Summary{Label: reviewtime.LabelMeasured,
		WaitMinutes:      reviewtime.Dist{P50: 5, P90: 10, N: 10},
		ThrottledMinutes: reviewtime.Dist{P50: 1, N: 10},
		InReviewMinutes:  reviewtime.Dist{P50: 8, P90: 16, N: 10},
		ThrottledShare:   &share}
	var calls atomic.Int32
	b := Backend{Panel: func(_ context.Context, s app.Source, _ diagnose.Options) (panel.Panel, error) {
		calls.Add(1)
		p := panel.Panel{Repo: s.Repo, MergesPerHr: 3, ReviewTime: &rt}
		if s.Since == laterWindow {
			p.MergesPerHr = 7
		}
		return p, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := New(b, WithPanelCache(ctx, time.Hour))
	get := func(u string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: code %d: %s", u, rec.Code, rec.Body)
		}
	}
	metrics := func() string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return rec.Body.String()
	}
	waitCalls := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for calls.Load() < want && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if got := calls.Load(); got != want {
			t.Fatalf("backend called %d times, want %d", got, want)
		}
	}
	get("/v1/panel?repo=acme/widgets&since=" + earlyWindow)
	get("/v1/panel?repo=acme/gadgets")
	waitCalls(4) // quick plus full pass per entry
	// A stray parameter names the same panel and must reuse the entry.
	get("/v1/panel?repo=acme/widgets&since=" + earlyWindow + "&stray=1")
	time.Sleep(100 * time.Millisecond)
	if got := calls.Load(); got != 4 {
		t.Fatalf("stray parameter started a second refresh of the same panel: %d calls", got)
	}
	// A second window for the same repo is a distinct cached panel.
	get("/v1/panel?repo=acme/widgets&since=" + laterWindow)
	waitCalls(6)
	deadline := time.Now().Add(5 * time.Second)
	body := metrics()
	for (!strings.Contains(body, `buzzsaw_panel_merges_per_hr{repo="acme/gadgets"}`) ||
		!strings.Contains(body, `buzzsaw_panel_merges_per_hr{repo="acme/widgets"}`)) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		body = metrics()
	}
	if !strings.Contains(body, `buzzsaw_panel_merges_per_hr{repo="acme/gadgets"}`) ||
		!strings.Contains(body, `buzzsaw_panel_merges_per_hr{repo="acme/widgets"}`) {
		t.Fatalf("panels missing from /metrics:\n%s", body)
	}
	assertValidExposition(t, body)
	if n := strings.Count(body, `buzzsaw_panel_merges_per_hr{repo="acme/widgets"}`); n != 1 {
		t.Errorf("acme/widgets merges series appears %d times, want 1:\n%s", n, body)
	}
	if !strings.Contains(body, `buzzsaw_panel_merges_per_hr{repo="acme/widgets"} 7`) {
		t.Errorf("most recently requested window not served:\n%s", body)
	}
}

// TestMetricsCountsByRouteAndDuration covers the per-route signal: the route
// label is the registered mux pattern (never the raw path, so junk paths
// cannot grow the exposition), requests the mux itself rejects with 404 or
// 405 match no pattern and land under "unmatched", and every route carries
// a summary-style cumulative count and sum of the request duration.
func TestMetricsCountsByRouteAndDuration(t *testing.T) {
	h := New(fakeBackend(t))
	get := func(method, u string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, u, nil))
	}
	get(http.MethodGet, "/v1/size")
	get(http.MethodGet, "/v1/size?batch=abc") // 400 from the same pattern
	get(http.MethodGet, "/v1/measure?repo=acme/widgets")
	get(http.MethodGet, "/no/such/path") // 404, no pattern
	get(http.MethodPost, "/v1/size")     // 405, no pattern
	body := getFrom(h, "/metrics")
	for _, want := range []string{
		`buzzsaw_http_requests_total{route="GET /v1/size",code="200"} 1`,
		`buzzsaw_http_requests_total{route="GET /v1/size",code="400"} 1`,
		`buzzsaw_http_requests_total{route="GET /v1/measure",code="200"} 1`,
		`buzzsaw_http_requests_total{route="unmatched",code="404"} 1`,
		`buzzsaw_http_requests_total{route="unmatched",code="405"} 1`,
		`buzzsaw_http_request_duration_seconds_count{route="GET /v1/size"} 2`,
		`buzzsaw_http_request_duration_seconds_sum{route="GET /v1/size"}`,
		`buzzsaw_http_request_duration_seconds_count{route="GET /v1/measure"} 1`,
		`buzzsaw_http_request_duration_seconds_count{route="unmatched"} 2`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q:\n%s", want, body)
		}
	}
	// No series may carry a label set beyond the registered patterns.
	for _, forbidden := range []string{`route="/no/such/path"`, `route="/v1/size?batch=abc"`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("raw path leaked into a route label (%s):\n%s", forbidden, body)
		}
	}
	assertValidExposition(t, body)
}

// assertValidExposition checks the two rules the Prometheus text format
// enforces and /metrics must keep: exactly one HELP and one TYPE line per
// metric family, and exactly one sample per metric and label set.
func assertValidExposition(t *testing.T, body string) {
	t.Helper()
	families := map[string]int{}
	series := map[string]int{}
	for _, line := range strings.Split(body, "\n") {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			f := strings.Fields(line)
			if len(f) >= 3 && (f[1] == "HELP" || f[1] == "TYPE") {
				families[f[1]+" "+f[2]]++
			}
			continue
		}
		if i := strings.LastIndex(line, " "); i > 0 {
			series[line[:i]]++
		}
	}
	for k, n := range families {
		if n != 1 {
			t.Errorf("family header %q appears %d times, want 1", k, n)
		}
	}
	for k, n := range series {
		if n != 1 {
			t.Errorf("series %q appears %d times, want 1", k, n)
		}
	}
}

// assertSeriesAtLeast checks that body exposes the family (with labels, for
// example `cache="jobs"`, or without them when labels is empty) at a value of
// at least min. The counters are process-wide, so the value is parsed and
// compared, not matched exactly.
func assertSeriesAtLeast(t *testing.T, body, family, labels string, min int64) {
	t.Helper()
	name := family
	if labels != "" {
		name += "{" + labels + "}"
	}
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + ` (\d+)$`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("%s series missing:\n%s", name, body)
	}
	if n, err := strconv.ParseInt(m[1], 10, 64); err != nil || n < min {
		t.Errorf("%s = %s, want at least %d", name, m[1], min)
	}
}

func TestFailedRefreshIsLoggedAndExposedInMetrics(t *testing.T) {
	logged := captureLog(t)
	// The quick pass succeeds so the repo computes once and is exposed; the
	// full pass then fails, which records exactly one refresh error and marks
	// the panel stale. A repo that never computed emits no series.
	b := Backend{Panel: func(_ context.Context, s app.Source, _ diagnose.Options) (panel.Panel, error) {
		if s.JobBudget != nil && *s.JobBudget == 0 {
			return panel.Panel{Repo: s.Repo}, nil
		}
		return panel.Panel{}, os.ErrDeadlineExceeded
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := New(b, WithPanelCache(ctx, time.Hour))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=o/r", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/measure", nil))
	body := waitForMetrics(h, `buzzsaw_panel_refresh_errors_total{repo="o/r"} 1`)
	for _, want := range []string{
		`buzzsaw_panel_refresh_errors_total{repo="o/r"} 1`,
		`buzzsaw_panel_state{repo="o/r"} 2`,
		`buzzsaw_http_requests_total{route="GET /v1/measure",code="400"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q:\n%s", want, body)
		}
	}
	log := logged()
	for _, want := range []string{`level=ERROR msg="panel refresh failed" repo=o/r`, `level=WARN msg=request method=GET path=/v1/measure repo="" status=400`} {
		if !strings.Contains(log, want) {
			t.Errorf("log missing %q:\n%s", want, log)
		}
	}
}

// TestPanelCacheCapsEntriesAndJunkReposAddNoSeries covers the /metrics
// cardinality bound. /v1/panel is unauthenticated and accepts unlimited
// distinct repo strings, so a caller can request junk repos that never
// resolve: the cache must cap its entry count (evicting the least recently
// requested, so the burst cannot keep entries alive past the idle TTL) and
// the health series must cover only repos that computed at least once, the
// same guard the business series use.
func TestPanelCacheCapsEntriesAndJunkReposAddNoSeries(t *testing.T) {
	t.Setenv(PanelCacheMaxEnv, "4")
	b := Backend{Panel: func(_ context.Context, s app.Source, _ diagnose.Options) (panel.Panel, error) {
		if s.Repo == "o/real" {
			return panel.Panel{Repo: s.Repo}, nil
		}
		return panel.Panel{}, os.ErrNotExist
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := New(b, WithPanelCache(ctx, time.Hour))
	get := func(u string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", u, nil))
		if rec.Code != 200 {
			t.Fatalf("%s: code %d: %s", u, rec.Code, rec.Body)
		}
	}
	// A burst of junk repos well past the cap, then the real repo, so it is
	// the most recently requested entry and survives eviction.
	for i := 0; i < 20; i++ {
		get(fmt.Sprintf("/v1/panel?repo=j/r%d", i))
	}
	get("/v1/panel?repo=o/real")
	body := waitForMetrics(h, `buzzsaw_panel_last_success_seconds{repo="o/real"}`)
	if !strings.Contains(body, `buzzsaw_panel_last_success_seconds{repo="o/real"}`) {
		t.Fatalf("real repo never computed:\n%s", body)
	}
	// The junk repos never computed, so they add no series to any family.
	requireOneSeriesEach(t, body, `{repo=`)
	// The cache stays at the cap, visible in the entry-count gauge.
	if !strings.Contains(body, "buzzsaw_panel_cache_entries 4\n") {
		t.Errorf("metrics missing capped entry count:\n%s", body)
	}
	assertValidExposition(t, body)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func getFrom(h http.Handler, path string) string {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Body.String()
}

func TestMetricsAggregatesEntriesPerRepoAndReadyzTracksStaleness(t *testing.T) {
	var fail atomic.Bool
	b := Backend{Panel: func(_ context.Context, s app.Source, _ diagnose.Options) (panel.Panel, error) {
		if fail.Load() {
			return panel.Panel{}, os.ErrDeadlineExceeded
		}
		return panel.Panel{Repo: s.Repo}, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := New(b, WithPanelCache(ctx, time.Hour))
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec
	}
	if rec := get("/readyz"); rec.Code != 200 {
		t.Fatalf("readyz with no panels = %d, want 200", rec.Code)
	}
	// Two cache entries (different queries) for the same repo.
	get("/v1/panel?repo=o/r")
	get("/v1/panel?repo=o/r&branch=x")
	var body string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		body = get("/metrics").Body.String()
		if strings.Count(body, `buzzsaw_panel_state{repo="o/r"} 1`) == 1 && strings.Contains(body, "buzzsaw_panel_last_success_seconds{repo=\"o/r\"}") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	requireOneSeriesEach(t, body, `{repo="o/r"}`)
	if rec := get("/readyz"); rec.Code != 200 {
		t.Fatalf("readyz with fresh panels = %d, want 200", rec.Code)
	}

	// A failing refresh on every entry makes the server unready.
	// Only an entry that computed once and then fails flips readiness, so
	// let a panel succeed before the backend starts failing.
	fail.Store(false)
	h2 := New(b, WithPanelCache(ctx, 20*time.Millisecond))
	h2.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=a/b", nil))
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(getFrom(h2, "/metrics"), `buzzsaw_panel_last_success_seconds{repo="a/b"}`) {
		time.Sleep(10 * time.Millisecond)
	}
	fail.Store(true)
	deadline = time.Now().Add(5 * time.Second)
	code := 200
	for time.Now().Before(deadline) && code == 200 {
		rec := httptest.NewRecorder()
		h2.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
		code = rec.Code
		time.Sleep(10 * time.Millisecond)
	}
	if code != http.StatusServiceUnavailable {
		t.Fatalf("readyz with all panels failing = %d, want 503", code)
	}
	rec := httptest.NewRecorder()
	h2.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	if rec.Code != 200 {
		t.Fatalf("healthz must stay 200 (liveness), got %d", rec.Code)
	}
}

// TestMetricsExportsMemoEntryCounts covers the /metrics wiring: both memos
// report their held entry count, so growth and the cap are visible per
// endpoint.
func TestMetricsExportsMemoEntryCounts(t *testing.T) {
	body := getFrom(New(fakeBackend(t)), "/metrics")
	for _, want := range []string{"buzzsaw_unstick_cache_entries 0\n", "buzzsaw_loop_cache_entries 0\n"} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q:\n%s", want, body)
		}
	}
	assertValidExposition(t, body)
}

// TestMetricsExportsRuntimeAndBuildGauges covers the /metrics wiring: the
// runtime and build family shared with every other exposition is served
// next to the domain gauges, so goroutine and heap growth, uptime and the
// running build are scrapeable from serve.
func TestMetricsExportsRuntimeAndBuildGauges(t *testing.T) {
	body := getFrom(New(fakeBackend(t)), "/metrics")
	for _, family := range []string{"buzzsaw_go_goroutines", "buzzsaw_go_heap_alloc_bytes", "buzzsaw_process_uptime_seconds", "buzzsaw_build_info"} {
		if !strings.Contains(body, "# TYPE "+family+" gauge\n") {
			t.Errorf("runtime family %s missing:\n%s", family, body)
		}
	}
	assertValidExposition(t, body)
}

// waitForMetrics polls /metrics until it contains want or five seconds pass,
// and returns the last body read.
func waitForMetrics(h http.Handler, want string) string {
	var body string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		body = rec.Body.String()
		if strings.Contains(body, want) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return body
}

// requireOneSeriesEach fails unless each panel-health family carries exactly
// one series whose text begins with the family name followed by selector.
func requireOneSeriesEach(t *testing.T, body, selector string) {
	t.Helper()
	for _, series := range []string{"buzzsaw_panel_state", "buzzsaw_panel_refresh_errors_total", "buzzsaw_panel_last_success_seconds"} {
		if n := strings.Count(body, series+selector); n != 1 {
			t.Errorf("%s matches %q %d times, want 1:\n%s", series, selector, n, body)
		}
	}
}

// TestMetricsGitHubRateBudget covers the two label-free rate-limit series:
// absent until a core budget has been observed, then exactly one remaining
// gauge and one reset gauge, in an exposition that stays valid.
func TestMetricsGitHubRateBudget(t *testing.T) {
	old := rateBudget
	rateBudget = &ghactions.Budget{}
	defer func() { rateBudget = old }()
	h := New(Backend{})
	scrape := func() string { return scrapeMetrics(h) }
	if body := scrape(); strings.Contains(body, "buzzsaw_github_rate_") {
		t.Fatalf("rate-limit series emitted before any observation:\n%s", body)
	}
	rateBudget.Observe(427, time.Now().Add(time.Hour))
	body := scrape()
	if !strings.Contains(body, "# TYPE buzzsaw_github_rate_remaining gauge\nbuzzsaw_github_rate_remaining 427\n") {
		t.Errorf("remaining gauge missing or wrong:\n%s", body)
	}
	reset := regexp.MustCompile(`(?m)^buzzsaw_github_rate_reset_seconds (\d+)$`).FindStringSubmatch(body)
	if reset == nil {
		t.Fatalf("reset gauge missing:\n%s", body)
	}
	if secs, err := strconv.Atoi(reset[1]); err != nil || secs <= 0 || secs > 3600 {
		t.Errorf("reset gauge = %s, want in (0, 3600]", reset[1])
	}
	assertValidExposition(t, body)
}

// TestMetricsExportsGithubRetries covers the scrapeable signal for an
// upstream GitHub degradation: every transport error and 5xx response the
// client retried is counted as a label-free counter, so a 5xx storm or a
// network partition is visible in a scrape before it surfaces as slow
// requests or 502s. The series stay absent until a retry has happened, so
// an absent family means "never retried", not "counter at zero".
func TestMetricsExportsGithubRetries(t *testing.T) {
	old := githubRetries
	githubRetries = &ghactions.Retries{}
	defer func() { githubRetries = old }()
	h := New(Backend{})
	scrape := func() string { return scrapeMetrics(h) }
	if body := scrape(); strings.Contains(body, "buzzsaw_github_transport_retries_total") || strings.Contains(body, "buzzsaw_github_upstream_retries_total") {
		t.Fatalf("retry series emitted before any retry:\n%s", body)
	}
	githubRetries.ObserveTransportError()
	githubRetries.ObserveUpstreamError()
	githubRetries.ObserveUpstreamError()
	body := scrape()
	for _, series := range []struct {
		name string
		want string
	}{
		{"buzzsaw_github_transport_retries_total", "1"},
		{"buzzsaw_github_upstream_retries_total", "2"},
	} {
		m := regexp.MustCompile(`(?m)^` + series.name + ` (\d+)$`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("%s series missing:\n%s", series.name, body)
		}
		if m[1] != series.want {
			t.Errorf("%s = %s, want %s", series.name, m[1], series.want)
		}
	}
	assertValidExposition(t, body)
}

// TestMetricsExportsDiskCacheStats covers the /metrics wiring: once a disk
// cache has been used, the hit and miss counters appear per surface (a
// closed label set) together with the eviction counters per cap that fired
// (another closed label set) and the label-free entry and byte gauges, in
// an exposition that stays valid. The counters are process-wide, so the
// series values are parsed and compared, not matched exactly.
func TestMetricsExportsDiskCacheStats(t *testing.T) {
	h := New(fakeBackend(t))
	scrape := func() string { return scrapeMetrics(h) }
	c := diskcache.DirCache{Dir: t.TempDir()}
	var v struct{ N int }
	if c.Load("jobs/o/r/123", &v) {
		t.Fatal("expected miss before save")
	}
	c.Save("jobs/o/r/123", v)
	if !c.Load("jobs/o/r/123", &v) {
		t.Fatal("expected hit after save")
	}
	body := scrape()
	for _, family := range []string{"buzzsaw_cache_hits_total", "buzzsaw_cache_misses_total"} {
		assertSeriesAtLeast(t, body, family, `cache="jobs"`, 1)
	}
	// Both caps are always present once the cache family is active, so a
	// rule can watch the byte budget work from the first scrape.
	for _, reason := range []string{"bytes", "entries"} {
		assertSeriesAtLeast(t, body, "buzzsaw_cache_evictions_total", `reason="`+reason+`"`, 0)
	}
	for _, family := range []string{"buzzsaw_cache_entries", "buzzsaw_cache_bytes"} {
		assertSeriesAtLeast(t, body, family, "", 1)
	}
	assertValidExposition(t, body)
}

// TestMetricsExportsDiskCacheSaveErrors covers the scrapeable signal for a
// failing cache volume: every failed disk cache write is counted as the
// label-free buzzsaw_cache_save_errors_total counter, so an operator (or an
// alert rule) can tell a full or unwritable cache directory from a healthy
// one without reading the rate-limited stderr line. The counter is
// process-wide, so the value is parsed and compared, not matched exactly.
func TestMetricsExportsDiskCacheSaveErrors(t *testing.T) {
	h := New(fakeBackend(t))
	scrape := func() string { return scrapeMetrics(h) }
	dir := t.TempDir()
	// Seed the cache family with a healthy miss and save first, so the
	// counter is exercised at zero alongside the other cache series.
	c := diskcache.DirCache{Dir: filepath.Join(dir, "cache")}
	var v struct{ N int }
	c.Load("jobs/o/r/123", &v)
	c.Save("jobs/o/r/123", v)
	// Dir is a regular file, so every save fails; the log line is
	// rate-limited but the counter must count each failure.
	file := filepath.Join(dir, "afile")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	bad := diskcache.DirCache{Dir: file}
	bad.Save("jobs/o/r/456", v)
	bad.Save("jobs/o/r/789", v)
	body := scrape()
	m := regexp.MustCompile(`(?m)^buzzsaw_cache_save_errors_total (\d+)$`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("buzzsaw_cache_save_errors_total series missing:\n%s", body)
	}
	if n, err := strconv.Atoi(m[1]); err != nil || n < 2 {
		t.Errorf("buzzsaw_cache_save_errors_total = %s, want at least 2", m[1])
	}
	assertValidExposition(t, body)
}

// scrapeMetrics returns the body of a GET /metrics against h.
func scrapeMetrics(h http.Handler) string {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	return rec.Body.String()
}

// TestMetricsExportsHistoryWriteErrors covers the history store failure
// signal end to end: a panel whose history store writes keep failing (here a
// cache dir whose history subdirectory cannot exist, like a full or read-only
// volume) still computes and serves fresh, while the failed writes are
// counted in /metrics under the repo label (the per-refresh log line is
// covered by the app package tests). The label is guarded the same way as
// the other panel families: a repo that never computed adds no series.
func TestMetricsExportsHistoryWriteErrors(t *testing.T) {
	t.Setenv("BUZZSAW_CAPACITY_DISABLED", "1")
	t.Setenv(app.HiveURLEnv, "")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "history"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fx := testutil.Fixture()
	b := Backend{Panel: func(ctx context.Context, s app.Source, o diagnose.Options) (panel.Panel, error) {
		if s.Repo != "o/hserve" {
			return panel.Panel{}, os.ErrNotExist
		}
		s.Adapter, s.CacheDir = fx, dir
		return app.Panel(ctx, s, time.Now().UTC(), o)
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := New(b, WithPanelCache(ctx, time.Hour))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=o/hserve", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=j/nope", nil))
	body := waitForMetrics(h, `buzzsaw_history_write_errors_total{repo="o/hserve"}`)
	m := regexp.MustCompile(`(?m)^buzzsaw_history_write_errors_total\{repo="o/hserve"\} (\d+)$`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("history write error series missing:\n%s", body)
	}
	if n, err := strconv.Atoi(m[1]); err != nil || n < 1 {
		t.Errorf("history write errors = %s, want at least 1", m[1])
	}
	// The panel itself stays fresh: a history failure must not fail the
	// refresh or flip /readyz.
	if !strings.Contains(body, `buzzsaw_panel_state{repo="o/hserve"} 1`) {
		t.Errorf("panel not fresh despite a history-only failure:\n%s", body)
	}
	if strings.Contains(body, `buzzsaw_history_write_errors_total{repo="j/nope"}`) {
		t.Errorf("never-computed repo added a series:\n%s", body)
	}
	assertValidExposition(t, body)
}

// enrichFailAdapter wraps the fixture adapter with a merged PR list that
// fails with the configured error, so a panel refresh drops its enrichment.
type enrichFailAdapter struct {
	*testutil.FakeAdapter
	err error
}

func (a enrichFailAdapter) MergedPRs(context.Context, ci.Query) ([]ci.MergedPR, error) {
	return nil, a.err
}

// TestMetricsExportsPanelEnrichErrors covers the scrapeable signal for a
// degraded enrichment: a panel whose merged PR list keeps failing (here a
// stub, like a token without merge read scope) still computes and serves
// fresh, while the dropped lookup is counted in /metrics under the repo and
// source labels. The repo label is guarded like the other panel families,
// and the source label is the closed set the app package defines; a source
// that never failed adds no series.
func TestMetricsExportsPanelEnrichErrors(t *testing.T) {
	t.Setenv("BUZZSAW_CAPACITY_DISABLED", "1")
	t.Setenv(app.HiveURLEnv, "")
	fx := testutil.Fixture()
	b := Backend{Panel: func(ctx context.Context, s app.Source, o diagnose.Options) (panel.Panel, error) {
		if s.Repo != "o/enrichserve" {
			return panel.Panel{}, os.ErrNotExist
		}
		s.Adapter, s.NoCache = enrichFailAdapter{FakeAdapter: fx, err: errors.New("merged list down")}, true
		return app.Panel(ctx, s, time.Now().UTC(), o)
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := New(b, WithPanelCache(ctx, time.Hour))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=o/enrichserve", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=j/nope", nil))
	body := waitForMetrics(h, `buzzsaw_panel_enrich_failures_total{repo="o/enrichserve",source="merged_prs"}`)
	m := regexp.MustCompile(`(?m)^buzzsaw_panel_enrich_failures_total\{repo="o/enrichserve",source="merged_prs"\} (\d+)$`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("enrichment failure series missing:\n%s", body)
	}
	if n, err := strconv.Atoi(m[1]); err != nil || n < 1 {
		t.Errorf("enrichment failures = %s, want at least 1", m[1])
	}
	// The panel itself stays fresh: an enrichment failure must not fail the
	// refresh or flip /readyz.
	if !strings.Contains(body, `buzzsaw_panel_state{repo="o/enrichserve"} 1`) {
		t.Errorf("panel not fresh despite an enrichment-only failure:\n%s", body)
	}
	if strings.Contains(body, `buzzsaw_panel_enrich_failures_total{repo="j/nope"`) {
		t.Errorf("never-computed repo added a series:\n%s", body)
	}
	assertValidExposition(t, body)
}

// severity, failures carry the repo query value (quoted) and the measured
// duration, so a slow 502 is told apart from a fast one; successes are
// logged only past slowRequestThreshold unless the level is raised to debug.
func TestInstrumentLogLine(t *testing.T) {
	defer func(d time.Duration) { slowRequestThreshold = d }(slowRequestThreshold)
	defer func() { logger = oplog.Default() }()
	tests := []struct {
		name      string
		target    string
		code      int
		threshold time.Duration
		debug     bool   // log at debug verbosity instead of the default
		want      string // empty means no log line
	}{
		{"server error is error severity", "/v1/panel?repo=o/r", http.StatusBadGateway, time.Hour, false, `level=ERROR msg=request method=GET path=/v1/panel repo=o/r status=502 duration=`},
		{"client error is warn severity", "/v1/panel?repo=o/r", http.StatusBadRequest, time.Hour, false, `level=WARN msg=request method=GET path=/v1/panel repo=o/r status=400 duration=`},
		{"repo value is quoted", "/v1/panel?repo=a%22b%0Ac", http.StatusBadRequest, time.Hour, false, `repo="a\"b\nc" status=400`},
		{"no repo on route without one", "/nope", http.StatusNotFound, time.Hour, false, `level=WARN msg=request method=GET path=/nope repo="" status=404 duration=`},
		{"fast success not logged", "/v1/panel?repo=o/r", http.StatusOK, time.Hour, false, ""},
		{"fast success logged at debug", "/v1/panel?repo=o/r", http.StatusOK, time.Hour, true, `level=DEBUG msg=request method=GET path=/v1/panel repo=o/r status=200 duration=`},
		{"slow success logged", "/v1/panel?repo=o/r", http.StatusOK, 0, false, `level=WARN msg=request method=GET path=/v1/panel repo=o/r status=200 duration=`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf strings.Builder
			lvl := slog.LevelInfo
			if tc.debug {
				lvl = slog.LevelDebug
			}
			logger = oplog.New(&buf, lvl)
			slowRequestThreshold = tc.threshold
			h := instrument(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
			}), &reqStats{})
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", tc.target, nil))
			got := buf.String()
			if tc.want == "" {
				if got != "" {
					t.Errorf("unexpected log line %q", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Errorf("log %q missing %q", got, tc.want)
			}
		})
	}
}

// TestInstrumentLogsErrorCause covers the failure path end to end: the cause a
// handler reports through fail (directly, via respond, or through the memo)
// reaches the request log line, so a 502 from a spent rate limit, a revoked
// token or a vanished repository is diagnosable from the log alone once the
// caller's client is gone. Successes log no error field.
func TestInstrumentLogsErrorCause(t *testing.T) {
	tests := []struct {
		name      string
		target    string
		backend   Backend
		wantCode  int
		wantCause string // empty means no error field on any logged line
	}{
		{"backend error on measure", "/v1/measure?repo=o/r",
			Backend{Measure: func(context.Context, app.Source) (measure.Report, error) {
				return measure.Report{}, errors.New("github: 403 rate limit spent")
			}}, http.StatusBadGateway, `error="github: 403 rate limit spent"`},
		{"memo error on unstick", "/v1/unstick?repo=o/r&profile=hive",
			Backend{Unstick: func(context.Context, UnstickQuery) (unstick.Report, error) {
				return unstick.Report{}, errors.New("github: 404 no such repository")
			}}, http.StatusBadGateway, `error="github: 404 no such repository"`},
		{"validation error carries its cause", "/v1/measure?repo=o/r&max_pages=x",
			Backend{}, http.StatusBadRequest, `error="invalid max_pages \"x\""`},
		{"success logs no error field", "/v1/measure?repo=o/r",
			Backend{Measure: func(_ context.Context, s app.Source) (measure.Report, error) {
				return measure.Report{Repo: s.Repo}, nil
			}}, http.StatusOK, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf strings.Builder
			logger = oplog.New(&buf, slog.LevelInfo)
			defer func() { logger = oplog.Default() }()
			rec := httptest.NewRecorder()
			New(tc.backend).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))
			if rec.Code != tc.wantCode {
				t.Fatalf("status %d want %d: %s", rec.Code, tc.wantCode, rec.Body)
			}
			got := buf.String()
			if tc.wantCause == "" {
				if strings.Contains(got, "error=") {
					t.Errorf("log %q unexpectedly carries an error field", got)
				}
				return
			}
			if !strings.Contains(got, tc.wantCause) {
				t.Errorf("log %q missing cause %q", got, tc.wantCause)
			}
			if want := fmt.Sprintf("status=%d", tc.wantCode); !strings.Contains(got, want) {
				t.Errorf("log %q missing %q", got, want)
			}
		})
	}
}

// TestInstrumentPanic covers a handler panic: net/http would recover it and
// drop the connection, so instrument must count it as a 500, log it, and
// re-panic so the connection is still aborted.
func TestInstrumentPanic(t *testing.T) {
	var buf strings.Builder
	logger = oplog.New(&buf, slog.LevelInfo)
	defer func() { logger = oplog.Default() }()
	st := &reqStats{}
	h := instrument(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("boom")
	}), st)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic was swallowed, want it re-raised")
			}
		}()
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=o/r", nil))
	}()
	var out strings.Builder
	st.write(&out)
	if want := `buzzsaw_http_requests_total{route="unmatched",code="500"} 1`; !strings.Contains(out.String(), want) {
		t.Errorf("metrics missing %q:\n%s", want, out.String())
	}
	if want := `status=500`; !strings.Contains(buf.String(), want) || !strings.Contains(buf.String(), `panic=boom`) {
		t.Errorf("log %q missing status and panic value", buf.String())
	}
}

// TestPanelRefreshPanicIsRecoveredLoggedAndCounted covers a panicking panel
// computation on the background refresh goroutine: the process survives, the
// panic is counted, logged at error level with the repo and phase, and the
// entry reads as failing rather than succeeding.
func TestPanelRefreshPanicIsRecoveredLoggedAndCounted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		phase     string
		wantState string
		metrics   []string
	}{
		{name: "quick pass panics", phase: phaseQuick, wantState: stateWarming,
			metrics: []string{"buzzsaw_panel_refresh_panics_total 1"}},
		{name: "full pass panics", phase: phaseFull, wantState: stateStale,
			metrics: []string{"buzzsaw_panel_refresh_panics_total 1", `buzzsaw_panel_refresh_errors_total{repo="o/r"} 1`, `buzzsaw_panel_state{repo="o/r"} 2`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := captureLog(t)
			b := Backend{Panel: func(_ context.Context, s app.Source, _ diagnose.Options) (panel.Panel, error) {
				phase := phaseFull
				if s.JobBudget != nil && *s.JobBudget == 0 {
					phase = phaseQuick
				}
				if phase == tc.phase {
					var idx []int
					_ = idx[len(s.Repo)] // index out of range
				}
				return panel.Panel{Repo: s.Repo}, nil
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := New(b, WithPanelCache(ctx, time.Hour))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=o/r", nil))
			// The panic counter moves before publish records the failed
			// refresh, so wait for each series rather than only the first.
			var body string
			for _, want := range tc.metrics {
				if body = waitForMetrics(h, want); !strings.Contains(body, want) {
					t.Errorf("metrics missing %q:\n%s", want, body)
				}
			}
			assertValidExposition(t, body)
			var p panel.Panel
			deadline := time.Now().Add(5 * time.Second)
			for {
				// Decode into a fresh value: refreshing is omitempty, so
				// reusing p would keep a stale true from an earlier poll.
				p = panel.Panel{}
				if err := json.Unmarshal([]byte(getFrom(h, "/v1/panel?repo=o/r")), &p); err != nil {
					t.Fatal(err)
				}
				if !p.Refreshing || time.Now().After(deadline) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if p.State != tc.wantState || p.Refreshing || !strings.Contains(p.LastError, "panel refresh panicked") {
				t.Errorf("panel = state %q refreshing %v last_error %q, want %q failing", p.State, p.Refreshing, p.LastError, tc.wantState)
			}
			log := logged()
			for _, want := range []string{
				`level=ERROR msg="panel refresh panicked" repo=o/r phase=` + tc.phase,
				`level=ERROR msg="panel refresh failed" repo=o/r phase=` + tc.phase,
			} {
				if !strings.Contains(log, want) {
					t.Errorf("log missing %q:\n%s", want, log)
				}
			}
		})
	}
}

// captureLog points the operational logger at a buffer until the test ends
// and returns a func reading what was logged so far.
func captureLog(t *testing.T) func() string {
	var buf strings.Builder
	var mu sync.Mutex
	logger = oplog.New(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) }), oplog.Level())
	t.Cleanup(func() { logger = oplog.Default() })
	return func() string { mu.Lock(); defer mu.Unlock(); return buf.String() }
}

// TestPanelRefreshWorkerPanicIsCountedWithRefreshError covers the gap the
// refresh goroutine's own recover cannot close: a panic on a worker-pool
// goroutine inside the panel computation used to kill the whole serve
// process, with nothing in the refresh counters, the log or /readyz, and
// the counters resetting on the restart. The worker pool now converts the
// panic into the computation's error path, so the refresh fails and is
// counted in buzzsaw_panel_refresh_errors_total, the panic itself is
// counted in the label-free buzzsaw_panel_refresh_panics_total and logged
// at error level, and /readyz reports the entry failing; the test
// completing is the process surviving. The quick pass computes cleanly so
// the entry counts, then the full pass panics on one diagnose worker, whose
// PR file read panics the way a decoding bug on an externally sourced
// payload would.
func TestPanelRefreshWorkerPanicIsCountedWithRefreshError(t *testing.T) {
	t.Setenv("BUZZSAW_CAPACITY_DISABLED", "1")
	panics.Reset()
	logged := captureLog(t)
	workers, restore := testutil.CaptureLog()
	t.Cleanup(restore)
	b := Backend{Panel: func(ctx context.Context, s app.Source, o diagnose.Options) (panel.Panel, error) {
		ad := testutil.Fixture()
		// No PR is numbered 0, so the quick pass reads a healthy adapter.
		if s.JobBudget == nil || *s.JobBudget != 0 {
			ad.PanicFiles = map[int]bool{1: true}
		}
		s.Adapter, s.NoCache = ad, true
		return app.Panel(ctx, s, time.Now().UTC(), o)
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := New(b, WithPanelCache(ctx, time.Hour))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/panel?repo=acme/widgets", nil))
	wantErr := `buzzsaw_panel_refresh_errors_total{repo="acme/widgets"} 1`
	if body := waitForMetrics(h, wantErr); !strings.Contains(body, wantErr) {
		t.Errorf("metrics missing %q:\n%s", wantErr, body)
	} else {
		assertValidExposition(t, body)
	}
	// The panic counter is label-free and sums the panics package's
	// process-wide count, so parse it rather than matching fixed text.
	body := waitForMetrics(h, "buzzsaw_panel_refresh_panics_total ")
	m := regexp.MustCompile(`(?m)^buzzsaw_panel_refresh_panics_total (\d+)$`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no panics_total series in:\n%s", body)
	}
	if n, _ := strconv.ParseUint(m[1], 10, 64); n < 1 {
		t.Errorf("buzzsaw_panel_refresh_panics_total = %s, want at least 1", m[1])
	}
	// The only counted entry failed its refresh, so readiness degrades.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	// The panel reports the failure cause, and the worker's panic line is
	// logged at error level on the process-wide operational log.
	var p panel.Panel
	if err := json.Unmarshal([]byte(getFrom(h, "/v1/panel?repo=acme/widgets")), &p); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.LastError, "worker panicked (files for PR 1)") {
		t.Errorf("last_error = %q, want the worker panic", p.LastError)
	}
	if !strings.Contains(workers.String(), `level=ERROR msg="worker panicked" site="files for PR 1"`) {
		t.Errorf("log missing the worker panic line:\n%s", workers.String())
	}
	if log := logged(); !strings.Contains(log, `level=ERROR msg="panel refresh failed" repo=acme/widgets phase=full`) {
		t.Errorf("log missing the failed refresh line:\n%s", log)
	}
}

// A configured repo has no panel before its first successful refresh, yet it
// must still export the state the stale panel alert reads.
func TestMetricsExposesConfiguredRepoThatNeverComputed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fail   bool
		state  string
		errors string
	}{
		{"warming", false, "0", "0"},
		{"first refresh failed", true, "2", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captureLog(t)
			// The warming case holds the refresh until the test ends.
			release := make(chan struct{})
			defer close(release)
			b := Backend{Panel: func(context.Context, app.Source, diagnose.Options) (panel.Panel, error) {
				if tc.fail {
					return panel.Panel{}, os.ErrPermission
				}
				<-release
				return panel.Panel{}, nil
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := New(b, WithPanelCache(ctx, time.Hour, "o/broken"))
			wants := []string{
				`buzzsaw_panel_state{repo="o/broken"} ` + tc.state,
				`buzzsaw_panel_refresh_errors_total{repo="o/broken"} ` + tc.errors,
			}
			body := waitForMetrics(h, wants[0])
			for _, want := range wants {
				if !strings.Contains(body, want) {
					t.Errorf("metrics missing %q:\n%s", want, body)
				}
			}
			if strings.Contains(body, `buzzsaw_panel_last_success_seconds{`) {
				t.Errorf("never computed repo reports a last success:\n%s", body)
			}
			assertValidExposition(t, body)
		})
	}
}
