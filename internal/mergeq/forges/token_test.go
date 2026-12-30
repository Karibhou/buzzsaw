package forges

import (
	"strings"
	"testing"

	"github.com/hivecommons/buzzsaw/internal/testutil"
)

// ResolveToken is the queue side of the shared ghtoken contract: on GitHub
// without -token-env it reads GITHUB_TOKEN, then GH_TOKEN (the README
// quickstart's variable), then gh auth token for the host of the API URL; an
// explicit -token-env and the other forges read exactly one variable.
func TestResolveToken(t *testing.T) {
	cases := []struct {
		name, forge, env, apiURL string
		vars                     map[string]string
		wantTok                  string
		gh                       bool // install a fake gh that names its pinned host
		wantErr                  bool
	}{
		{name: "github prefers the workflow token", forge: GitHub,
			vars: map[string]string{"GITHUB_TOKEN": "wf", "GH_TOKEN": "gh"}, wantTok: "wf"},
		{name: "github falls back to GH_TOKEN", forge: "",
			vars: map[string]string{"GH_TOKEN": "gh"}, wantTok: "gh"},
		{name: "github with nothing set reports an error", forge: GitHub, wantErr: true},
		{name: "explicit token-env is read as is", forge: GitHub, env: "BOT_TOKEN",
			vars: map[string]string{"BOT_TOKEN": "bot", "GITHUB_TOKEN": "wf"}, wantTok: "bot"},
		{name: "explicit token-env does not fall back", forge: GitHub, env: "BOT_TOKEN",
			vars: map[string]string{"GH_TOKEN": "gh"}, wantErr: true},
		{name: "forgejo reads its own variable only", forge: Forgejo,
			vars: map[string]string{"FORGEJO_TOKEN": "fj", "GH_TOKEN": "gh"}, wantTok: "fj"},
		{name: "gitlab without its variable reports an error", forge: GitLab,
			vars: map[string]string{"GITHUB_TOKEN": "wf"}, wantErr: true},
		{name: "github enterprise url resolves for that host", forge: GitHub,
			apiURL: "https://ghe.example.com/api/v3", wantTok: "cred-for-ghe.example.com", gh: true},
		{name: "github default url resolves for github.com", forge: GitHub,
			wantTok: "cred-for-github.com", gh: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A fake gh answers the fallback, naming the host it was pinned
			// to; an empty PATH variant keeps a real gh out of the cases
			// that resolve from a variable or want an error.
			if tc.gh {
				testutil.WriteFakeGH(t, "#!/bin/sh\nwhile [ $# -gt 1 ]; do\n"+
					"  [ \"$1\" = --hostname ] && { printf 'cred-for-%s' \"$2\"; exit 0; }\n  shift\ndone\n")
			} else {
				t.Setenv("PATH", t.TempDir())
			}
			for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN", "BOT_TOKEN", "FORGEJO_TOKEN", "GITLAB_TOKEN"} {
				t.Setenv(k, tc.vars[k])
			}
			tok, err := ResolveToken(tc.forge, tc.env, tc.apiURL)
			if tc.wantErr {
				if err == nil || tok != "" {
					t.Fatalf("ResolveToken = %q, %v; want no token and an error", tok, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tok != tc.wantTok {
				t.Fatalf("ResolveToken = %q, want %q", tok, tc.wantTok)
			}
		})
	}
}

// A GH_HOST pointing elsewhere must not change which credential the GitHub
// fallback returns: the queue asks for the host of its API URL, so a shell
// carrying a GH_HOST for another instance still gets the right credential.
func TestResolveTokenIgnoresGHHost(t *testing.T) {
	testutil.WriteFakeGH(t, "#!/bin/sh\nhost=\nprev=\nfor a in \"$@\"; do\n"+
		"  [ \"$prev\" = --hostname ] && host=$a\n  prev=$a\ndone\n"+
		"  [ -n \"${GH_HOST:-}\" ] && host=$GH_HOST\n  printf 'cred-for-%s' \"${host:-github.com}\"\n")
	t.Setenv("GH_HOST", "ghe.example.com")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	tok, err := ResolveToken(GitHub, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if tok != "cred-for-github.com" {
		t.Fatalf("ResolveToken = %q, want %q", tok, "cred-for-github.com")
	}
	if strings.Contains(tok, "ghe.example.com") {
		t.Fatalf("ResolveToken returned a credential selected by GH_HOST: %q", tok)
	}
}
