package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/obs"
)

// syncBuffer is a goroutine-safe stderr for code that logs from goroutines.
type syncBuffer struct {
	lockedWriter
	b bytes.Buffer
}

func newSyncBuffer() *syncBuffer {
	s := &syncBuffer{}
	s.w = &s.b
	return s
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	out := s.b.String()
	s.mu.Unlock()
	return out
}

// A listener that cannot bind at start is retried, so metrics come up once
// the port frees instead of being gone for the rest of the run.
func TestServeMetricsRetriesBind(t *testing.T) {
	// The production backoff waits a full second before the first retry,
	// which is all this test would measure, so shrink the bounds for the
	// run and restore them for the rest of the package.
	defaultMin, defaultMax := metricsRetryMin, metricsRetryMax
	metricsRetryMin, metricsRetryMax = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { metricsRetryMin, metricsRetryMax = defaultMin, defaultMax })

	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	addr := busy.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stderr := newSyncBuffer()
	serveMetrics(ctx, addr, func(w io.Writer) { io.WriteString(w, "buzzsaw_queue_up 1\n") }, nil, stderr)

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(stderr.String(), "retrying") {
		if time.Now().After(deadline) {
			t.Fatalf("no retry logged; stderr %q", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !timestamped.MatchString(stderr.String()) {
		t.Errorf("metrics error is not timestamped: %q", stderr.String())
	}
	busy.Close()

	for {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if !strings.Contains(string(body), "buzzsaw_queue_up 1") {
				t.Fatalf("body %q", body)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("metrics never came up after the port freed: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// timestamped matches one leveled operational log line: the slog text
// handler stamps every line with an RFC 3339 time and a severity.
var timestamped = regexp.MustCompile(`(?m)^time=\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2}) level=(DEBUG|INFO|WARN|ERROR) `)

// serveMetrics prefixes every exposition with the shared runtime and build
// gauges, so a queue, shadow, loop or unstick endpoint answers the process
// health questions serve answers: goroutine and heap growth before an OOM
// kill, uptime, and which build is serving.
func TestServeMetricsCarriesRuntimeAndBuildGauges(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveMetrics(ctx, addr, func(w io.Writer) { io.WriteString(w, "buzzsaw_queue_up 1\n") }, nil, io.Discard)

	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			for _, family := range []string{"buzzsaw_go_goroutines", "buzzsaw_go_heap_alloc_bytes", "buzzsaw_process_uptime_seconds", "buzzsaw_build_info"} {
				if !strings.Contains(string(body), "# TYPE "+family+" gauge\n") {
					t.Errorf("runtime family %s missing:\n%s", family, body)
				}
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("metrics endpoint never answered: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// serveMetrics wires the health function into GET /healthz: 200 with an ok
// body while the run is healthy, 200 with the reason when it is healthy for
// a stated one, 503 with the reason when it is not, and no endpoint at all
// without one, so no listener can answer a probe 200 without checking
// anything.
func TestServeMetricsHealthz(t *testing.T) {
	cases := []struct {
		name   string
		health healthProbe
		code   int
		body   string
	}{
		{name: "healthy", health: func(bool) (bool, string) { return true, "ok" }, code: http.StatusOK, body: "ok\n"},
		{name: "healthy with a reason carries it", health: func(bool) (bool, string) {
			return true, "applying is suspended: the guard state cannot be saved"
		}, code: http.StatusOK, body: "applying is suspended: the guard state cannot be saved\n"},
		{name: "unhealthy carries the reason", health: func(bool) (bool, string) {
			return false, "last successful round 10m0s ago, bound 27m0s"
		}, code: http.StatusServiceUnavailable, body: "last successful round 10m0s ago, bound 27m0s\n"},
		{name: "no health function, no endpoint", health: nil, code: http.StatusNotFound, body: "404 page not found\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Skipf("cannot listen: %v", err)
			}
			addr := l.Addr().String()
			l.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			serveMetrics(ctx, addr, func(io.Writer) {}, tc.health, io.Discard)

			deadline := time.Now().Add(2 * time.Second)
			for {
				resp, err := http.Get("http://" + addr + "/healthz")
				if err == nil {
					body, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if resp.StatusCode != tc.code {
						t.Fatalf("/healthz code = %d, want %d", resp.StatusCode, tc.code)
					}
					if string(body) != tc.body {
						t.Fatalf("/healthz body = %q, want %q", body, tc.body)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("healthz endpoint never answered: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
	}
}

// failingAPI answers every request with a 500, the shape of a shadow run
// whose token was revoked: ticks error and the metrics endpoint must answer
// anyway, because that is the only place tick_errors_total shows.
func failingAPI(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusInternalServerError)
}

// runQueueShadow serves every variant's snapshot when -metrics-addr is set,
// so a shadow run is scrapeable the way a live run is. The flag used to be
// accepted and silently dropped.
func TestRunQueueShadowServesMetrics(t *testing.T) {
	cases := []struct {
		name     string
		variants string
		want     []string
	}{
		{name: "default variants", variants: "6:5:0,1:4:0", want: []string{
			`buzzsaw_queue_landed_total{lane="B6D5f0"} 0`,
			`buzzsaw_queue_landed_total{lane="B1D4f0"} 0`,
		}},
		{name: "one custom variant", variants: "2:2:0.5", want: []string{
			`buzzsaw_queue_landed_total{lane="B2D2f0.5"} 0`,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(failingAPI))
			defer srv.Close()
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Skipf("cannot listen: %v", err)
			}
			addr := l.Addr().String()
			l.Close()

			events := filepath.Join(t.TempDir(), "events.jsonl")
			done := make(chan int, 1)
			go func() {
				done <- runQueueShadow([]string{"-repo", "org/example", "-api-url", srv.URL,
					"-variants", tc.variants, "-metrics-addr", addr, "-events", events,
					"-poll", "50ms", "-duration", "500ms"}, io.Discard, newSyncBuffer())
			}()

			deadline := time.Now().Add(2 * time.Second)
			var body string
			for {
				resp, err := http.Get("http://" + addr + "/metrics")
				if err == nil {
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					body = string(b)
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("metrics endpoint never answered: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			if n := strings.Count(body, "# HELP buzzsaw_queue_landed_total"); n != 1 {
				t.Errorf("landed_total HELP stated %d times, want 1:\n%s", n, body)
			}
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q in:\n%s", want, body)
				}
			}
			// The run writes its events to a file, so that log's rotation
			// failures are served too: the family is label-free and reads 0
			// while the caps hold.
			if !strings.Contains(body, "buzzsaw_events_rotate_failures_total 0\n") {
				t.Errorf("event log rotation failures missing from:\n%s", body)
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("shadow run did not stop after -duration")
			}
		})
	}
}

// failingForge fails every tick, the way a revoked App token does.
type failingForge struct{ *fake.Forge }

func (failingForge) ListQueued(context.Context, string) ([]forge.PR, error) {
	return nil, errors.New("401 Bad credentials")
}

func TestLoopLogsTimestampedTickErrors(t *testing.T) {
	f := failingForge{fake.New("main", time.Now, 0)}
	rec := obs.NewRecorder(f, io.Discard, "live")
	q := mergeq.New(rec, mergeq.Config{Base: "main", BatchSize: 1, Depth: 1, MaxWait: time.Minute})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	stderr := newSyncBuffer()
	loop(ctx, q, rec, 10*time.Millisecond, stderr)

	out := stderr.String()
	line := regexp.MustCompile(`(?m)^time=\S+ level=ERROR msg="tick failed" variant=live error="401 Bad credentials"$`)
	if !line.MatchString(out) {
		t.Fatalf("want a leveled timestamped tick error line, got %q", out)
	}
	if n := q.Stats().TickErrors; n == 0 {
		t.Fatal("tick errors were not counted")
	}
}

// A merge notice that fails to post is logged to stderr with a timestamp,
// like a tick error, so a PR merged without the only trace the queue leaves
// on it is visible without scraping metrics.
func TestLoopLogsTimestampedCommentFailures(t *testing.T) {
	f := fake.New("main", time.Now, 0)
	f.CommentErr = errors.New("403 Resource not accessible by integration")
	rec := obs.NewRecorder(f, io.Discard, "live")
	q := mergeq.New(rec, mergeq.Config{Base: "main", BatchSize: 1, Depth: 1, MaxWait: time.Minute})
	f.AddPR(1, "main", map[string]string{"f": "x"}, 0)
	f.Enqueue(1)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	stderr := newSyncBuffer()
	wireRecorderLogs(rec, stderr)
	loop(ctx, q, rec, 10*time.Millisecond, stderr)

	if !f.Merged(1, "main") {
		t.Fatal("the PR must land: a failed notice must not roll back the merge")
	}
	out := stderr.String()
	line := regexp.MustCompile(`(?m)^time=\S+ level=ERROR msg="live merge notice on PR #1: 403 Resource not accessible by integration"$`)
	if !line.MatchString(out) {
		t.Fatalf("want a leveled timestamped merge notice failure line, got %q", out)
	}
	if n := q.Stats().LandCommentErrors; n != 1 {
		t.Fatalf("LandCommentErrors = %d, want 1", n)
	}
}

// panickingForge panics inside Tick, the way a bug in queue code would.
type panickingForge struct{ *fake.Forge }

func (panickingForge) ListQueued(context.Context, string) ([]forge.PR, error) {
	panic("boom")
}

// TestLoopRecoversTickPanics covers the lane and shadow loop goroutines: a
// panic on one lane's goroutine used to take down the whole process and the
// -metrics-addr endpoint with it. It is recovered per tick, logged at error
// level with its stack, and the loop keeps ticking; the test completing is
// the process surviving.
func TestLoopRecoversTickPanics(t *testing.T) {
	f := panickingForge{fake.New("main", time.Now, 0)}
	rec := obs.NewRecorder(f, io.Discard, "live")
	q := mergeq.New(rec, mergeq.Config{Base: "main", BatchSize: 1, Depth: 1, MaxWait: time.Minute})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	stderr := newSyncBuffer()
	loop(ctx, q, rec, 10*time.Millisecond, stderr)

	out := stderr.String()
	line := regexp.MustCompile(`(?m)^time=\S+ level=ERROR msg="tick panicked" variant=live panic=boom`)
	if !line.MatchString(out) {
		t.Fatalf("want a leveled tick panic line, got %q", out)
	}
	if n := strings.Count(out, `msg="tick panicked"`); n < 2 {
		t.Fatalf("the loop must keep ticking after a panic, saw %d panic lines in %q", n, out)
	}
	st := q.Stats()
	if st.TickPanics < 2 {
		t.Fatalf("tick panics %d, want the recovered panics counted", st.TickPanics)
	}
	if st.TickErrors != 0 {
		t.Fatalf("tick errors %d, want 0: a recovered panic is not a forge error", st.TickErrors)
	}
	var sb strings.Builder
	q.Snapshot().WritePrometheus(&sb, "")
	if !strings.Contains(sb.String(), "buzzsaw_queue_tick_panics_total ") {
		t.Fatalf("exposition lacks the panic counter:\n%s", sb.String())
	}
}

// panickingRefsForge panics in the integration lane's orphan sweep, the first
// forge call its tick makes, the way a bug in integrator code would.
type panickingRefsForge struct{ *fake.Forge }

func (panickingRefsForge) ListRefs(context.Context, string) ([]string, error) {
	panic("boom")
}

// TestIntegrateLoopRecoversTickPanics covers the integration lane's
// goroutine, the one background loop the per-lane tick-panic guard did not
// cover: a panic there used to kill the whole process and the -metrics-addr
// endpoint with it. It is recovered per tick, logged at error level with its
// stack, counted in integrate_tick_panics_total, and the loop keeps ticking;
// the test completing is the process surviving.
func TestIntegrateLoopRecoversTickPanics(t *testing.T) {
	f := panickingRefsForge{fake.New("main", time.Now, 0)}
	g, err := mergeq.NewIntegrator(f, []mergeq.Lane{{Name: "lane-0", Base: "main-lane-0"}}, mergeq.IntegratorConfig{Trunk: "main"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	stderr := newSyncBuffer()
	integrateLoop(ctx, g, nil, 10*time.Millisecond, stderr)

	out := stderr.String()
	line := regexp.MustCompile(`(?m)^time=\S+ level=ERROR msg="integrate tick panicked" panic=boom`)
	if !line.MatchString(out) {
		t.Fatalf("want a leveled integrate tick panic line, got %q", out)
	}
	if n := strings.Count(out, `msg="integrate tick panicked"`); n < 2 {
		t.Fatalf("the loop must keep ticking after a panic, saw %d panic lines in %q", n, out)
	}
	if n := g.Snapshot().TickPanics; n < 2 {
		t.Fatalf("tick panics %d, want at least 2", n)
	}
}
