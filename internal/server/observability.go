package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diskcache"
	"github.com/hivecommons/buzzsaw/internal/ghactions"
	"github.com/hivecommons/buzzsaw/internal/oplog"
	"github.com/hivecommons/buzzsaw/internal/panics"
)

// logger is the operational log for the server: leveled (severity on every
// line, verbosity from BUZZSAW_LOG_LEVEL); tests may redirect it.
var logger = oplog.Default()

// rateBudget is the process-wide GitHub core rate-limit budget /metrics
// exposes; tests may redirect it.
var rateBudget = ghactions.DefaultBudget

// githubRetries is the process-wide GitHub retry accounting /metrics exposes;
// tests may redirect it.
var githubRetries = ghactions.DefaultRetries

// unmatchedRoute labels requests that matched no registered pattern (the mux
// itself answers 404, 405 or a redirect). The raw path is never a label
// value, so the route label set stays bounded to the registered patterns
// plus this one even though the /v1 endpoints are unauthenticated.
const unmatchedRoute = "unmatched"

// slowRequestThreshold is the duration past which a successful response is
// logged too, so a request served just under requestTimeout is visible in
// the log and not only in the per-route duration sum. Tests may lower it.
var slowRequestThreshold = 30 * time.Second

// logDurationPrecision is the rounding applied to the logged duration.
const logDurationPrecision = time.Millisecond

// routeStats holds one route's response counts and cumulative duration.
type routeStats struct {
	codes map[int]uint64
	count uint64
	sum   float64 // seconds
}

// reqStats counts HTTP responses by route and status code and accumulates
// the request duration per route, for /metrics. The route is the registered
// mux pattern, so the label set is a fixed set of strings.
type reqStats struct {
	mu     sync.Mutex
	routes map[string]*routeStats
}

// observe records one served response under route.
func (s *reqStats) observe(route string, code int, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.routes == nil {
		s.routes = map[string]*routeStats{}
	}
	rs := s.routes[route]
	if rs == nil {
		rs = &routeStats{codes: map[int]uint64{}}
		s.routes[route] = rs
	}
	rs.codes[code]++
	rs.count++
	rs.sum += d.Seconds()
}

func (s *reqStats) write(w io.Writer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	routes := make([]string, 0, len(s.routes))
	for route := range s.routes {
		routes = append(routes, route)
	}
	sort.Strings(routes)
	fmt.Fprintln(w, "# HELP buzzsaw_http_requests_total HTTP responses by route and status code.")
	fmt.Fprintln(w, "# TYPE buzzsaw_http_requests_total counter")
	for _, route := range routes {
		rs := s.routes[route]
		codes := make([]int, 0, len(rs.codes))
		for c := range rs.codes {
			codes = append(codes, c)
		}
		sort.Ints(codes)
		for _, c := range codes {
			fmt.Fprintf(w, "buzzsaw_http_requests_total{route=%q,code=\"%d\"} %d\n", route, c, rs.codes[c])
		}
	}
	// A summary-style count and sum, with no quantiles: enough to derive the
	// average latency and the total time spent per endpoint.
	fmt.Fprintln(w, "# HELP buzzsaw_http_request_duration_seconds Cumulative time spent serving HTTP requests by route.")
	fmt.Fprintln(w, "# TYPE buzzsaw_http_request_duration_seconds summary")
	for _, route := range routes {
		rs := s.routes[route]
		fmt.Fprintf(w, "buzzsaw_http_request_duration_seconds_count{route=%q} %d\n", route, rs.count)
		fmt.Fprintf(w, "buzzsaw_http_request_duration_seconds_sum{route=%q} %g\n", route, rs.sum)
	}
}

// writeRateBudget emits the GitHub core rate-limit budget last observed by
// any client in this process. The budget belongs to the shared token, so the
// two series are label-free and process-wide; they are omitted until a
// response has carried core rate-limit headers, so an absent series means
// "never observed", not "budget spent".
func writeRateBudget(w io.Writer) {
	rem, reset, known := rateBudget.Get()
	if !known {
		return
	}
	fmt.Fprintln(w, "# HELP buzzsaw_github_rate_remaining Remaining requests in the GitHub core rate-limit budget (measured from response headers).")
	fmt.Fprintln(w, "# TYPE buzzsaw_github_rate_remaining gauge")
	fmt.Fprintf(w, "buzzsaw_github_rate_remaining %d\n", rem)
	fmt.Fprintln(w, "# HELP buzzsaw_github_rate_reset_seconds Seconds until the GitHub core rate-limit budget resets (measured at exposition).")
	fmt.Fprintln(w, "# TYPE buzzsaw_github_rate_reset_seconds gauge")
	fmt.Fprintf(w, "buzzsaw_github_rate_reset_seconds %d\n", max(int64(time.Until(reset).Seconds()), 0))
}

// writeGithubRetries emits the label-free GitHub retry counters: transport
// errors and upstream 5xx responses retried by any client in this process,
// so an upstream degradation is visible in a scrape before it surfaces as
// slow requests or 502s. Nothing is emitted until a retry has happened, so
// an absent series means "never retried", not "counter at zero".
func writeGithubRetries(w io.Writer) {
	transport, upstream := githubRetries.Snapshot()
	if transport == 0 && upstream == 0 {
		return
	}
	fmt.Fprintln(w, "# HELP buzzsaw_github_transport_retries_total GitHub client retries caused by transport errors (connection failures, timeouts).")
	fmt.Fprintln(w, "# TYPE buzzsaw_github_transport_retries_total counter")
	fmt.Fprintf(w, "buzzsaw_github_transport_retries_total %d\n", transport)
	fmt.Fprintln(w, "# HELP buzzsaw_github_upstream_retries_total GitHub client retries caused by upstream 5xx responses.")
	fmt.Fprintln(w, "# TYPE buzzsaw_github_upstream_retries_total counter")
	fmt.Fprintf(w, "buzzsaw_github_upstream_retries_total %d\n", upstream)
}

// writeCacheStats emits the disk cache family: hit and miss counters per
// cache surface (the label set the linked backends registered with the disk
// cache, so an unauthenticated caller working through arbitrary repositories
// cannot grow the exposition), the eviction counter by the cap that fired
// (a closed two-value label set: entries or bytes), the label-free
// failed-write counter, and label-free entry and on-disk byte gauges
// measured from the cache directories in use. Nothing is emitted until a
// disk cache has been used, so --no-cache serves no cache family.
func writeCacheStats(w io.Writer) {
	snap := diskcache.ReadCacheStats()
	if len(snap.Dirs) == 0 && len(snap.Hits) == 0 && len(snap.Misses) == 0 && len(snap.Evictions) == 0 && snap.SaveErrors == 0 {
		return
	}
	var entries int
	var size int64
	for _, dir := range snap.Dirs {
		e, b := diskcache.CacheUsage(dir)
		entries += e
		size += b
	}
	surfaces := make([]string, 0, len(snap.Hits)+len(snap.Misses))
	seen := map[string]bool{}
	for _, m := range []map[string]uint64{snap.Hits, snap.Misses} {
		for s := range m {
			if !seen[s] {
				seen[s] = true
				surfaces = append(surfaces, s)
			}
		}
	}
	sort.Strings(surfaces)
	fmt.Fprintln(w, "# HELP buzzsaw_cache_hits_total Disk cache hits by cache surface.")
	fmt.Fprintln(w, "# TYPE buzzsaw_cache_hits_total counter")
	for _, s := range surfaces {
		fmt.Fprintf(w, "buzzsaw_cache_hits_total{cache=%q} %d\n", s, snap.Hits[s])
	}
	fmt.Fprintln(w, "# HELP buzzsaw_cache_misses_total Disk cache misses by cache surface.")
	fmt.Fprintln(w, "# TYPE buzzsaw_cache_misses_total counter")
	for _, s := range surfaces {
		fmt.Fprintf(w, "buzzsaw_cache_misses_total{cache=%q} %d\n", s, snap.Misses[s])
	}
	// Both caps are always exported once the cache family is active (a
	// closed two-value label set), so a dashboard or alert rule can watch
	// the byte budget work instead of waiting for its first eviction.
	fmt.Fprintln(w, "# HELP buzzsaw_cache_evictions_total Disk cache entries evicted, by the cap that fired (entries or bytes).")
	fmt.Fprintln(w, "# TYPE buzzsaw_cache_evictions_total counter")
	for _, r := range []string{"bytes", "entries"} {
		fmt.Fprintf(w, "buzzsaw_cache_evictions_total{reason=%q} %d\n", r, snap.Evictions[r])
	}
	// Every failure is counted even though the log line is rate-limited, so a
	// permanently failing cache volume shows up here (and can be alerted on)
	// instead of looking like a healthy cache whose misses never come back.
	fmt.Fprintln(w, "# HELP buzzsaw_cache_save_errors_total Failed disk cache writes (the log line, rate-limited to one per minute, names the directory).")
	fmt.Fprintln(w, "# TYPE buzzsaw_cache_save_errors_total counter")
	fmt.Fprintf(w, "buzzsaw_cache_save_errors_total %d\n", snap.SaveErrors)
	fmt.Fprintln(w, "# HELP buzzsaw_cache_entries Disk cache entries held.")
	fmt.Fprintln(w, "# TYPE buzzsaw_cache_entries gauge")
	fmt.Fprintf(w, "buzzsaw_cache_entries %d\n", entries)
	fmt.Fprintln(w, "# HELP buzzsaw_cache_bytes Disk cache bytes on disk (measured at exposition).")
	fmt.Fprintln(w, "# TYPE buzzsaw_cache_bytes gauge")
	fmt.Fprintf(w, "buzzsaw_cache_bytes %d\n", size)
}

type statusRecorder struct {
	http.ResponseWriter
	code  int
	wrote bool
	// err is the failure cause fail reported for this response, so the request
	// log line can name what the status code explains. It stays nil on
	// responses written without fail: successes, and the 404/405/redirect the
	// mux itself answers.
	err error
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.wrote = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

// requestSeverity classifies one served response: 5xx are errors, anything
// else at or above 300 and slow successes are degraded-but-serving (warn),
// and every other success is logged only at debug verbosity, so raising
// BUZZSAW_LOG_LEVEL=debug shows the per-request lines without editing code.
func requestSeverity(code int, elapsed time.Duration) slog.Level {
	switch {
	case code >= 500:
		return slog.LevelError
	case code >= 300, elapsed >= slowRequestThreshold:
		return slog.LevelWarn
	}
	return slog.LevelDebug
}

// instrument counts every response by route and status, records the request
// duration, and logs the request with the repo query value, the measured
// duration and, when the handler reported one through fail, the failure
// cause. Errors (5xx), other non-2xx and slow successes are logged at the
// default verbosity; every response is logged at debug. The mux sets
// r.Pattern on the request it dispatches, so it is readable here once the
// handler returns.
func instrument(next http.Handler, st *reqStats) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		start := time.Now()
		// A handler panic never reaches the code after ServeHTTP: net/http
		// recovers it and drops the connection, so the response would be in
		// no counter and no log line. Record it as a 500 here, then re-panic
		// so net/http still aborts the connection as before.
		var panicked any
		defer func() {
			panicked = recover()
			code := rec.code
			if panicked != nil && !rec.wrote {
				code = http.StatusInternalServerError
			}
			route := r.Pattern
			if route == "" {
				route = unmatchedRoute
			}
			elapsed := time.Since(start)
			st.observe(route, code, elapsed)
			// repo is quoted so anything a caller puts in the unauthenticated
			// query parameter stays on one bounded field; it is empty on routes
			// that take no repo.
			level := requestSeverity(code, elapsed)
			attrs := []any{"method", r.Method, "path", r.URL.Path, "repo", r.URL.Query().Get("repo"),
				"status", code, "duration", elapsed.Round(logDurationPrecision)}
			// The cause fail stashed on the recorder reaches the log together
			// with the status it explains: the response body that carries it is
			// gone once the caller's client disconnects, and the callers are
			// dashboards, not humans who save responses. The text comes from
			// the GitHub adapter or from parameter validation, so it is
			// operator-controlled; slog quotes it onto one bounded field.
			if rec.err != nil {
				attrs = append(attrs, "error", rec.err.Error())
			}
			if panicked != nil {
				level = slog.LevelError
				attrs = append(attrs, "panic", fmt.Sprint(panicked))
			}
			logger.Log(context.Background(), level, "request", attrs...)
			if panicked != nil {
				panic(panicked)
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

// repoHealth is the per-repo roll-up of every cache entry for that repo.
type repoHealth struct {
	errs    uint64
	state   int // 0 warming, 1 fresh, 2 stale; the worst across entries wins
	success time.Time
}

// writeHealth emits the cache entry count and per-repo refresh error counts,
// panel state (0 warming, 1 fresh, 2 stale), seconds since the last good
// refresh, and history store write error counts. Entries are keyed by full
// query, so several can share a repo: they are aggregated so each series is
// emitted once. /v1/panel is unauthenticated and repoPattern accepts
// unlimited distinct strings, so only configured entries and entries that
// have computed at least once add series: a requested repo that never
// resolves must not grow the exposition, while a configured one that never
// computes must stay visible.
func (c *panelCache) writeHealth(w io.Writer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	byRepo := map[string]*repoHealth{}
	repos := []string{}
	for _, e := range c.entries {
		if e.p == nil && !e.configured {
			continue
		}
		h := byRepo[e.src.Repo]
		if h == nil {
			h = &repoHealth{state: 1}
			byRepo[e.src.Repo] = h
			repos = append(repos, e.src.Repo)
		}
		h.errs += e.refreshErrs
		v := 0
		switch c.snapshot(e).State {
		case stateFresh:
			v = 1
		case stateStale:
			v = 2
		}
		// A configured repo that never computed reports its failure.
		if e.p == nil && e.lastErr != "" {
			v = 2
		}
		if v == 2 || (v == 0 && h.state == 1) {
			h.state = v
		}
		if e.computedAt.After(h.success) {
			h.success = e.computedAt
		}
	}
	sort.Strings(repos)
	// The entry count includes panels that never computed, so an operator can
	// see the cap being hit by junk requests.
	fmt.Fprintln(w, "# HELP buzzsaw_panel_cache_entries Panel cache entries held.")
	fmt.Fprintln(w, "# TYPE buzzsaw_panel_cache_entries gauge")
	fmt.Fprintf(w, "buzzsaw_panel_cache_entries %d\n", len(c.entries))
	fmt.Fprintf(w, "# HELP buzzsaw_history_stores History stores held in memory.\n# TYPE buzzsaw_history_stores gauge\nbuzzsaw_history_stores %d\n", app.HistoryStoresHeld())
	fmt.Fprintln(w, "# HELP buzzsaw_panel_refresh_errors_total Failed panel refreshes.")
	fmt.Fprintln(w, "# TYPE buzzsaw_panel_refresh_errors_total counter")
	for _, r := range repos {
		fmt.Fprintf(w, "buzzsaw_panel_refresh_errors_total{repo=%q} %d\n", r, byRepo[r].errs)
	}
	// Label-free: a panic can come from a repo that never computed, and a
	// per-repo series would let unauthenticated requests grow the exposition.
	// The panics package counts panics recovered on the worker-pool
	// goroutines inside the computation (recover is per-goroutine, so the
	// refresh goroutine's own guard never sees them); its process-wide count
	// is added here so one counter keeps covering the whole refresh path.
	fmt.Fprintln(w, "# HELP buzzsaw_panel_refresh_panics_total Panics recovered in the background panel refresh path, on the refresh goroutine or inside its worker pools.")
	fmt.Fprintln(w, "# TYPE buzzsaw_panel_refresh_panics_total counter")
	fmt.Fprintf(w, "buzzsaw_panel_refresh_panics_total %d\n", c.panics.Load()+panics.Recovered())
	// History store write failures are counted in the app package, where the
	// writes happen; the same repo set as above guards the label, so a
	// failing cache volume is visible here next to the refresh errors.
	errs := app.HistoryWriteErrors()
	fmt.Fprintln(w, "# HELP buzzsaw_history_write_errors_total Failed history store writes (record, throttle sample, backfill); each leaves the panel without its trend series.")
	fmt.Fprintln(w, "# TYPE buzzsaw_history_write_errors_total counter")
	for _, r := range repos {
		fmt.Fprintf(w, "buzzsaw_history_write_errors_total{repo=%q} %d\n", r, errs[r])
	}
	// Capacity issue-filing failures are counted by the capacity manager; the
	// same repo set guards the label.
	filing := app.CapacityFilingErrors()
	fmt.Fprintln(w, "# HELP buzzsaw_capacity_filing_errors_total Failed capacity issue-filing attempts (open, comment, recover, or no token); each leaves the shortfall unreported.")
	fmt.Fprintln(w, "# TYPE buzzsaw_capacity_filing_errors_total counter")
	for _, r := range repos {
		fmt.Fprintf(w, "buzzsaw_capacity_filing_errors_total{repo=%q} %d\n", r, filing[r])
	}
	// Dropped best-effort enrichment lookups are counted in the app package,
	// where the lookups happen; the repo label uses the same
	// guard as the families above, and the source label is the closed set the
	// app package defines. A series appears only once a lookup has failed, so
	// an absent series means the lookup never failed, the same convention the
	// cache surface family uses.
	enrich := app.PanelEnrichErrors()
	fmt.Fprintln(w, "# HELP buzzsaw_panel_enrich_failures_total Failed best-effort panel enrichment lookups (issue links, merged PRs, queue merge marking, merge count, review timings); each leaves the panel serving without that data.")
	fmt.Fprintln(w, "# TYPE buzzsaw_panel_enrich_failures_total counter")
	for _, r := range repos {
		srcs := make([]string, 0, len(enrich[r]))
		for src := range enrich[r] {
			srcs = append(srcs, src)
		}
		sort.Strings(srcs)
		for _, src := range srcs {
			fmt.Fprintf(w, "buzzsaw_panel_enrich_failures_total{repo=%q,source=%q} %d\n", r, src, enrich[r][src])
		}
	}
	fmt.Fprintln(w, "# HELP buzzsaw_panel_state Panel state: 0 warming, 1 fresh, 2 stale.")
	fmt.Fprintln(w, "# TYPE buzzsaw_panel_state gauge")
	for _, r := range repos {
		fmt.Fprintf(w, "buzzsaw_panel_state{repo=%q} %d\n", r, byRepo[r].state)
	}
	fmt.Fprintln(w, "# HELP buzzsaw_panel_last_success_seconds Seconds since the last successful refresh.")
	fmt.Fprintln(w, "# TYPE buzzsaw_panel_last_success_seconds gauge")
	for _, r := range repos {
		if t := byRepo[r].success; !t.IsZero() {
			fmt.Fprintf(w, "buzzsaw_panel_last_success_seconds{repo=%q} %d\n", r, int64(time.Since(t).Seconds()))
		}
	}
}
