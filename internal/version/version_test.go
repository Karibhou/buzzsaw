package version

import "testing"

func TestVersionDefaultNotEmpty(t *testing.T) {
	if Version == "" {
		t.Fatal("Version must default to a non-empty string")
	}
}
