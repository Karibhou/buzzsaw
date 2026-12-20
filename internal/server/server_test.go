package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/loop"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/panel"
	"github.com/hivecommons/buzzsaw/internal/reviewtime"
	"github.com/hivecommons/buzzsaw/internal/testutil"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

func fakeBackend(t *testing.T) Backend {
	fx := testutil.Fixture()
	return Backend{
		Measure: func(ctx context.Context, s app.Source) (measure.Report, error) {
			rep, err := measure.Compute(ctx, fx.Runs, fx)
			rep.Repo = s.Repo
			return rep, err
		},
		Diagnose: func(ctx context.Context, s app.Source, o diagnose.Options) (diagnose.Diagnosis, error) {
			rep, _ := measure.Compute(ctx, fx.Runs, fx)
			rep.Repo, rep.Backend = s.Repo, "fake"
			o.MinSamples = 2
			return diagnose.Diagnose(ctx, fx, fx.Runs, rep, o)
		},
		Panel: func(ctx context.Context, s app.Source, o diagnose.Options) (panel.Panel, error) {
			rep, _ := measure.Compute(ctx, fx.Runs, fx)
			rep.Repo = s.Repo
			rep.Since, rep.Until = testutil.Epoch, testutil.Epoch.Add(2*time.Hour)
			o.MinSamples = 2
			d, err := diagnose.Diagnose(ctx, fx, fx.Runs, rep, o)
			return panel.Build(rep, d, nil), err
		},
	}
}

func TestEndpoints(t *testing.T) {
	h := New(fakeBackend(t))
	tests := []struct {
		name, url string
		code      int
		check     func(t *testing.T, body []byte)
	}{
		{"measure ok", "/v1/measure?repo=acme/widgets", 200, func(t *testing.T, b []byte) {
			var r measure.Report
			if err := json.Unmarshal(b, &r); err != nil || r.Heads != 5 || r.Repo != "acme/widgets" {
				t.Errorf("%v %+v", err, r)
			}
		}},
		{"measure needs repo", "/v1/measure", 400, nil},
		{"measure bad max_pages", "/v1/measure?repo=a/b&max_pages=x", 400, nil},
		{"measure max_pages at cap", "/v1/measure?repo=acme/widgets&max_pages=100", 200, nil},
		{"measure max_pages over cap", "/v1/measure?repo=a/b&max_pages=101", 400, nil},
		{"diagnose max_pages over cap", "/v1/diagnose?repo=a/b&max_pages=1000000", 400, nil},
		{"panel max_pages over cap", "/v1/panel?repo=a/b&max_pages=101", 400, nil},
		{"diagnose ok", "/v1/diagnose?repo=acme/widgets", 200, func(t *testing.T, b []byte) {
			var d diagnose.Diagnosis
			if err := json.Unmarshal(b, &d); err != nil || len(d.Recommendations) == 0 {
				t.Errorf("%v %+v", err, d)
			}
		}},
		{"diagnose issues", "/v1/diagnose?repo=acme/widgets&format=issues", 200, func(t *testing.T, b []byte) {
			if !strings.Contains(string(b), "buzzsaw:id=bz-") {
				t.Errorf("no marker in %s", b)
			}
		}},
		{"panel ok", "/v1/panel?repo=acme/widgets", 200, func(t *testing.T, b []byte) {
			var p panel.Panel
			if err := json.Unmarshal(b, &p); err != nil || p.Repo != "acme/widgets" || p.Pace.PeakPerHr != 86 || len(p.Recommendations) == 0 {
				t.Errorf("%v %+v", err, p)
			}
		}},
		{"panel needs repo", "/v1/panel", 400, nil},
		{"panel bad min_samples", "/v1/panel?repo=a/b&min_samples=x", 400, nil},
		{"diagnose bad format", "/v1/diagnose?repo=a/b&format=xml", 400, nil},
		{"size default", "/v1/size", 200, func(t *testing.T, b []byte) {
			var m map[string]any
			json.Unmarshal(b, &m)
			if m["tier"] != "250k" || m["merge_queue"] != "batched" {
				t.Errorf("%v", m)
			}
		}},
		{"size 1m with override", "/v1/size?merges_per_year=1000000&batch=8", 200, func(t *testing.T, b []byte) {
			var m struct {
				Tier   string
				Params struct {
					Batch float64 `json:"batch_size"`
				}
			}
			json.Unmarshal(b, &m)
			if m.Tier != "1m" || m.Params.Batch != 8 {
				t.Errorf("%+v", m)
			}
		}},
		{"size invalid", "/v1/size?batch=0", 400, nil},
		{"size bad number", "/v1/size?batch=abc", 400, nil},
		{"health", "/healthz", 200, nil},
		{"ready without panel cache", "/readyz", 200, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
			if rec.Code != tc.code {
				t.Fatalf("code %d want %d: %s", rec.Code, tc.code, rec.Body)
			}
			if tc.check != nil {
				tc.check(t, rec.Body.Bytes())
			}
		})
	}
}

func TestRepoEndpointsRejectInvalidRepo(t *testing.T) {
	// A zero-value backend makes any accidental dispatch fail the test.
	h := New(Backend{})
	tests := []struct {
		name string
		repo string
	}{
		{"missing", ""},
		{"missing owner", "/widgets"},
		{"missing name", "acme/"},
		{"extra segment", "acme/widgets/archive"},
		{"punctuation", "acme/widgets:preview"},
		{"double dot", "acme/widgets..preview"},
		{"single dot", "acme/."},
	}
	for _, endpoint := range []string{"/v1/measure", "/v1/diagnose", "/v1/panel", "/v1/unstick"} {
		for _, tc := range tests {
			t.Run(endpoint+"/"+tc.name, func(t *testing.T) {
				target := endpoint + "?repo=" + url.QueryEscape(tc.repo)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("code %d want %d: %s", rec.Code, http.StatusBadRequest, rec.Body)
				}
			})
		}
	}
}

func TestPostNotAllowed(t *testing.T) {
	rec := httptest.NewRecorder()
	New(fakeBackend(t)).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/size", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("code %d", rec.Code)
	}
}

// TestOpenAPIGolden keeps docs/openapi.json in sync with the generated spec.
func TestOpenAPIGolden(t *testing.T) {
	spec, err := Spec()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(spec, &doc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(spec), "#/$defs") {
		t.Error("unrewritten $defs ref")
	}
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	for _, k := range []string{"Recommendation", "metric", "saving", "Diagnosis", "MeasureReport", "SizeResult", "Panel"} {
		if _, ok := schemas[k]; !ok {
			t.Errorf("missing schema %s", k)
		}
	}
	for _, m := range regexp.MustCompile(`#/components/schemas/([A-Za-z]+)`).FindAllStringSubmatch(string(spec), -1) {
		if _, ok := schemas[m[1]]; !ok {
			t.Errorf("unresolved schema reference %s", m[1])
		}
	}
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile("../../docs/openapi.json", spec, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("../../docs/openapi.json")
	if err != nil || string(want) != string(spec) {
		t.Fatalf("docs/openapi.json is stale; run UPDATE_GOLDEN=1 go test ./internal/server (err=%v)", err)
	}
}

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

func TestParseRepos(t *testing.T) {
	tests := []struct {
		in      string
		want    []string
		wantErr bool
	}{
		{"", nil, false},
		{"o/r", []string{"o/r"}, false},
		{" o/r , a/b,", []string{"o/r", "a/b"}, false},
		{"o/r,nope", nil, true},
		{"../x", nil, true},
	}
	for _, tt := range tests {
		got, err := ParseRepos(tt.in)
		if (err != nil) != tt.wantErr || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("ParseRepos(%q) = %v, %v; want %v, err %v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

// TestConfiguredKeyMatchesPlainRequest keeps the pinned entry's key equal to
// the key a plain /v1/panel?repo=REPO request computes, so such a request
// shares the pinned entry instead of adding a second one.
func TestConfiguredKeyMatchesPlainRequest(t *testing.T) {
	src, err := sourceFrom(url.Values{"repo": {"o/r"}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := configuredKey("o/r"), panelKey(src, diagnose.Options{}); got != want {
		t.Fatalf("configuredKey = %q; want %q", got, want)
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

func TestUnstickEndpointCachesAndValidates(t *testing.T) {
	var calls int
	b := Backend{Unstick: func(_ context.Context, q UnstickQuery) (unstick.Report, error) {
		calls++
		return unstick.Report{SchemaVersion: unstick.SchemaVersion, Repo: q.Repo, Profile: q.Profile}, nil
	}}
	srv := httptest.NewServer(New(b))
	defer srv.Close()
	for i := 0; i < 2; i++ {
		resp, err := http.Get(srv.URL + "/v1/unstick?repo=o/r&profile=hive")
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("status %v err %v", resp.StatusCode, err)
		}
		resp.Body.Close()
	}
	if calls != 1 {
		t.Errorf("backend called %d times, want 1 (cached)", calls)
	}
	wantBadRequests(t, srv.URL, "/v1/unstick")
}

func TestLoopEndpoint(t *testing.T) {
	var calls int
	b := Backend{Loop: func(_ context.Context, q UnstickQuery) (loop.Report, error) {
		calls++
		return loop.Report{SchemaVersion: loop.SchemaVersion, Repo: q.Repo, Mode: unstick.ModeDryRun,
			Summary: loop.Summary{ToQueue: 2, ToUnstick: 1}}, nil
	}}
	srv := httptest.NewServer(New(b))
	defer srv.Close()
	for i := 0; i < 2; i++ {
		resp, err := http.Get(srv.URL + "/v1/loop?repo=o/r&profile=hive")
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("status %v err %v", resp.StatusCode, err)
		}
		var rep loop.Report
		if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil || rep.Mode != unstick.ModeDryRun || rep.Summary.ToQueue != 2 {
			t.Fatalf("%v %+v", err, rep)
		}
		resp.Body.Close()
	}
	if calls != 1 {
		t.Errorf("backend called %d times, want 1 (cached)", calls)
	}
	wantBadRequests(t, srv.URL, "/v1/loop")
	rec := httptest.NewRecorder()
	New(Backend{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/loop?repo=o/r", nil))
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("no backend: status %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	New(b).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/loop?repo=o/r", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d", rec.Code)
	}
}

// wantBadRequests checks that path rejects a missing repo and a path-traversal profile.
func wantBadRequests(t *testing.T, base, path string) {
	t.Helper()
	for _, u := range []string{path, path + "?repo=o/r&profile=../x"} {
		resp, _ := http.Get(base + u)
		if resp.StatusCode != 400 {
			t.Errorf("%s: status %d, want 400", u, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestFailedRefreshIsLoggedAndExposedInMetrics(t *testing.T) {
	var buf strings.Builder
	var mu sync.Mutex
	logger.SetOutput(writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return buf.Write(p) }))
	defer logger.SetOutput(os.Stderr)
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
		`buzzsaw_http_requests_total{code="400"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q:\n%s", want, body)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{"panel refresh failed repo=o/r", `GET "/v1/measure" status=400`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log missing %q:\n%s", want, buf.String())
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

func TestMemoDoesNotBlockOtherQueries(t *testing.T) {
	c := &memo[string, int]{ttl: time.Hour}
	release := make(chan struct{})
	started := make(chan struct{})
	var slowCalls atomic.Int32
	slow := func(context.Context, string) (int, error) {
		slowCalls.Add(1)
		started <- struct{}{}
		<-release
		return 1, nil
	}
	fast := func(context.Context, string) (int, error) { return 2, nil }
	if _, err := c.get(context.Background(), "cached", fast); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := c.get(context.Background(), "slow", slow); err != nil || v != 1 {
				t.Errorf("slow get = %d, %v", v, err)
			}
		}()
	}
	<-started
	done := make(chan struct{})
	go func() {
		defer close(done)
		if v, _ := c.get(context.Background(), "cached", fast); v != 2 {
			t.Errorf("cached = %d", v)
		}
		if v, _ := c.get(context.Background(), "other", fast); v != 2 {
			t.Errorf("other = %d", v)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cached and distinct queries blocked behind a running compute")
	}
	var sb strings.Builder
	c.write(&sb, "unstick")
	if !strings.Contains(sb.String(), "buzzsaw_unstick_inflight 1\n") {
		t.Errorf("metrics missing in-flight gauge:\n%s", sb.String())
	}
	close(release)
	wg.Wait()
	if n := slowCalls.Load(); n != 1 {
		t.Errorf("slow compute ran %d times, want 1 (shared)", n)
	}
}

func TestMemoPanicReleasesFlight(t *testing.T) {
	c := &memo[string, int]{ttl: time.Hour}
	func() {
		defer func() { _ = recover() }()
		_, _ = c.get(context.Background(), "q", func(context.Context, string) (int, error) { panic("boom") })
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v, err := c.get(ctx, "q", func(context.Context, string) (int, error) { return 7, nil })
	if err != nil || v != 7 {
		t.Fatalf("get after panic = %d, %v; want 7, nil", v, err)
	}
	if len(c.inflight) != 0 {
		t.Errorf("inflight entries leaked: %d", len(c.inflight))
	}
}

func TestMemoFollowerSurvivesLeaderCancel(t *testing.T) {
	c := &memo[string, int]{ttl: time.Hour}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	started := make(chan struct{})
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		_, _ = c.get(leaderCtx, "q", func(ctx context.Context, _ string) (int, error) {
			close(started)
			<-ctx.Done()
			return 0, ctx.Err()
		})
	}()
	<-started
	res := make(chan error, 1)
	go func() {
		v, err := c.get(context.Background(), "q", func(context.Context, string) (int, error) { return 9, nil })
		if err == nil && v != 9 {
			err = context.DeadlineExceeded
		}
		res <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancelLeader()
	<-leaderDone
	select {
	case err := <-res:
		if err != nil {
			t.Fatalf("follower inherited leader failure: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follower never completed")
	}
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
