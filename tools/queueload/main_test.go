package main

import "testing"

func TestOpName(t *testing.T) {
	tests := []struct {
		method, path, want string
	}{
		{"GET", "/repos/u/r/git/trees/abc?recursive=true", "GET /git"},
		{"POST", "/repos/u/r/pulls/12/merge", "POST /pulls"},
		{"POST", "/user/repos", "POST /user/repos"},
	}
	for _, tc := range tests {
		got := opName(tc.method, tc.path)
		if got != tc.want {
			t.Errorf("opName(%s %s) = %q, want %q", tc.method, tc.path, got, tc.want)
		}
	}
}
