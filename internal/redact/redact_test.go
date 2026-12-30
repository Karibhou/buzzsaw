package redact

import "testing"

func TestCred(t *testing.T) {
	check := func(msg, tok, want string) {
		t.Helper()
		if got := Cred(msg, tok); got != want {
			t.Fatalf("Cred(%q, %q) = %q, want %q", msg, tok, got, want)
		}
	}
	check("body mentions sekrit", "sekrit", "body mentions [redacted]")
	check("sekrit and sekrit", "sekrit", "[redacted] and [redacted]")
	check("bad token sekrit for repo", "token sekrit", "bad [redacted] for repo")
	check("body mentions sekrit", "", "body mentions sekrit")
	check("Update is not a fast forward", "t", "Update is not a fast forward")
	check("bad a.b*c token", "a.b*c", "bad [redacted] token")
}
