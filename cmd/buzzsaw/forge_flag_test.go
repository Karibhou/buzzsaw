package main

import (
	"io"
	"strings"
	"testing"
)

// TestForgeFlagListsOnlyHonoredForges pins that unstick and loop advertise
// only the forges they can run on, and reject the others as a usage error
// naming the command, before any other flag is looked at.
func TestForgeFlagListsOnlyHonoredForges(t *testing.T) {
	for name, run := range map[string]func([]string, io.Writer, io.Writer) int{"unstick": runUnstick, "loop": runLoop} {
		var help strings.Builder
		run([]string{"-h"}, io.Discard, &help)
		if !strings.Contains(help.String(), "git host: github (default") {
			t.Errorf("%s help must list github as the only git host:\n%s", name, help.String())
		}
		for forge, want := range map[string]string{
			"gitlab":    "--forge gitlab is not supported by " + name + " yet (supported: github)",
			"bitbucket": `unknown --forge "bitbucket" (want one of github)`,
		} {
			var stderr strings.Builder
			if code := run([]string{"--forge", forge}, io.Discard, &stderr); code != 2 {
				t.Errorf("%s --forge %s: exit %d, want 2", name, forge, code)
			}
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("%s --forge %s: stderr %q, want %q", name, forge, stderr.String(), want)
			}
		}
	}
}
