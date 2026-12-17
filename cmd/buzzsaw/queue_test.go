package main

import (
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq"
	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
	"github.com/hivecommons/buzzsaw/internal/mergeq/fake"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
)

// The forge token must never default into a Tekton trigger: Tekton sends it
// as a bearer token to the EventListener URL, which is not the forge and may
// not even be HTTPS. Only github-actions and gitlab, which call the forge
// API, keep the forge-token default; a tekton trigger needs an explicit
// -trigger-token-env.
func TestOpenTriggerTokenDefault(t *testing.T) {
	const forgeToken = "forge-secret"
	t.Setenv(forges.DefaultTokenEnv(forges.GitHub), forgeToken)
	t.Setenv("TEKTON_TOKEN", "tekton-secret")

	cases := []struct {
		name    string
		q       queueFlags
		wantTok string
	}{
		{
			name:    "tekton never takes the forge token",
			q:       queueFlags{forgeName: forges.GitHub, trigger: citrigger.KindTekton, triggerURL: "http://listener.example"},
			wantTok: "",
		},
		{
			name: "tekton takes an explicit trigger token",
			q: queueFlags{forgeName: forges.GitHub, trigger: citrigger.KindTekton,
				triggerURL: "http://listener.example", triggerTokenEnv: "TEKTON_TOKEN"},
			wantTok: "tekton-secret",
		},
		{
			name: "github-actions keeps the forge-token default",
			q: queueFlags{forgeName: forges.GitHub, trigger: citrigger.KindGitHubActions,
				repo: "org/r", triggerWorkflow: "ci.yml"},
			wantTok: forgeToken,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trig, err := tc.q.openTrigger()
			if err != nil {
				t.Fatal(err)
			}
			var got string
			switch v := trig.(type) {
			case citrigger.Tekton:
				got = v.Token
			case citrigger.GitHubActions:
				got = v.Token
			default:
				t.Fatalf("openTrigger built %T, want Tekton or GitHubActions", trig)
			}
			if got != tc.wantTok {
				t.Fatalf("trigger token = %q, want %q", got, tc.wantTok)
			}
		})
	}
}

// parseQueueFlags builds the flag set the run command uses, so queueConfig can
// see which flags the user set explicitly.
func parseQueueFlags(t *testing.T, args ...string) (*flag.FlagSet, *queueFlags) {
	t.Helper()
	fs := flag.NewFlagSet("queue run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var qf queueFlags
	qf.register(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return fs, &qf
}

func TestQueueConfigLanes(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		wantLanes int
		wantB     int
		wantD     int
		wantTier  bool
	}{
		{name: "no tier, no lanes", wantLanes: 1, wantB: 6, wantD: 5},
		{name: "lanes flag", args: []string{"-lanes", "4"}, wantLanes: 4, wantB: 6, wantD: 5},
		{name: "tier 250k", args: []string{"-tier", "250k"}, wantLanes: 1, wantB: 6, wantD: 5, wantTier: true},
		{name: "tier 1m", args: []string{"-tier", "1m"}, wantLanes: 1, wantB: 8, wantD: 11, wantTier: true},
		{name: "tier 1m-lanes", args: []string{"-tier", "1m-lanes"}, wantLanes: 4, wantB: 6, wantD: 5, wantTier: true},
		{name: "tier 5m", args: []string{"-tier", "5m"}, wantLanes: 20, wantB: 6, wantD: 5, wantTier: true},
		{name: "lanes overrides tier", args: []string{"-tier", "5m", "-lanes", "3"}, wantLanes: 3, wantB: 6, wantD: 5, wantTier: true},
		{name: "batch and depth override tier", args: []string{"-tier", "1m-lanes", "-batch", "2", "-depth", "1"}, wantLanes: 4, wantB: 2, wantD: 1, wantTier: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs, qf := parseQueueFlags(t, tc.args...)
			cfg, lanes, tier, err := qf.queueConfig(fs, citrigger.Noop{})
			if err != nil {
				t.Fatal(err)
			}
			if lanes != tc.wantLanes {
				t.Errorf("lanes = %d, want %d", lanes, tc.wantLanes)
			}
			if cfg.BatchSize != tc.wantB || cfg.Depth != tc.wantD {
				t.Errorf("batch/depth = %d/%d, want %d/%d", cfg.BatchSize, cfg.Depth, tc.wantB, tc.wantD)
			}
			if (tier != nil) != tc.wantTier {
				t.Errorf("tier resolved = %v, want a tier: %v", tier, tc.wantTier)
			}
		})
	}
}

func TestQueueConfigLanesRejectsBadInput(t *testing.T) {
	for _, args := range [][]string{
		{"-lanes", "0"},
		{"-lanes", "-1"},
		{"-tier", "10m"},
	} {
		fs, qf := parseQueueFlags(t, args...)
		if _, _, _, err := qf.queueConfig(fs, citrigger.Noop{}); err == nil {
			t.Errorf("args %v must be rejected", args)
		}
	}
}

func TestLaneDefs(t *testing.T) {
	want := []mergeq.Lane{
		{Name: "lane-0", Base: "main-lane-0"},
		{Name: "lane-1", Base: "main-lane-1"},
		{Name: "lane-2", Base: "main-lane-2"},
	}
	if got := laneDefs("main", 3); !reflect.DeepEqual(got, want) {
		t.Errorf("laneDefs = %+v, want %+v", got, want)
	}
}

func TestCheckLaneBases(t *testing.T) {
	f := fake.New("main", time.Now, 0)
	root, err := f.BaseTip(context.Background(), "main")
	if err != nil {
		t.Fatal(err)
	}
	f.CreateRef("main-lane-0", root)
	err = checkLaneBases(context.Background(), f, "main", laneDefs("main", 2))
	if err == nil || !strings.Contains(err.Error(), "main-lane-1") || !strings.Contains(err.Error(), "git push origin main:refs/heads/main-lane-1") {
		t.Fatalf("want guidance to create the missing lane branch, got %v", err)
	}
	f.CreateRef("main-lane-1", root)
	if err := checkLaneBases(context.Background(), f, "main", laneDefs("main", 2)); err != nil {
		t.Fatalf("existing lane branches must pass: %v", err)
	}
}

// writeFile is a test helper for routing tables.
func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "routes")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseRoutesPathMode(t *testing.T) {
	p := writeFile(t, "# pattern lane\n/docs/**\tdocs\n/internal/** core\n*\tmixed\n")
	got, err := parseRoutes(p, "")
	if err != nil {
		t.Fatal(err)
	}
	want := &routingTable{
		entries: []mergeq.PathPatternRule{{Pattern: "/docs/**", Lane: "docs"}, {Pattern: "/internal/**", Lane: "core"}},
		owners:  map[string]string{},
		mixed:   "mixed",
		lanes:   []string{"core", "docs", "mixed"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseRoutes = %+v, want %+v", got, want)
	}
	if got, err := parseRoutes("", ""); err != nil || got != nil {
		t.Fatalf("no -routes must parse to nothing, got %+v %v", got, err)
	}
}

func TestParseRoutesCodeownersMode(t *testing.T) {
	p := writeFile(t, "@org/docs docs\n@org/core core\n* mixed\n")
	got, err := parseRoutes(p, "CODEOWNERS")
	if err != nil {
		t.Fatal(err)
	}
	if got.mixed != "mixed" || len(got.entries) != 0 || got.owners["@org/core"] != "core" {
		t.Fatalf("parseRoutes = %+v", got)
	}
}

func TestParseRoutesRejectsBadTables(t *testing.T) {
	cases := []struct {
		name, content, codeowners string
	}{
		{"no mixed lane", "/docs/** docs\n", ""},
		{"two mixed lanes", "* a\n* b\n", ""},
		{"one field", "/docs/**\n", ""},
		{"three fields", "/docs/** docs extra\n", ""},
		{"branch-unsafe lane name", "/docs/** docs/x\n", ""},
		{"missing file", "", ""}, // parse of a path that does not exist
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := c.content
			if p != "" {
				p = writeFile(t, p)
			} else {
				p = filepath.Join(t.TempDir(), "missing")
			}
			if _, err := parseRoutes(p, c.codeowners); err == nil {
				t.Fatalf("table %q must be rejected", c.content)
			}
		})
	}
}

func TestNamedLaneDefs(t *testing.T) {
	want := []mergeq.Lane{{Name: "core", Base: "main-lane-core"}, {Name: "docs", Base: "main-lane-docs"}}
	if got := namedLaneDefs("main", []string{"core", "docs"}); !reflect.DeepEqual(got, want) {
		t.Errorf("namedLaneDefs = %+v, want %+v", got, want)
	}
}

// TestRouterForCodeowners checks the -codeowners wiring end to end: the router
// a table builds routes by the owners of the files a PR touches.
func TestRouterForCodeowners(t *testing.T) {
	qf := &queueFlags{codeowners: writeFile(t, "/docs/ @org/docs\n/internal/ @org/core\n")}
	table, err := parseRoutes(writeFile(t, "@org/docs docs\n@org/core core\n* mixed\n"), qf.codeowners)
	if err != nil {
		t.Fatal(err)
	}
	route, err := qf.routerFor(table)
	if err != nil {
		t.Fatal(err)
	}
	pr := func(files ...string) forge.PR { return forge.PR{Files: files} }
	if got := route(pr("docs/a.md")); got != "docs" {
		t.Errorf("docs file routed to %q", got)
	}
	if got := route(pr("internal/x.go")); got != "core" {
		t.Errorf("internal file routed to %q", got)
	}
	if got := route(pr("docs/a.md", "internal/x.go")); got != "mixed" {
		t.Errorf("cross-area PR routed to %q", got)
	}
}
