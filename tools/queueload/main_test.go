package main

import (
	"testing"
	"time"
)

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

func TestQueueArgs(t *testing.T) {
	base := cfg{api: "http://f", tokenEnv: "TOK", statusCtx: "ci", poll: time.Second, maxWait: time.Minute, events: "ev.jsonl", batch: 4, depth: 2}
	has := func(args []string, s string) bool {
		for _, a := range args {
			if a == s {
				return true
			}
		}
		return false
	}
	tests := []struct {
		name    string
		mut     func(*cfg)
		lanes   int
		want    []string
		notWant []string
	}{
		{"single lane uses batch and depth", func(*cfg) {}, 1, []string{"-batch", "4", "-depth", "2"}, []string{"-lanes", "-integrate", "-tier"}},
		{"multiple lanes add -lanes", func(*cfg) {}, 3, []string{"-lanes", "3"}, []string{"-integrate"}},
		{"integrate needs more than one lane", func(c *cfg) { c.integrate = true }, 1, nil, []string{"-integrate"}},
		{"integrate with lanes", func(c *cfg) { c.integrate = true }, 2, []string{"-integrate"}, nil},
		{"tier replaces batch and depth", func(c *cfg) { c.tier = "fast" }, 2, []string{"-tier", "fast"}, []string{"-batch", "-depth", "-lanes"}},
		{"extra flags are split and appended last", func(c *cfg) { c.extra = "-x 1 -y" }, 1, []string{"-x", "1", "-y"}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mut(&c)
			args := (&run{cfg: c, repo: "u/r"}).queueArgs(tc.lanes)
			for _, w := range tc.want {
				if !has(args, w) {
					t.Errorf("args %v missing %q", args, w)
				}
			}
			for _, n := range tc.notWant {
				if has(args, n) {
					t.Errorf("args %v should not contain %q", args, n)
				}
			}
		})
	}
	args := (&run{cfg: func() cfg { c := base; c.extra = "-x 1"; return c }(), repo: "u/r"}).queueArgs(1)
	if got := args[len(args)-2:]; got[0] != "-x" || got[1] != "1" {
		t.Errorf("extra flags not last: %v", args)
	}
}
