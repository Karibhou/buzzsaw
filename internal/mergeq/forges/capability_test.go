package forges

import (
	"slices"
	"strings"
	"testing"
)

// TestSupporting pins which forges each capability lists, in help order.
func TestSupporting(t *testing.T) {
	for c, want := range map[Capability]string{
		CapQueue:    "github, forgejo, gitea, gitlab",
		CapUnstick:  "github",
		CapLoop:     "github",
		CapPRSource: "github, forgejo, gitea",
	} {
		if got := strings.Join(Supporting(c), ", "); got != want {
			t.Errorf("Supporting(%s) = %q, want %q", c, got, want)
		}
	}
}

// TestRegistryMatchesOpen keeps the queue capability honest: Open must build
// an adapter for every forge the registry says the queue supports.
func TestRegistryMatchesOpen(t *testing.T) {
	names := Names()
	if !slices.Contains(names, GitHub) {
		t.Fatalf("Names() = %v, want the default forge listed", names)
	}
	for _, name := range names {
		if _, err := Open(Options{Forge: name, Repo: "o/r", APIURL: "https://host/api"}); err != nil {
			t.Errorf("Open(%s): %v", name, err)
		}
	}
}

func TestCheckFlag(t *testing.T) {
	cases := []struct {
		name string
		c    Capability
		want string // the whole error, empty for none
	}{
		{"", CapUnstick, ""},
		{"GitHub", CapLoop, ""},
		{"gitlab", CapQueue, ""},
		{"gitlab", CapUnstick, "--forge gitlab is not supported by unstick yet (supported: github); the merge queue supports it"},
		{"Gitea", CapLoop, "--forge Gitea is not supported by loop yet (supported: github); the merge queue supports it"},
		{"bitbucket", CapLoop, `unknown --forge "bitbucket" (want one of github)`},
	}
	for _, tc := range cases {
		got := ""
		if err := CheckFlag(tc.name, tc.c); err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Errorf("CheckFlag(%q, %s) = %q, want %q", tc.name, tc.c, got, tc.want)
		}
	}
}
