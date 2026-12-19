package diagnose

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/ci"
	"github.com/hivecommons/buzzsaw/internal/measure"
	"github.com/hivecommons/buzzsaw/internal/recommend"
	"github.com/hivecommons/buzzsaw/internal/testutil"
)

func TestCacheFamilyOf(t *testing.T) {
	tests := map[string]string{
		"Linux-go-0123456789abcdef":       "Linux-go-*",
		"Linux-go-fedcba9876543210":       "Linux-go-*",
		"npm-Linux-00ff00ff00ff":          "npm-Linux-*",
		"docker-layers-v1.2.3":            "docker-layers-*",
		"cargo-registry-1.75.0-x86_64":    "cargo-registry-*-x86_64",
		"build-123456789":                 "build-*",
		"pip-ubuntu-22.04-py3.11":         "pip-ubuntu-*-py3.11",
		"setup-go-Linux-arm64-go1.24":     "setup-go-Linux-arm64-go1.24",
		"Linux-go-0123456789abcdef-12345": "Linux-go-*-12345",
	}
	for in, want := range tests {
		if got := CacheFamilyOf(in); got != want {
			t.Errorf("CacheFamilyOf(%q)=%q want %q", in, got, want)
		}
	}
}

func TestBuildCacheReport(t *testing.T) {
	opts := Options{}.withDefaults()
	tests := []struct {
		name     string
		usageGB  float64
		caches   []ci.CacheEntry
		risk     string
		capPct   float64
		overage  float64
		usd      float64
		families int
		dupGB    float64
		oras     bool
	}{
		{name: "under cap, small reused cache", usageGB: 3, caches: []ci.CacheEntry{testutil.Cache(1, "go-aaaaaaaa", "main", 0.8, 2)}, risk: EvictionRiskNone, capPct: 0.3},
		{name: "elevated", usageGB: 8.5, caches: []ci.CacheEntry{testutil.Cache(1, "go-aaaaaaaa", "main", 8.5, 0)}, risk: EvictionRiskElevated, capPct: 0.85},
		{
			name:    "over cap with duplicates",
			usageGB: 12,
			caches: []ci.CacheEntry{
				testutil.Cache(1, "go-aaaaaaaa", "refs/heads/main", 5, 3),
				testutil.Cache(2, "go-bbbbbbbb", "refs/pull/1/merge", 4, 0),
				testutil.Cache(3, "go-cccccccc", "refs/pull/2/merge", 3, 0),
			},
			risk: EvictionRiskHigh, capPct: 1.2, overage: 2, usd: 0.14, families: 1, dupGB: 7, oras: true,
		},
		{name: "big single cache never reused is not an oras candidate", usageGB: 6, caches: []ci.CacheEntry{testutil.Cache(1, "img-aaaaaaaa", "main", 6, 0)}, risk: EvictionRiskNone, capPct: 0.6},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rep := buildCacheReport(ci.CacheUsage{ActiveBytes: int64(tc.usageGB * testutil.GB), ActiveCount: len(tc.caches)}, tc.caches, opts, testutil.Epoch)
			if rep.Label != recommend.LabelMeasured || rep.EstOverageUSDMonth.Label != recommend.LabelEstimate {
				t.Errorf("labels: %+v", rep)
			}
			if rep.EvictionRisk != tc.risk || rep.CapPct != tc.capPct || rep.OverageGB != tc.overage || rep.EstOverageUSDMonth.Value != tc.usd {
				t.Errorf("risk %s cap %v overage %v usd %v; want %s %v %v %v", rep.EvictionRisk, rep.CapPct, rep.OverageGB, rep.EstOverageUSDMonth.Value, tc.risk, tc.capPct, tc.overage, tc.usd)
			}
			if len(rep.DuplicateFamilies) != tc.families {
				t.Fatalf("families %+v want %d", rep.DuplicateFamilies, tc.families)
			}
			if tc.families > 0 {
				f := rep.DuplicateFamilies[0]
				if f.DuplicateGB != tc.dupGB || f.ORASCandidate != tc.oras || f.Refs != 3 || f.Reused != 1 {
					t.Errorf("family %+v", f)
				}
			}
			if len(rep.TopKeys) != len(tc.caches) || (len(rep.TopKeys) > 1 && rep.TopKeys[0].SizeGB < rep.TopKeys[1].SizeGB) {
				t.Errorf("top keys %+v", rep.TopKeys)
			}
		})
	}
}

func TestCacheRulesFromFixture(t *testing.T) {
	d := run(t, Options{MinSamples: 2})
	if d.Cache == nil || d.Cache.ActiveGB != 9.5 || d.Cache.CapPct != 0.95 || d.Cache.EvictionRisk != EvictionRiskElevated {
		t.Fatalf("cache report: %+v", d.Cache)
	}
	rules := map[string]recommend.Recommendation{}
	for _, r := range d.Recommendations {
		rules[r.Rule+"|"+r.ProposedChange.Target.Job] = r
	}
	if _, ok := rules[recommend.RuleCacheCapThrash+"|"]; !ok {
		t.Errorf("cap rule did not fire at 95%%: %v", keys(rules))
	}
	if r, ok := rules[recommend.RuleCacheDuplicateKeys+"|Linux-go-*"]; !ok || r.Size != recommend.SizeS {
		t.Errorf("duplicate rule for Linux-go-* missing: %v", keys(rules))
	}
	if _, ok := rules[recommend.RuleCacheORASCandidate+"|docker-layers-*"]; !ok {
		t.Errorf("oras rule for docker-layers-* missing: %v", keys(rules))
	}
	if _, ok := rules[recommend.RuleCacheORASCandidate+"|npm-Linux-*"]; ok {
		t.Error("a 0.5 GB cache must not be an oras candidate")
	}
	for k, r := range rules {
		if strings.HasPrefix(k, "cache-") && (r.EstMinutesSaved.Label != recommend.LabelEstimate || r.SafetyCheck.Replay.Status != recommend.ReplayNotApplicable) {
			t.Errorf("%s: cache rules claim no measured minutes: %+v", k, r.EstMinutesSaved)
		}
	}
}

func TestCacheRulesNeedEvidence(t *testing.T) {
	fx := testutil.Fixture()
	rep, _ := measure.Compute(context.Background(), fx.Runs, fx)
	tests := []struct {
		name  string
		setup func(*testutil.FakeAdapter)
		note  string
		rules bool
	}{
		{name: "usage unavailable", setup: func(f *testutil.FakeAdapter) { f.CacheErr = errors.New("403 actions:read") }, note: "cache usage unavailable: 403 actions:read"},
		{name: "quiet cache", setup: func(f *testutil.FakeAdapter) {
			f.Usage = ci.CacheUsage{ActiveBytes: testutil.GB, ActiveCount: 1}
			f.Caches = []ci.CacheEntry{testutil.Cache(1, "go-aaaaaaaa", "main", 1, 2)}
		}},
		{name: "full cache", setup: func(*testutil.FakeAdapter) {}, rules: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := testutil.Fixture()
			tc.setup(f)
			d, err := Diagnose(context.Background(), f, f.Runs, rep, Options{MinSamples: 2})
			if err != nil {
				t.Fatal(err)
			}
			if d.Cache == nil || d.Cache.Note != tc.note {
				t.Fatalf("cache %+v want note %q", d.Cache, tc.note)
			}
			fired := false
			for _, r := range d.Recommendations {
				fired = fired || strings.HasPrefix(r.Rule, "cache-")
			}
			if fired != tc.rules {
				t.Errorf("cache rules fired=%v want %v", fired, tc.rules)
			}
		})
	}
}

func TestCacheRulesWithoutRuns(t *testing.T) {
	fx := testutil.Fixture()
	fx.Runs = nil
	rep, _ := measure.Compute(context.Background(), nil, fx)
	d, err := Diagnose(context.Background(), fx, nil, rep, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Recommendations) == 0 || d.Recommendations[0].Rule[:6] != "cache-" {
		t.Fatalf("cache rules must fire with no runs in the window: %+v", d.Recommendations)
	}
}

func TestNoCacheSource(t *testing.T) {
	fx := testutil.Fixture()
	rep, _ := measure.Compute(context.Background(), fx.Runs, fx)
	d, err := Diagnose(context.Background(), plainAdapter{fx}, fx.Runs, rep, Options{MinSamples: 2})
	if err != nil {
		t.Fatal(err)
	}
	if d.Cache != nil {
		t.Fatalf("adapter without CacheSource must omit the cache report: %+v", d.Cache)
	}
}

// plainAdapter exposes only ci.Adapter, hiding the fixture's cache source.
type plainAdapter struct{ fx *testutil.FakeAdapter }

func (p plainAdapter) Name() string { return p.fx.Name() }
func (p plainAdapter) Repo() string { return p.fx.Repo() }
func (p plainAdapter) ListRuns(ctx context.Context, q ci.Query) ([]ci.Run, error) {
	return p.fx.ListRuns(ctx, q)
}
func (p plainAdapter) PullRequest(ctx context.Context, n int) (ci.PullRequest, error) {
	return p.fx.PullRequest(ctx, n)
}
func (p plainAdapter) PullRequestFiles(ctx context.Context, n int) ([]string, error) {
	return p.fx.PullRequestFiles(ctx, n)
}
