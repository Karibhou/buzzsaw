package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestFindingKey(t *testing.T) {
	dir := t.TempDir()
	left := filepath.Join(dir, "left.go")
	right := filepath.Join(dir, "right.go")
	write := func(path, source string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(left, "package left\nfunc work() {}\n")
	write(right, "package right\nfunc work() {}\n")
	line := func(start int) string {
		return fmt.Sprintf("%s:%d-%d: duplicate of %s:2-2", left, start, start, right)
	}
	original, err := findingKey(line(2))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		source string
		line   int
		same   bool
	}{
		{"shifted", "package left\n\nfunc work() {}\n", 3, true},
		{"edited", "package left\nfunc work() { panic(\"edited\") }\n", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(left, tc.source)
			key, err := findingKey(line(tc.line))
			if err != nil {
				t.Fatal(err)
			}
			if (key == original) != tc.same {
				t.Fatalf("key equality = %t, want %t", key == original, tc.same)
			}
		})
	}
}
