package ghtoken

import (
	"errors"
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/testutil"
)

func TestResolve(t *testing.T) {
	errGH := errors.New("gh: not logged in")
	cases := []struct {
		name    string
		env     map[string]string
		order   []string
		ghOut   string
		ghErr   error
		wantTok string
		wantErr string
	}{
		{name: "first variable wins", env: map[string]string{GitHubTokenEnv: "wf", GHTokenEnv: "gh"},
			order: []string{GitHubTokenEnv, GHTokenEnv}, wantTok: "wf"},
		{name: "caller order decides", env: map[string]string{GitHubTokenEnv: "wf", GHTokenEnv: "gh"},
			order: []string{GHTokenEnv}, wantTok: "gh"},
		{name: "blank variable is skipped", env: map[string]string{GitHubTokenEnv: "  ", GHTokenEnv: " gh\n"},
			order: []string{GitHubTokenEnv, GHTokenEnv}, wantTok: "gh"},
		{name: "falls back to gh auth token", order: []string{GitHubTokenEnv, GHTokenEnv},
			ghOut: "stored\n", wantTok: "stored"},
		{name: "unlisted variable is ignored", env: map[string]string{GitHubTokenEnv: "wf"},
			order: []string{GHTokenEnv}, ghOut: "stored", wantTok: "stored"},
		{name: "gh fails", order: []string{GHTokenEnv}, ghErr: errGH,
			wantErr: "no GitHub token: set GH_TOKEN or run `gh auth login`"},
		{name: "gh prints nothing", order: []string{GitHubTokenEnv, GHTokenEnv}, ghOut: "\n",
			wantErr: "no GitHub token: `gh auth token` returned nothing; set GITHUB_TOKEN or GH_TOKEN or run `gh auth login`"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{GitHubTokenEnv, GHTokenEnv} {
				t.Setenv(k, tc.env[k])
			}
			orig := ghAuthToken
			t.Cleanup(func() { ghAuthToken = orig })
			ghAuthToken = func(string) (string, error) { return tc.ghOut, tc.ghErr }

			tok, err := Resolve(tc.order...)
			if tc.wantErr != "" {
				if !errors.Is(err, ErrNoToken) || err.Error() != tc.wantErr {
					t.Fatalf("err = %v, want ErrNoToken %q", err, tc.wantErr)
				}
				if tok != "" {
					t.Fatalf("got token %q alongside an error", tok)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tok != tc.wantTok {
				t.Fatalf("Resolve = %q, want %q", tok, tc.wantTok)
			}
		})
	}
}

// The gh child must not see GITHUB_TOKEN: gh prefers it over its stored
// credentials, which would make the fallback return the variable the caller
// chose to skip.
func TestGHAuthTokenStripsGitHubToken(t *testing.T) {
	testutil.WriteFakeGH(t, "#!/bin/sh\nprintf '%s' \"${GITHUB_TOKEN:-stripped}\"\n")
	t.Setenv(GitHubTokenEnv, "workflow")
	out, err := ghAuthToken(DefaultHost)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != "stripped" {
		t.Fatalf("gh saw GITHUB_TOKEN=%q, want it removed", out)
	}
}

// The gh child must not see GH_HOST either: with it passed through, gh would
// resolve the credential for the host GH_HOST names while the caller calls
// DefaultHost, and that credential would then travel as a Bearer token to the
// wrong host. The fake gh models the worst case, an environment where GH_HOST
// wins over every other signal, so the test holds even if gh ever changes how
// the --hostname flag and GH_HOST rank.
func TestGHAuthTokenStripsHostSelection(t *testing.T) {
	testutil.WriteFakeGH(t, "#!/bin/sh\nprintf '%s' \"${GH_HOST:-github.com}\"\n")
	t.Setenv(ghHostEnv, "ghe.example.com")
	out, err := ghAuthToken(DefaultHost)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != DefaultHost {
		t.Fatalf("gh selected host %q, want %q with GH_HOST removed", out, DefaultHost)
	}
}

// A GH_HOST pointing elsewhere must not change which credential the fallback
// returns for github.com: the child gh is pinned with --hostname and never
// sees GH_HOST. The fake gh hands out a credential named for the host it
// selected, preferring GH_HOST when it leaks through.
func TestGHHostDoesNotChangeCredential(t *testing.T) {
	testutil.WriteFakeGH(t, "#!/bin/sh\nhost=\nprev=\nfor a in \"$@\"; do\n"+
		"  [ \"$prev\" = --hostname ] && host=$a\n  prev=$a\ndone\n"+
		"  [ -n \"${GH_HOST:-}\" ] && host=$GH_HOST\n  printf 'cred-for-%s' \"${host:-github.com}\"\n")
	t.Setenv(ghHostEnv, "ghe.example.com")
	tok, err := Resolve(GHTokenEnv)
	if err != nil {
		t.Fatal(err)
	}
	if tok != "cred-for-"+DefaultHost {
		t.Fatalf("Resolve = %q, want %q", tok, "cred-for-"+DefaultHost)
	}
}

// A caller that names its host (a GitHub Enterprise --api-url) gets the
// credential for that host and no other.
func TestResolveForHost(t *testing.T) {
	testutil.WriteFakeGH(t, "#!/bin/sh\nwhile [ $# -gt 1 ]; do\n"+
		"  [ \"$1\" = --hostname ] && { printf 'cred-for-%s' \"$2\"; exit 0; }\n  shift\ndone\n")
	tok, err := ResolveForHost("ghe.example.com", GitHubTokenEnv, GHTokenEnv)
	if err != nil {
		t.Fatal(err)
	}
	if tok != "cred-for-ghe.example.com" {
		t.Fatalf("ResolveForHost = %q, want the ghe.example.com credential", tok)
	}

	// A blank host means the default, and hostnames are matched without
	// regard to case.
	tok, err = ResolveForHost("", GHTokenEnv)
	if err != nil || tok != "cred-for-"+DefaultHost {
		t.Fatalf("ResolveForHost(\"\") = %q, %v, want %q", tok, err, "cred-for-"+DefaultHost)
	}
	tok, err = ResolveForHost("  GHE.Example.COM  ", GHTokenEnv)
	if err != nil || tok != "cred-for-ghe.example.com" {
		t.Fatalf("ResolveForHost(upper) = %q, %v, want %q", tok, err, "cred-for-ghe.example.com")
	}
}

// A caller that names its API URL (a GitHub Enterprise --api-url) gets the
// credential for that URL's host; a URL that is blank or names no host means
// the default.
func TestResolveForURL(t *testing.T) {
	testutil.WriteFakeGH(t, "#!/bin/sh\nwhile [ $# -gt 1 ]; do\n"+
		"  [ \"$1\" = --hostname ] && { printf 'cred-for-%s' \"$2\"; exit 0; }\n  shift\ndone\n")
	tok, err := ResolveForURL("https://ghe.example.com/api/v3", GitHubTokenEnv, GHTokenEnv)
	if err != nil {
		t.Fatal(err)
	}
	if tok != "cred-for-ghe.example.com" {
		t.Fatalf("ResolveForURL = %q, want the ghe.example.com credential", tok)
	}
	for _, u := range []string{"", "/api/v3", "://no-scheme"} {
		tok, err = ResolveForURL(u, GHTokenEnv)
		if err != nil || tok != "cred-for-"+DefaultHost {
			t.Fatalf("ResolveForURL(%q) = %q, %v, want %q", u, tok, err, "cred-for-"+DefaultHost)
		}
	}
}
