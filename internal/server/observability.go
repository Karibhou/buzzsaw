package server

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

// logger is the operational log for the server; tests may redirect it.
var logger = log.New(os.Stderr, "buzzsaw: ", log.LstdFlags)

// reqStats counts HTTP responses by status code for /metrics.
type reqStats struct {
	mu    sync.Mutex
	codes map[int]uint64
}

func (s *reqStats) inc(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.codes == nil {
		s.codes = map[int]uint64{}
	}
	s.codes[code]++
}

func (s *reqStats) write(w io.Writer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Fprintln(w, "# HELP buzzsaw_http_requests_total HTTP responses by status code.")
	fmt.Fprintln(w, "# TYPE buzzsaw_http_requests_total counter")
	codes := make([]int, 0, len(s.codes))
	for c := range s.codes {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	for _, c := range codes {
		fmt.Fprintf(w, "buzzsaw_http_requests_total{code=\"%d\"} %d\n", c, s.codes[c])
	}
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.ResponseWriter.WriteHeader(code)
}

// instrument counts every response and logs those with status >= 300.
func instrument(next http.Handler, st *reqStats) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		st.inc(rec.code)
		if rec.code >= 300 {
			logger.Printf("%s %q status=%d", r.Method, r.URL.Path, rec.code)
		}
	})
}

// repoHealth is the per-repo roll-up of every cache entry for that repo.
type repoHealth struct {
	errs    uint64
	state   int // 0 warming, 1 fresh, 2 stale; the worst across entries wins
	success time.Time
}

// writeHealth emits the cache entry count and per-repo refresh error counts,
// panel state (0 warming, 1 fresh, 2 stale) and seconds since the last good
// refresh. Entries are keyed by full query, so several can share a repo: they
// are aggregated so each series is emitted once. /v1/panel is unauthenticated
// and repoPattern accepts unlimited distinct strings, so only entries that
// have computed at least once (the same guard panels uses) add series: a repo
// that never resolves must not grow the exposition.
func (c *panelCache) writeHealth(w io.Writer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	byRepo := map[string]*repoHealth{}
	repos := []string{}
	for _, e := range c.entries {
		if e.p == nil {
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
	fmt.Fprintln(w, "# HELP buzzsaw_panel_refresh_errors_total Failed panel refreshes.")
	fmt.Fprintln(w, "# TYPE buzzsaw_panel_refresh_errors_total counter")
	for _, r := range repos {
		fmt.Fprintf(w, "buzzsaw_panel_refresh_errors_total{repo=%q} %d\n", r, byRepo[r].errs)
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
