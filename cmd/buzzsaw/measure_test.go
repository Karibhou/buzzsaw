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
