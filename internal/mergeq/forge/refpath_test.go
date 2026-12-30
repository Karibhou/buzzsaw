package forge

import "testing"

// TestRefPath pins the per segment escaping: metacharacters stay inside the
// path, the slashes of a nested branch name stay literal, and a trailing
// slash (a ListRefs prefix) survives.
func TestRefPath(t *testing.T) {
	for in, want := range map[string]string{
		"main":            "main",
		"fix/123-thing":   "fix/123-thing",
		"fix/520-x?retry": "fix/520-x%3Fretry",
		"a b#c":           "a%20b%23c",
		"queue/":          "queue/",
	} {
		if got := RefPath(in); got != want {
			t.Errorf("RefPath(%q) = %q, want %q", in, got, want)
		}
	}
}
