package main

import (
	"strings"
	"testing"
)

// TestServeBackendValidation pins that serve refuses to start on a backend
// or PR source it cannot serve: an unknown adapter name, or a non-GitHub PR
// source without its API root, is a startup error naming what is missing,
// so a misconfiguration never looks like a serving deployment.
func TestServeBackendValidation(t *testing.T) {
	t.Setenv("BUZZSAW_FORGE_URL", "")
	for _, tt := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"pr source without url", []string{"--adapter", "tekton", "--pr-source", "forgejo"}, "API base URL"},
		{"unknown adapter", []string{"--adapter", "jenkins"}, "unsupported backend"},
		{"unknown pr source", []string{"--adapter", "tekton", "--pr-source", "gitlab"}, "unsupported PR source"},
	} {
		var out, errOut strings.Builder
		code := runServe(tt.args, &out, &errOut)
		if code != 2 || !strings.Contains(errOut.String(), tt.wantErr) || out.String() != "" {
			t.Fatalf("%s: code %d, stderr %q, stdout %q", tt.name, code, errOut.String(), out.String())
		}
	}
}

// TestServePrintOpenAPISkipsBackendValidation pins that --print-openapi
// answers without touching the backend configuration, so the document can
// be printed on a machine with no cluster or forge credentials.
func TestServePrintOpenAPISkipsBackendValidation(t *testing.T) {
	t.Setenv("BUZZSAW_FORGE_URL", "")
	var out, errOut strings.Builder
	code := runServe([]string{"--adapter", "tekton", "--pr-source", "forgejo", "--print-openapi"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit code %d, want 0 (stderr: %s)", code, errOut.String())
	}
	if !strings.Contains(out.String(), "openapi") {
		t.Fatalf("stdout does not look like the OpenAPI document: %.80s", out.String())
	}
}
