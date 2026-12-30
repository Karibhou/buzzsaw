package main

import (
	"strings"
	"testing"
)

// TestMeasureTektonBadKubeconfig pins that the tekton adapter selection
// reaches the CLI: a broken kubeconfig path fails the command with the
// kubeconfig named, before any run is fetched.
func TestMeasureTektonBadKubeconfig(t *testing.T) {
	t.Setenv("GH_TOKEN", "gh-token")
	var out, errOut strings.Builder
	code := runMeasure([]string{"--repo", "o/r", "--adapter", "tekton", "--kubeconfig", "/nonexistent/kubeconfig"}, &out, &errOut)
	if code != 1 {
		t.Fatalf("exit code %d, want 1 (stderr: %s)", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "kubeconfig") {
		t.Fatalf("stderr %q, want the kubeconfig error", errOut.String())
	}
	if out.String() != "" {
		t.Fatalf("stdout %q, want empty", out.String())
	}
}

// TestMeasureUnknownAdapter pins that an unknown backend is rejected with
// the supported ones named.
func TestMeasureUnknownAdapter(t *testing.T) {
	t.Setenv("GH_TOKEN", "gh-token")
	var out, errOut strings.Builder
	code := runMeasure([]string{"--repo", "o/r", "--adapter", "jenkins"}, &out, &errOut)
	if code != 1 {
		t.Fatalf("exit code %d, want 1 (stderr: %s)", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "unsupported backend") {
		t.Fatalf("stderr %q, want the unsupported backend error", errOut.String())
	}
}

// TestMeasureTektonPRSource table-tests the PR source flags at the CLI: a
// forgejo PR source without its API root fails with the forge named before
// any cluster or forge read, and with the API root the command fails on the
// cluster configuration, never on a missing GitHub token.
func TestMeasureTektonPRSource(t *testing.T) {
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv("BUZZSAW_FORGE_URL", "")
	const forgeURL = "https://git.example.com/api/v1"
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"forgejo without api url", []string{"--pr-source", "forgejo"}, "API base URL"},
		{"forgejo with api url, no cluster", []string{"--pr-source", "forgejo", "--api-url", forgeURL,
			"--kubeconfig", "/nonexistent/kubeconfig"}, "kubeconfig"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errOut strings.Builder
			args := append([]string{"--repo", "o/r", "--adapter", "tekton"}, tt.args...)
			if code := runMeasure(args, &out, &errOut); code != 1 {
				t.Fatalf("exit code %d, want 1 (stderr: %s)", code, errOut.String())
			}
			if !strings.Contains(errOut.String(), tt.wantErr) {
				t.Fatalf("stderr %q, want %q", errOut.String(), tt.wantErr)
			}
			if strings.Contains(errOut.String(), "GitHub token") {
				t.Fatalf("stderr %q, a forgejo PR source must not need a GitHub token", errOut.String())
			}
		})
	}
}
