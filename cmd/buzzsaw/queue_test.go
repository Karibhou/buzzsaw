package main

import (
	"testing"

	"github.com/hivecommons/buzzsaw/internal/mergeq/citrigger"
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
