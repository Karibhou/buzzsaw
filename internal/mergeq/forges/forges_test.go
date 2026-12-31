package forges_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forge"
	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
	"github.com/hivecommons/buzzsaw/internal/mergeq/policy"
)

func TestOpenSelectsAdapter(t *testing.T) {
	t.Setenv(forges.URLEnv, "")
	cases := []struct {
		forge, url, kind string
		wantErr          bool
	}{
		{"", "", "github", false},
		{"github", "", "github", false},
		{"forgejo", "https://h/api/v1", "forgejo", false},
		{"gitea", "https://h/api/v1", "gitea", false},
		{"gitlab", "", "gitlab", false},
		{"forgejo", "", "", true},
		{"bitbucket", "https://h", "", true},
	}
	for _, c := range cases {
		f, err := forges.Open(forges.Options{Forge: c.forge, Repo: "o/r", APIURL: c.url})
		if (err != nil) != c.wantErr || (err == nil && f.Kind() != c.kind) {
			t.Errorf("Open(%q, %q) = %v, %v; want kind %q err %v", c.forge, c.url, f, err, c.kind, c.wantErr)
		}
	}
}

// TestOpenRejectsPerForgeOptions pins issue #589: an Options field only some
// forges honor must fail Open for the others instead of being silently
// dropped, and the zero value of every field must stay valid on every forge,
// so an unset field keeps meaning "forge default".
func TestOpenRejectsPerForgeOptions(t *testing.T) {
	t.Setenv(forges.URLEnv, "")
	tokenSource := func(context.Context) (string, error) { return "t", nil }
	options := []struct {
		flag      string
		set       func(*forges.Options)
		honoredBy []string
	}{
		{"-exclude-branches", func(o *forges.Options) { o.ExcludeBranches = []string{"sync/"} }, []string{forges.GitHub}},
		{"-allow-forks", func(o *forges.Options) { o.AllowForks = true }, []string{forges.GitHub}},
		{"-app-id", func(o *forges.Options) { o.TokenSource = tokenSource }, []string{forges.GitHub}},
		{"-list-cache", func(o *forges.Options) { o.ListCacheTTL = time.Minute }, []string{forges.Forgejo, forges.Gitea}},
		{"-git-merge", func(o *forges.Options) { o.GitMerge = true }, []string{forges.Forgejo, forges.Gitea}},
	}
	for _, opt := range options {
		for _, forge := range []string{"", forges.GitHub, forges.Forgejo, forges.Gitea, forges.GitLab} {
			name := forges.Normalize(forge)
			wantErr := ""
			if !slices.Contains(opt.honoredBy, name) {
				wantErr = fmt.Sprintf("%s is %s only, not %s", opt.flag, strings.Join(opt.honoredBy, "/"), name)
			}
			t.Run(opt.flag+" on "+name, func(t *testing.T) {
				o := forges.Options{Forge: forge, Repo: "o/r", APIURL: "https://h/api/v1"}
				opt.set(&o)
				_, err := forges.Open(o)
				got := ""
				if err != nil {
					got = err.Error()
				}
				if got != wantErr {
					t.Fatalf("Open = %q, want %q", got, wantErr)
				}
			})
		}
	}
	// The zero value of every field is valid everywhere.
	for _, forge := range []string{"", forges.GitHub, forges.Forgejo, forges.Gitea, forges.GitLab} {
		if _, err := forges.Open(forges.Options{Forge: forge, Repo: "o/r", APIURL: "https://h/api/v1"}); err != nil {
			t.Errorf("Open(%q) with only zero options = %v, want no error", forge, err)
		}
	}
}

func TestEnvSuppliesSelfHostedURL(t *testing.T) {
	t.Setenv(forges.URLEnv, "https://git.example.com/api/v1")
	if _, err := forges.Open(forges.Options{Forge: "gitea", Repo: "o/r"}); err != nil {
		t.Fatal(err)
	}
}

// The queue exposition reads the budget through forge.RateReporter, so the
// adapter Open hands out must keep implementing it (a wrapper here would
// silently drop the series).
func TestOpenGitHubAdapterReportsRateBudget(t *testing.T) {
	f, err := forges.Open(forges.Options{Forge: "github", Repo: "o/r"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.(forge.RateReporter); !ok {
		t.Fatal("the github adapter must report its rate budget so the queue exposition carries it")
	}
}

// TestOpenGitHubHonorsAdmitAnyLabels pins the wiring issue #382 reports: the
// label flags and -label-profile resolve into policy.Labels.AdmitAny, and the
// GitHub adapter Open builds must admit on those labels like the Forgejo,
// Gitea and GitLab adapters do, instead of falling back to the queue label.
func TestOpenGitHubHonorsAdmitAnyLabels(t *testing.T) {
	labels, err := policy.Profile(policy.ProfileHive)
	if err != nil {
		t.Fatal(err)
	}
	type label struct {
		Name string `json:"name"`
	}
	type pull struct {
		Number int `json:"number"`
		Head   struct {
			SHA  string `json:"sha"`
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Labels []label `json:"labels"`
	}
	mk := func(n int, names ...string) pull {
		var p pull
		p.Number = n
		p.Head.SHA, p.Head.Ref, p.Head.Repo.FullName = "s", "feat/x", "o/r"
		for _, name := range names {
			p.Labels = append(p.Labels, label{Name: name})
		}
		return p
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]pull{
			mk(1, policy.HiveActionableLabel),
			mk(2, policy.HiveClaimedLabel),
			mk(3, "queue"),
		})
	}))
	defer srv.Close()
	f, err := forges.Open(forges.Options{Repo: "o/r", APIURL: srv.URL, Labels: labels})
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.ListQueued(context.Background(), "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("the hive profile admits the stage-labelled PRs through the GitHub adapter: %+v", got)
	}
	for _, p := range got {
		if p.Number == 3 {
			t.Fatalf("a PR carrying only the queue label is not admitted under the hive profile: %+v", got)
		}
	}
}
