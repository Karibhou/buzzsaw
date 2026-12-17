package forges_test

import (
	"testing"

	"github.com/hivecommons/buzzsaw/internal/mergeq/forges"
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

func TestEnvSuppliesSelfHostedURL(t *testing.T) {
	t.Setenv(forges.URLEnv, "https://git.example.com/api/v1")
	if _, err := forges.Open(forges.Options{Forge: "gitea", Repo: "o/r"}); err != nil {
		t.Fatal(err)
	}
}
