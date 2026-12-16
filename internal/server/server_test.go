package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/app"
	"github.com/hivecommons/buzzsaw/internal/diagnose"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/testutil"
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
	for _, k := range []string{"Recommendation", "metric", "saving", "Diagnosis", "MeasureReport", "SizeResult"} {
		if _, ok := schemas[k]; !ok {
			t.Errorf("missing schema %s", k)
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
