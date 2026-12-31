package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/loop"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/panel"
	"github.com/hivecommons/buzzsaw/internal/testutil"
	"github.com/hivecommons/buzzsaw/internal/unstick"
)

func fakeBackend(t *testing.T) Backend {
	fx := testutil.Fixture()
	return Backend{
		Measure: func(ctx context.Context, s app.Source) (measure.Report, error) {
			rep, err := measure.Compute(ctx, fx.Runs, fx, measure.Options{MinSamples: s.MinSamples})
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
			rep, _ := measure.Compute(ctx, fx.Runs, fx, measure.Options{MinSamples: 2})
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
			if r.ChangeCI != nil {
				t.Errorf("three changes below the default min_samples: change_ci = %+v, want null", r.ChangeCI)
			}
		}},
		{"measure min_samples opens the split", "/v1/measure?repo=acme/widgets&min_samples=2", 200, func(t *testing.T, b []byte) {
			var r measure.Report
			if err := json.Unmarshal(b, &r); err != nil {
				t.Fatal(err)
			}
			if r.ChangeCI == nil || r.ChangeCI.N != 3 {
				t.Errorf("change_ci = %+v, want a split over the fixture's three merged PRs", r.ChangeCI)
			}
		}},
		{"measure needs repo", "/v1/measure", 400, nil},
		{"measure bad max_pages", "/v1/measure?repo=a/b&max_pages=x", 400, nil},
		{"measure bad min_samples", "/v1/measure?repo=a/b&min_samples=x", 400, nil},
		{"measure max_pages at cap", "/v1/measure?repo=acme/widgets&max_pages=100", 200, nil},
		{"measure max_pages over cap", "/v1/measure?repo=a/b&max_pages=101", 400, nil},
		{"diagnose max_pages over cap", "/v1/diagnose?repo=a/b&max_pages=1000000", 400, nil},
		{"panel max_pages over cap", "/v1/panel?repo=a/b&max_pages=101", 400, nil},
		{"diagnose bad replay_prs", "/v1/diagnose?repo=a/b&replay_prs=x", 400, nil},
		{"diagnose replay_prs at cap", "/v1/diagnose?repo=acme/widgets&replay_prs=400", 200, nil},
		{"diagnose replay_prs over cap", "/v1/diagnose?repo=a/b&replay_prs=401", 400, nil},
		{"panel replay_prs at cap", "/v1/panel?repo=acme/widgets&replay_prs=400", 200, nil},
		{"panel replay_prs over cap", "/v1/panel?repo=a/b&replay_prs=1000000", 400, nil},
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
			if p.ChangeCI == nil || p.ChangeCI.N != 3 || p.ChangeCIDefinedAs == "" {
				t.Errorf("change_ci = %+v (defined_as %q), want a split over the fixture's three merged PRs", p.ChangeCI, p.ChangeCIDefinedAs)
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
		{"size inf merges", "/v1/size?merges_per_year=Inf", 400, nil},
		{"size stale prob out of range", "/v1/size?stale_prob=99", 400, nil},
		{"size negative h1", "/v1/size?h1=-3", 400, nil},
		{"size negative min per head", "/v1/size?min_per_head=-5", 400, nil},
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
	tests := map[string]string{
		"missing":       "",
		"missing owner": "/widgets",
		"missing name":  "acme/",
		"extra segment": "acme/widgets/archive",
		"punctuation":   "acme/widgets:preview",
		"double dot":    "acme/widgets..preview",
		"single dot":    "acme/.",
	}
	for _, endpoint := range []string{"/v1/measure", "/v1/diagnose", "/v1/panel", "/v1/unstick"} {
		for name, repo := range tests {
			t.Run(endpoint+"/"+name, func(t *testing.T) {
				target := endpoint + "?repo=" + url.QueryEscape(repo)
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

// TestRespondEncodeFailure keeps a serialization failure from being committed
// as a 200 with an empty body: json.Encoder refuses Inf and NaN, so respond
// must answer 500 with the standard error body instead.
func TestRespondEncodeFailure(t *testing.T) {
	rec := httptest.NewRecorder()
	respond(rec, math.Inf(1), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code %d want %d: %s", rec.Code, http.StatusInternalServerError, rec.Body)
	}
	var m map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || m["error"] == "" {
		t.Errorf("body %s: %v", rec.Body, err)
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

// TestServeDrain covers the budget Serve gives in-flight requests once its
// context is cancelled: a request that finishes within drainTimeout is served
// to its caller, and only a budget spent while a request is still in flight
// reports context.DeadlineExceeded.
func TestServeDrain(t *testing.T) {
	tests := []struct {
		name    string
		drain   time.Duration // drainTimeout override for the case
		hold    time.Duration // when the handler releases the request once the drain started; 0 holds past the verdict
		wantErr error         // what drain reports
		wantOK  bool          // the caller receives the response
	}{
		{"in-flight request finishes within the budget", 5 * time.Second, 300 * time.Millisecond, nil, true},
		{"budget expires while the request is still held", 150 * time.Millisecond, 0, context.DeadlineExceeded, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			old := drainTimeout
			drainTimeout = tc.drain
			t.Cleanup(func() { drainTimeout = old })

			started := make(chan struct{})
			release := make(chan struct{})
			// The fallback bounds the hold, so a drain that wrongly waits for
			// the handler fails in seconds instead of hanging the test.
			h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				close(started)
				select {
				case <-release:
				case <-time.After(10 * time.Second):
				}
				fmt.Fprintln(w, "ok")
			})
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
			srv := &http.Server{Handler: h, ReadHeaderTimeout: readTimeout, WriteTimeout: writeTimeout}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { _ = srv.Close() })

			type clientResult struct {
				resp *http.Response
				err  error
			}
			crc := make(chan clientResult, 1)
			go func() {
				resp, err := http.Get("http://" + ln.Addr().String() + "/healthz")
				crc <- clientResult{resp, err}
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("request never reached the handler")
			}
			drc := make(chan error, 1)
			go func() { drc <- drain(srv) }()
			if tc.hold > 0 {
				time.Sleep(tc.hold)
				close(release)
			}
			select {
			case err := <-drc:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("drain error %v, want %v", err, tc.wantErr)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("drain never returned")
			}
			if tc.hold == 0 {
				close(release)
			}
			select {
			case cr := <-crc:
				if cr.err != nil {
					if tc.wantOK {
						t.Errorf("caller error %v", cr.err)
					}
					return
				}
				defer cr.resp.Body.Close()
				b, err := io.ReadAll(cr.resp.Body)
				if tc.wantOK && (err != nil || string(b) != "ok\n") {
					t.Errorf("caller got %q, %v; want %q", b, err, "ok\n")
				}
			case <-time.After(15 * time.Second):
				t.Fatal("caller never returned")
			}
		})
	}
}

// TestDrainTimeoutCoversRequestBudget pins the invariant the drain budget
// exists for: it must cover the request budget every /v1 handler runs under,
// so a shutdown never aborts a request the API contract permits.
func TestDrainTimeoutCoversRequestBudget(t *testing.T) {
	if drainTimeout < requestTimeout {
		t.Fatalf("drainTimeout %s is below the %s request budget", drainTimeout, requestTimeout)
	}
}
